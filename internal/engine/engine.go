// Package engine 监控引擎：每站点一个调度协程轮询目录（无关注的站点按需降频）、比对快照产生事件、
// 匹配关注规则、执行自动锁单、托管账号会话与自动登录、通知。
package engine

import (
	"context"
	"errors"
	"fmt"
	"github.com/genguzzz/restockd/internal/proxypool"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/egress"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
	"github.com/genguzzz/restockd/internal/store"
)

const (
	httpTimeout = 30 * time.Second
	// flareTimeout FlareSolverr 单次过质询上限：Cloudflare 托管质询经代理常要 60–80 秒（AaITR 实测 72 s）。
	flareTimeout = 120 * time.Second
	// eventRetention / orderRetention 定期清理的保留期。
	eventRetention = 30 * 24 * time.Hour
	orderRetention = 90 * 24 * time.Hour
)

// Options 引擎构造参数。
type Options struct {
	Store *store.Store
	Log   *slog.Logger
	// PublicURL 本服务对外地址，用于通知里的跳转链接（如人工验证收件箱）。
	PublicURL string
	// SolverDefaults 首次启动（库里还没保存过设置）时的求解服务地址，非空字段覆盖内置默认；
	// Docker 部署经环境变量传入，之后以界面保存的设置为准。
	SolverDefaults SolverSettings
	// ProxyPortBase 代理订阅节点本机端口起点（0 = proxypool.DefaultPortBase）；ProxyRunner 测试时替换内置 sing-box。
	ProxyPortBase int
	ProxyRunner   proxypool.Runner
	// TelegramAPI 公开 bot 的 Bot API 地址（测试用假服务器；空 = api.telegram.org）。
	TelegramAPI string
}

// Engine 见包说明。
type Engine struct {
	store     *store.Store
	log       *slog.Logger
	bus       *Bus
	hub       *notify.Hub
	broker    *solver.ManualBroker
	publicURL string
	// users 公开 bot 与普通用户登录 / 推送状态（users.go）。
	users       userHub
	telegramAPI string

	// egress 出口登记表（直连 + 设置里的代理）、共享冷却状态与 Cloudflare 放行凭证缓存。
	egress           *egress.Registry
	egressHealth     *egress.Health
	egressClearances *egress.ClearanceCache
	solverMemory     *solver.ExitMemory
	// proxyPool 代理订阅节点池（内置 sing-box），节点和订阅整组都作为出口注入 egress；Start 时载入。
	proxyPool *proxypool.Pool
	proxyOpts proxypool.Options

	// 锁顺序：docMu → mu，反之不允许。
	mu       sync.RWMutex
	settings Settings
	defaults SolverSettings
	flare    *fetch.FlareSolverrClient
	solver   solver.Solver
	sites    map[string]*siteRunner
	sessions map[string]*fetch.Session
	// loginPauses 账号自动登录冷却截止时间（非密码错误的登录失败后）。
	loginPauses map[string]time.Time
	// poolHeads 各站点号池首选账号 ID（变化时提醒）；autoChecks 账号巡检的最近尝试时间。
	poolHeads  map[string]string
	autoChecks map[string]time.Time
	// docMu 串行化库中文档的读改写（账号、站点、关注）。
	docMu   sync.Mutex
	viewers viewerTracker
	// orderLocks 每个关注一把（同一关注不并发锁单）；accountOrderLocks 每个账号一把（串行化购物车下单 / 算价，避免同账号多关注同时补货时互相清空购物车）；loginLocks 每个账号一把（串行化登录）。
	orderLocks        keyedMutex
	accountOrderLocks keyedMutex
	loginLocks        keyedMutex
	// phantoms 站点显示有货、结算却报缺货的商品（见 phantom.go）。
	phantoms phantomStock

	rootCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	// payQRWG 锁单后在后台提取二维码、发通知的 goroutine（也计入 wg）；测试用它等通知发完。
	payQRWG sync.WaitGroup
}

// New 构造引擎；调用 Start 后开始调度。
func New(options Options) (*Engine, error) {
	direct, err := fetch.NewHTTPClient(httpTimeout, "")
	if err != nil {
		return nil, err
	}
	logger := options.Log
	if logger == nil {
		logger = slog.Default()
	}
	health := egress.NewHealth()
	clearances := egress.NewClearanceCache()
	registry := egress.NewRegistry(direct, httpTimeout, health)
	registry.SetClearances(clearances)
	engine := &Engine{
		defaults:         options.SolverDefaults,
		store:            options.Store,
		log:              logger,
		bus:              NewBus(),
		hub:              notify.NewHub(),
		broker:           solver.NewManualBroker(defaultManualTimeout),
		publicURL:        strings.TrimRight(options.PublicURL, "/"),
		telegramAPI:      options.TelegramAPI,
		egress:           registry,
		egressHealth:     health,
		egressClearances: clearances,
		solverMemory:     solver.NewExitMemory(),
		sites:            map[string]*siteRunner{},
		sessions:         map[string]*fetch.Session{},
		loginPauses:      map[string]time.Time{},
		phantoms:         phantomStock{until: map[string]time.Time{}},
		poolHeads:        map[string]string{},
		autoChecks:       map[string]time.Time{},
		proxyOpts:        proxypool.Options{Runner: options.ProxyRunner, PortBase: options.ProxyPortBase},
	}
	engine.broker.OnNew = engine.onChallenge
	engine.broker.OnDone = func(id string) { engine.bus.Publish("challenge_done", map[string]string{"id": id}) }
	return engine, nil
}

// Bus 事件总线。
func (e *Engine) Bus() *Bus { return e.bus }

// Broker 人工验证收件箱。
func (e *Engine) Broker() *solver.ManualBroker { return e.broker }

// Hub 通知分发器（测试中替换通知通道）。
func (e *Engine) Hub() *notify.Hub { return e.hub }

// Start 载入设置并为每个启用站点启动调度协程。
func (e *Engine) Start(ctx context.Context) error {
	e.rootCtx, e.cancel = context.WithCancel(ctx)
	settings := DefaultSettings()
	settings.Solver = settings.Solver.overlay(e.defaults)
	if err := e.store.GetSetting(ctx, SettingsKey, &settings); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("load settings: %w", err)
	}
	if err := e.startProxyPool(ctx); err != nil {
		return err
	}
	e.ApplySettings(settings)
	sites, err := e.store.ListSites(ctx)
	if err != nil {
		return err
	}
	for _, site := range sites {
		if err := e.ReloadSite(site); err != nil {
			e.log.Warn("site not started", "site", site.ID, "err", err)
		}
	}
	e.initPoolHeads(ctx, sites)
	e.wg.Add(3)
	go e.housekeeping()
	go e.accountChecker()
	go e.proxyRefresher()
	return nil
}

// Stop 停止所有调度与在途通知并等待退出。
func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
	if e.proxyPool != nil {
		e.proxyPool.Shutdown()
	}
}

// housekeeping 定期清理过期的事件、订单、在售期与轮询记录。
func (e *Engine) housekeeping() {
	defer e.wg.Done()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case <-ticker.C:
			if err := e.store.PruneEvents(e.rootCtx, time.Now().Add(-eventRetention)); err != nil {
				e.log.Warn("prune events", "err", err)
			}
			if err := e.store.PruneOrders(e.rootCtx, time.Now().Add(-orderRetention)); err != nil {
				e.log.Warn("prune orders", "err", err)
			}
			if err := e.store.PruneStockWindows(e.rootCtx, time.Now().Add(-stockWindowRetention)); err != nil {
				e.log.Warn("prune stock windows", "err", err)
			}
			if err := e.store.PrunePollSamples(e.rootCtx, time.Now().Add(-pollSampleRetention)); err != nil {
				e.log.Warn("prune poll samples", "err", err)
			}
		}
	}
}

// ApplySettings 热更新出口、通知通道与 Solver 链：外部服务（带备用出口回退与失败记忆）→ 人工兜底。
func (e *Engine) ApplySettings(settings Settings) {
	e.resetChangedSolverExits(settings.Egress.Proxies)
	e.egress.Apply(e.composeEgress(settings.Egress))
	e.hub.Apply(notify.Settings{Telegram: settings.Telegram, Email: settings.Email, Bark: settings.Bark, Events: settings.NotifyEvents})
	e.broker.SetTimeout(settings.Solver.manualTimeout())
	var flare *fetch.FlareSolverrClient
	chain := solver.Chain{}
	if settings.Solver.ExternalURL != "" {
		ext := &solver.ExternalSolver{Endpoint: settings.Solver.ExternalURL, Token: settings.Solver.ExternalToken}
		chain = append(chain, &solver.ExitSolver{
			Inner:  ext,
			Exits:  e.solverExits,
			Memory: e.solverMemory,
			Log:    e.log,
		})
	}
	if settings.Solver.FlareSolverrURL != "" {
		flare = fetch.NewFlareSolverrClient(settings.Solver.FlareSolverrURL, flareTimeout)
	}
	chain = append(chain, e.broker)
	e.mu.Lock()
	e.settings = settings
	e.flare = flare
	e.solver = chain
	e.mu.Unlock()
	e.applyPublicBot(settings.PublicBot)
}

func (e *Engine) solverExits() []solver.Exit {
	routes := e.egress.OrderedRoutes(e.Settings().Solver.Exits)
	if len(routes) == 0 {
		return nil
	}
	out := make([]solver.Exit, len(routes))
	for i, route := range routes {
		out[i] = solver.Exit{ID: route.ID, Proxy: route.Proxy}
	}
	return out
}

func (e *Engine) resetChangedSolverExits(next []egress.Proxy) {
	if e.solverMemory == nil {
		return
	}
	urls := make(map[string]string, len(next))
	for _, proxy := range next {
		urls[proxy.ID] = proxy.URL
	}
	for _, old := range e.Settings().Egress.Proxies {
		if urls[old.ID] != old.URL {
			e.solverMemory.ResetExit(old.ID)
		}
	}
}

// interactiveTimeout 界面触发的登录 / 校验 / 报价的超时：留足人工验证的等待时间。
func (e *Engine) interactiveTimeout() time.Duration {
	return max(e.Settings().Solver.manualTimeout()+time.Minute, 2*time.Minute)
}

// clientFor 按站点出口与抓取模式选择客户端；未配置 FlareSolverr 时退化为直连。
func (e *Engine) clientFor(site domain.Site) fetch.Client {
	client, _ := e.clientForEgress(site, nil, 0)
	return client
}

// clientForEgress 按指定出口池（空则继承站点 / 全局默认）与任务序号 routeIndex 构建客户端：
// 多任务并行时按 routeIndex % len(routes) 轮转主出口（代理数 >= 任务数时 1 对 1，代理少时均分），
// 其余出口保留为有序回退链；返回客户端与分配的主出口 ID。
func (e *Engine) clientForEgress(site domain.Site, preferred []string, routeIndex int) (fetch.Client, string) {
	return e.buildEgressClient(site, preferred, routeIndex, false)
}

// buildEgressClient poll=true 时按 PollRoutes 选出口（剔除设置里禁止轮询的出口）。
func (e *Engine) buildEgressClient(site domain.Site, preferred []string, routeIndex int, poll bool) (fetch.Client, string) {
	e.mu.RLock()
	flare := e.flare
	e.mu.RUnlock()
	pool := preferred
	if len(pool) == 0 {
		pool = site.Egress
	}
	routes, err := e.egress.Routes(site.ID, pool)
	if poll {
		routes, err = e.egress.PollRoutes(site.ID, pool)
	}
	if err != nil {
		return errClient{err: err}, ""
	}
	routes = rotateRoutes(routes, routeIndex)
	client := &egress.Client{
		SiteID:       site.ID,
		Routes:       routes,
		Health:       e.egressHealth,
		Clearances:   e.egressClearances,
		PreferChrome: site.FetchMode == domain.FetchFlareSolverr,
		Log:          e.log,
	}
	if meta, ok := provider.Lookup(site.Kind); ok {
		client.RateLimitCooldown = meta.RateLimitCooldown // 站点 429 无 Retry-After 时的冷却（usvps24 封禁约 6 小时）
	}
	// 只要全局配置了 FlareSolverr，任何站点（含 direct）遇到 Cloudflare 质询都自动过盾并缓存 cf_clearance，
	// 无需再手动切换站点抓取方式；direct 站点在未触发质询前仍走零开销标准客户端。
	if flare != nil {
		client.Browser = flare
	}
	primaryID := ""
	if len(routes) > 0 {
		primaryID = routes[0].ID
	}
	return client, primaryID
}

// rotateRoutes 将可用出口列表按 taskIndex 轮转，使第 i 个并行任务优先走 routes[i%len(routes)]，
// 同时保留其余出口作为连接失败 / 限流时的回退顺序。
func rotateRoutes(routes []egress.Route, taskIndex int) []egress.Route {
	n := len(routes)
	if n <= 1 {
		return routes
	}
	shift := taskIndex % n
	if shift < 0 {
		shift += n
	}
	if shift == 0 {
		return routes
	}
	rotated := make([]egress.Route, 0, n)
	rotated = append(rotated, routes[shift:]...)
	rotated = append(rotated, routes[:shift]...)
	return rotated
}

// errClient 出口配置不可用时让每次请求都返回同一个错误（体现在站点 / 订单错误里）。
type errClient struct{ err error }

func (c errClient) Do(context.Context, *fetch.Session, *fetch.Request) (*fetch.Response, error) {
	return nil, c.err
}

// ProxyFor 让验证码求解同样失败，而不是不带代理地去求解。
func (c errClient) ProxyFor(string) (string, error) { return "", c.err }

func (e *Engine) currentSolver() solver.Solver {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.solver
}

// providerFor 优先复用运行中的实例（保留 Inertia 版本等缓存）。
func (e *Engine) providerFor(site domain.Site) (provider.Provider, error) {
	e.mu.RLock()
	runner, ok := e.sites[site.ID]
	e.mu.RUnlock()
	if ok {
		return runner.provider, nil
	}
	return provider.New(site)
}

// EgressProbe 出口连通性测试结果（经该出口访问 Cloudflare trace）。
type EgressProbe struct {
	OK    bool   `json:"ok"`
	IP    string `json:"ip,omitempty"`
	Loc   string `json:"loc,omitempty"`
	Colo  string `json:"colo,omitempty"`
	Ms    int64  `json:"ms,omitempty"`
	Error string `json:"error,omitempty"`
}

// TestEgress 经指定出口访问 Cloudflare trace。出口不存在返回 ErrInvalid；请求失败记在 probe.Error。
func (e *Engine) TestEgress(ctx context.Context, id string) (EgressProbe, error) {
	route, err := e.egress.Route(id)
	if err != nil {
		return EgressProbe{}, tagged{err: err, tag: ErrInvalid}
	}
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	session, err := fetch.NewSession("https://www.cloudflare.com", nil, "")
	if err != nil {
		return EgressProbe{}, err
	}
	started := time.Now()
	resp, err := route.Client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: "https://www.cloudflare.com/cdn-cgi/trace"})
	if err != nil {
		return EgressProbe{Error: err.Error()}, nil
	}
	probe := EgressProbe{OK: true, Ms: time.Since(started).Milliseconds()}
	for _, line := range strings.Split(string(resp.Body), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ip":
			probe.IP = value
		case "loc":
			probe.Loc = value
		case "colo":
			probe.Colo = value
		}
	}
	return probe, nil
}
