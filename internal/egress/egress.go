// Package egress 出站线路抽象：站点按优先级使用一组出口（直连 / 代理），出错时自动回退。
//
//   - Pool：出口来源，按优先级给出站点可用的出口。Registry（设置里登记的静态代理）是第一种实现，
//     将来的代理池只需实现同一接口。
//   - Client：实现 fetch.Client，按顺序尝试出口；连接失败、站点限流时换下一个，并把出了问题的出口
//     暂时冷却（Health）。非幂等请求（POST 等）只在连接都没建立时回退，避免重复下单。
//     遇到 Cloudflare 质询先换下一个出口；全部出口都被质询且配置了 Browser 时，才用真实浏览器在其中一个
//     出口上过质询（cf_clearance 绑定出口 IP）。
package egress

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

// Direct 内置的直连出口 ID（服务器默认出口）。
const Direct = "direct"

const (
	// connectCooldown 连不上时的冷却时间：代理本身连不上对所有站点生效，目标站点连不上只冷却该 host。
	connectCooldown = 2 * time.Minute
	// challengeCooldown 某条出口即使过浏览器仍被 Cloudflare 拦截时的短冷却，让同站点优先换干净出口。
	challengeCooldown = 5 * time.Minute
	// rotateAfter 同一站点上连续失败这么多次的出口轮换到链尾：冷却期间不再算降级，冷却完也排在能用的出口后面。
	rotateAfter = 3
	// maxBackoff 连续失败时冷却按 2^(次数-1) 翻倍的上限。
	maxBackoff = 6 * time.Hour
	// defaultRateLimitCooldown 站点 429 未带 Retry-After、且 Client 未指定时的冷却时间。
	defaultRateLimitCooldown = time.Hour
	// defaultRetryDelay 单出口遇到瞬时网络/超时或网关 5xx 时的短暂重试间隔。
	defaultRetryDelay = time.Second
)

// ErrNoEgress 站点指定的出口都不可用（未登记或已停用）。
var ErrNoEgress = errors.New("no usable egress for this site")

// Proxy 设置里登记的一个代理出口。
type Proxy struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"` // http://user:pass@host:port 或 socks5://host:port
	Enabled bool   `json:"enabled"`
}

// Settings 出口设置：代理登记表 + 未单独指定出口的站点使用的默认优先级。
type Settings struct {
	Proxies []Proxy  `json:"proxies"`
	Default []string `json:"default"`
	// Groups 出口组（代理订阅整组）：优先级里出现组 ID 时按顺序展开成组内出口。由节点池运行时注入，不保存。
	Groups map[string][]string `json:"-"`
	// PollExclude 不用于库存轮询的出口 / 出口组 ID（如流量贵的机器、经它中转的出口）。轮询时从站点与默认
	// 优先级里剔除；登录、锁单等其它请求不受影响。直连不能排除。
	PollExclude []string `json:"poll_exclude,omitempty"`
}

// Route 一个可用出口。
type Route struct {
	ID     string
	Name   string
	Client fetch.Client
	// Chrome 可选的 Chrome TLS/H2 指纹伪装客户端；在启用浏览器过质询（Cloudflare 站点）时优先使用以复用 cf_clearance。
	Chrome fetch.Client
	// Proxy 代理地址，直连为空；浏览器回落经同一代理，连接失败按它区分是代理还是目标站点的问题。
	Proxy string
}

// Pool 出口来源。preferred 为站点指定的出口 ID 优先级（空表示用默认）；返回按优先级排列的可用出口。
type Pool interface {
	Routes(siteID string, preferred []string) ([]Route, error)
}

// Registry 静态登记表实现的 Pool：直连 + 设置里登记的代理；代理客户端按 URL 复用。
type Registry struct {
	mu            sync.RWMutex
	direct        fetch.Client
	chromeDirect  fetch.Client
	timeout       time.Duration
	health        *Health
	clearances    *ClearanceCache
	proxies       map[string]Proxy
	groups        map[string][]string
	defaults      []string
	pollExclude   []string
	clients       map[string]fetch.Client
	chromeClients map[string]fetch.Client
}

// SetClearances 绑定共享 Cloudflare 放行凭证缓存：代理地址变更时顺手清除该出口下的旧 cf_clearance。
func (r *Registry) SetClearances(cache *ClearanceCache) {
	r.mu.Lock()
	r.clearances = cache
	r.mu.Unlock()
}

// NewRegistry direct 为服务器默认出口客户端，timeout 用于新建代理客户端；
// health 为 Client 共用的冷却表，代理地址变更时清掉该出口的冷却（可为 nil）。
func NewRegistry(direct fetch.Client, timeout time.Duration, health *Health) *Registry {
	return &Registry{
		direct:        direct,
		chromeDirect:  fetch.NewChromeClient(timeout, ""),
		timeout:       timeout,
		health:        health,
		proxies:       map[string]Proxy{},
		clients:       map[string]fetch.Client{},
		chromeClients: map[string]fetch.Client{},
	}
}

// Apply 热更新登记表：释放不再登记的代理客户端；地址变了的代理视为新出口，清除其冷却。
func (r *Registry) Apply(settings Settings) {
	proxies := make(map[string]Proxy, len(settings.Proxies))
	urls := map[string]bool{}
	for _, proxy := range settings.Proxies {
		proxies[proxy.ID] = proxy
		urls[proxy.URL] = true
	}
	r.mu.Lock()
	var changed []string
	for id, old := range r.proxies {
		if proxy, ok := proxies[id]; !ok || proxy.URL != old.URL {
			changed = append(changed, id)
		}
	}
	for proxyURL := range r.clients {
		if !urls[proxyURL] {
			delete(r.clients, proxyURL)
			delete(r.chromeClients, proxyURL)
		}
	}
	r.proxies = proxies
	r.groups = settings.Groups
	r.defaults = append([]string(nil), settings.Default...)
	r.pollExclude = append([]string(nil), settings.PollExclude...)
	clearances := r.clearances
	r.mu.Unlock()
	if r.health != nil {
		for _, id := range changed {
			r.health.reset(id)
		}
	}
	if clearances != nil {
		for _, id := range changed {
			clearances.ResetRoute(id)
		}
	}
}

// Routes 实现 Pool：站点指定了出口则只用其列表里的出口（都不可用时报错，不偷偷回落直连——
// 站点往往正是因为直连被封才指定代理）；未指定时按默认列表，默认列表为空即直连。
// 顺序：列表里有直连时直连最先，其余出口按到该站点的实测延迟从低到高（见 Health.orderByLatency）。
func (r *Registry) Routes(siteID string, preferred []string) ([]Route, error) {
	r.mu.RLock()
	chain := preferred
	explicit := len(chain) > 0
	if !explicit {
		chain = r.defaults
	}
	chain = r.expandGroups(chain)
	r.mu.RUnlock()
	if len(chain) == 0 {
		return []Route{r.directRoute()}, nil
	}
	var routes []Route
	seen := map[string]bool{}
	for _, id := range chain {
		if seen[id] {
			continue
		}
		seen[id] = true
		route, ok, err := r.route(id)
		if err != nil {
			return nil, fmt.Errorf("egress %s: %w", id, err)
		}
		if ok {
			routes = append(routes, route)
		}
	}
	if len(routes) == 0 {
		if explicit {
			return nil, fmt.Errorf("%w (site %s: %s)", ErrNoEgress, siteID, strings.Join(chain, ","))
		}
		return []Route{r.directRoute()}, nil
	}
	r.health.orderByLatency(siteID, routes)
	return routes, nil
}

// PollRoutes 库存轮询用的出口：同 Routes，但剔除 PollExclude 里的出口（组按成员展开）。站点单独指定的出口
// 全被剔除时报错（不偷偷换出口：站点指定出口往往是因为直连被封）；未指定时用默认列表（同样剔除），再为空则直连。
func (r *Registry) PollRoutes(siteID string, preferred []string) ([]Route, error) {
	r.mu.RLock()
	excluded := map[string]bool{}
	for _, id := range r.expandGroups(r.pollExclude) {
		if id != Direct {
			excluded[id] = true
		}
	}
	defaults := r.defaults
	r.mu.RUnlock()
	if len(excluded) == 0 {
		return r.Routes(siteID, preferred)
	}
	filter := func(routes []Route) []Route {
		kept := routes[:0:0]
		for _, route := range routes {
			if !excluded[route.ID] {
				kept = append(kept, route)
			}
		}
		return kept
	}
	if len(preferred) > 0 {
		// The site chose its exits on purpose (often: the merchant bans this server's own IP). If every one of
		// them is excluded from polling, fail visibly instead of quietly polling from somewhere else.
		routes, err := r.Routes(siteID, preferred)
		if err != nil {
			return nil, err
		}
		if kept := filter(routes); len(kept) > 0 {
			return kept, nil
		}
		return nil, fmt.Errorf("%w (site %s: every exit in its priority is excluded from polling)", ErrNoEgress, siteID)
	}
	if len(defaults) > 0 {
		routes, err := r.Routes(siteID, defaults)
		if err != nil && !errors.Is(err, ErrNoEgress) {
			return nil, err
		}
		if kept := filter(routes); len(kept) > 0 {
			return kept, nil
		}
	}
	return []Route{r.directRoute()}, nil
}

// expandGroups 把组 ID 按顺序展开成组内出口（调用方持读锁）；未知 ID 原样保留，由 route 判断。
func (r *Registry) expandGroups(chain []string) []string {
	if len(r.groups) == 0 {
		return chain
	}
	out := make([]string, 0, len(chain))
	for _, id := range chain {
		if members, ok := r.groups[id]; ok {
			out = append(out, members...)
			continue
		}
		out = append(out, id)
	}
	return out
}

func (r *Registry) directRoute() Route {
	return Route{ID: Direct, Name: "直连", Client: r.direct, Chrome: r.chromeDirect}
}

// Route 单个出口（测试连通性、下载订阅用）；组取第一个可用成员。
func (r *Registry) Route(id string) (Route, error) {
	r.mu.RLock()
	members, isGroup := r.groups[id]
	r.mu.RUnlock()
	if isGroup {
		for _, member := range members {
			if route, ok, err := r.route(member); err == nil && ok {
				return route, nil
			}
		}
		return Route{}, fmt.Errorf("egress group %s has no usable exit", id)
	}
	route, ok, err := r.route(id)
	if err != nil {
		return Route{}, err
	}
	if !ok {
		return Route{}, fmt.Errorf("egress %s not found or disabled", id)
	}
	return route, nil
}

// OrderedRoutes 按给定顺序展开出口组并返回可用出口（跳过不存在、已停用或地址无效的出口，不按延迟重排）。
func (r *Registry) OrderedRoutes(ids []string) []Route {
	if len(ids) == 0 {
		return nil
	}
	r.mu.RLock()
	expanded := r.expandGroups(ids)
	r.mu.RUnlock()
	var out []Route
	seen := make(map[string]bool, len(expanded))
	for _, id := range expanded {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if route, ok, err := r.route(id); err == nil && ok {
			out = append(out, route)
		}
	}
	return out
}

func (r *Registry) route(id string) (Route, bool, error) {
	if id == Direct {
		return r.directRoute(), true, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	proxy, ok := r.proxies[id]
	if !ok || !proxy.Enabled || strings.TrimSpace(proxy.URL) == "" {
		return Route{}, false, nil
	}
	client, ok := r.clients[proxy.URL]
	if !ok {
		httpClient, err := fetch.NewHTTPClient(r.timeout, proxy.URL)
		if err != nil {
			return Route{}, false, err
		}
		client = httpClient
		r.clients[proxy.URL] = client
	}
	chrome, ok := r.chromeClients[proxy.URL]
	if !ok {
		chrome = fetch.NewChromeClient(r.timeout, proxy.URL)
		r.chromeClients[proxy.URL] = chrome
	}
	return Route{ID: proxy.ID, Name: cmp.Or(proxy.Name, proxy.ID), Client: client, Chrome: chrome, Proxy: proxy.URL}, true, nil
}

// Health 出口冷却状态，跨请求共享。连接失败：代理连不上按出口全局冷却，目标 host 连不上按「出口 + host」冷却；
// 限流按「站点 + 出口 + 路径前缀」冷却（站点往往只封部分页面，如 usvps24 封下单页但库存接口照常）。
// 过期条目在读写时顺手删除。
type Health struct {
	mu      sync.Mutex
	until   map[coolKey]time.Time
	latency map[latencyKey]latencySample
	// streak 站点 + 出口的连续失败次数，成功清零。
	streak map[latencyKey]int
	now    func() time.Time
}

// latencyKey 站点 + 出口：同一出口到不同商家的延迟差别很大。
type latencyKey struct {
	site  string
	route string
}

// latencySample 指数滑动平均的请求耗时与最后一次测量时间。
type latencySample struct {
	avg time.Duration
	at  time.Time
}

const (
	// latencyWeight 新样本在滑动平均里的权重。
	latencyWeight = 0.3
	// latencyTTL 超过这么久没测到的延迟视为未知（出口线路会变）。
	latencyTTL = time.Hour
)

// coolKey 冷却范围；site 为空表示连接冷却，scope 为空表示整个出口。
type coolKey struct {
	site  string
	route string
	scope string
}

// NewHealth 创建冷却表。
func NewHealth() *Health {
	return &Health{until: map[coolKey]time.Time{}, latency: map[latencyKey]latencySample{}, streak: map[latencyKey]int{}, now: time.Now}
}

func (h *Health) cooling(keys ...coolKey) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	var wait time.Duration
	for _, key := range keys {
		until, ok := h.until[key]
		if !ok {
			continue
		}
		if !until.After(now) {
			delete(h.until, key)
			continue
		}
		wait = max(wait, until.Sub(now))
	}
	return wait
}

func (h *Health) cool(key coolKey, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for other, until := range h.until {
		if !until.After(now) {
			delete(h.until, other)
		}
	}
	if until := now.Add(d); until.After(h.until[key]) {
		h.until[key] = until
	}
}

// fail 记一次出口失败，返回连续失败次数。
func (h *Health) fail(siteID, routeID string) int {
	if h == nil || siteID == "" {
		return 1
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := latencyKey{site: siteID, route: routeID}
	h.streak[key]++
	return h.streak[key]
}

// failures 出口在该站点的连续失败次数。
func (h *Health) failures(siteID, routeID string) int {
	if h == nil || siteID == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streak[latencyKey{site: siteID, route: routeID}]
}

// succeed 出口请求成功：连续失败清零。
func (h *Health) succeed(siteID, routeID string) {
	if h == nil || siteID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.streak, latencyKey{site: siteID, route: routeID})
}

// Rotated 出口在该站点连续失败达到 rotateAfter 次，已轮换到链尾。
func (h *Health) Rotated(siteID, routeID string) bool {
	return h.failures(siteID, routeID) >= rotateAfter
}

// backoff 第 streak 次连续失败的冷却：基础冷却按 2^(streak-1) 翻倍，至多 maxBackoff（基础冷却本身更长时不缩短）。
func backoff(base time.Duration, streak int) time.Duration {
	d := base
	for i := 1; i < streak && d < maxBackoff; i++ {
		d *= 2
	}
	return max(base, min(d, maxBackoff))
}

// recordLatency 记一次成功的普通请求耗时（不含过质询、重试），用于给出口排序。
func (h *Health) recordLatency(siteID, routeID string, d time.Duration) {
	if h == nil || siteID == "" || d <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := latencyKey{site: siteID, route: routeID}
	now := h.now()
	if old, ok := h.latency[key]; ok && now.Sub(old.at) < latencyTTL {
		d = time.Duration(float64(old.avg)*(1-latencyWeight) + float64(d)*latencyWeight)
	}
	h.latency[key] = latencySample{avg: d, at: now}
}

// Latency 出口到站点的平均请求耗时；没测过或已过期时 ok 为 false。
func (h *Health) Latency(siteID, routeID string) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sample, ok := h.latency[latencyKey{site: siteID, route: routeID}]
	if !ok || h.now().Sub(sample.at) >= latencyTTL {
		return 0, false
	}
	return sample.avg, true
}

// orderByLatency 原地排序：直连最先；其余有实测延迟的按从低到高，没测过的排在后面并保持配置顺序；
// 连续失败被轮换的出口（含直连）排最后。
func (h *Health) orderByLatency(siteID string, routes []Route) {
	rank := func(route Route) (int, time.Duration) {
		if h.Rotated(siteID, route.ID) {
			return 3, 0
		}
		if route.ID == Direct {
			return 0, 0
		}
		if d, ok := h.Latency(siteID, route.ID); ok {
			return 1, d
		}
		return 2, 0
	}
	slices.SortStableFunc(routes, func(a, b Route) int {
		ga, da := rank(a)
		gb, db := rank(b)
		return cmp.Or(cmp.Compare(ga, gb), cmp.Compare(da, db))
	})
}

// reset 清除某出口的全部冷却（代理地址变更后旧 IP 的封禁不再适用）。
func (h *Health) reset(routeID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key := range h.until {
		if key.route == routeID {
			delete(h.until, key)
		}
	}
}

// RateLimitedRoutes 站点当前因 429 / 拦截处于冷却、且未被轮换的出口数（任意路径范围）。非零时调度器拉长轮询间隔，
// 免得回退到下一个出口后仍按原节奏请求，把出口一个个都轮封。
func (h *Health) RateLimitedRoutes(siteID string) int {
	if h == nil || siteID == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	routes := map[string]bool{}
	for key, until := range h.until {
		// 已轮换到链尾的出口冷却期间不会再被请求，不用为它放慢节奏。
		if key.site == siteID && until.After(now) && h.streak[latencyKey{site: siteID, route: key.route}] < rotateAfter {
			routes[key.route] = true
		}
	}
	return len(routes)
}

// Cooling 出口对该请求剩余的冷却时间（取连接冷却、站点域名冷却与路径限流冷却的最大者）。
func (h *Health) Cooling(siteID, routeID, rawURL string) time.Duration {
	host := hostOf(rawURL)
	return h.cooling(
		coolKey{route: routeID},
		coolKey{route: routeID, scope: host},
		coolKey{site: siteID, route: routeID, scope: host},
		limitKey(siteID, routeID, rawURL),
	)
}

// limitKey 限流范围：站点 + 出口 + host + 路径第一段。
func limitKey(siteID, routeID, rawURL string) coolKey {
	scope := rawURL
	if parsed, err := url.Parse(rawURL); err == nil {
		segment := strings.SplitN(strings.TrimPrefix(parsed.Path, "/"), "/", 2)[0]
		scope = parsed.Host + "/" + segment
	}
	return coolKey{site: siteID, route: routeID, scope: scope}
}

func hostOf(rawURL string) string {
	if parsed, err := url.Parse(rawURL); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return rawURL
}

// Browser 真实浏览器回落（如 *fetch.FlareSolverrClient），proxyURL 为出口代理（空为直连）。
type Browser interface {
	Do(ctx context.Context, session *fetch.Session, req *fetch.Request, proxyURL string) (*fetch.Response, error)
}

// Client 按优先级依次尝试出口的 fetch.Client。
type Client struct {
	SiteID string
	Routes []Route
	Health *Health
	// Clearances 跨会话共享的 Cloudflare 放行凭证缓存与单飞锁（可为 nil）。
	Clearances *ClearanceCache
	Log        *slog.Logger
	// Browser 非空时，所有出口都被质询后在其中一个出口上用浏览器过质询；为空则把质询错误原样返回。
	Browser Browser
	// PreferChrome 为 true 时（站点设为 flaresolverr）始终优先用 Chrome TLS/H2 指纹客户端；
	// 为 false（direct）时普通请求走标准客户端，命中缓存或过完质询拿到 cf_clearance 后自动切换 Chrome 客户端。
	PreferChrome bool
	// RateLimitCooldown 429 未带 Retry-After 时的冷却，0 为 1 小时（见 provider.Meta.RateLimitCooldown）。
	RateLimitCooldown time.Duration
	// RetryDelay 单出口瞬时错误重试前的等待时间；0 默认 1 秒。
	RetryDelay time.Duration
}

// orderedRoutes 最近被质询、又没有放行凭证的出口排到后面，免得每次都先撞一次质询；其余保持原顺序。
// 同一客户端的读取、提交与验证码求解共用这个顺序，落在同一出口上。
func (c *Client) orderedRoutes(rawURL string) []Route {
	host := hostOf(rawURL)
	clean := make([]Route, 0, len(c.Routes))
	var challenged []Route
	for _, route := range c.Routes {
		if c.Clearances.needsSolve(route.ID, host) {
			challenged = append(challenged, route)
			continue
		}
		clean = append(clean, route)
	}
	return append(clean, challenged...)
}

// Do 实现 fetch.Client。
func (c *Client) Do(ctx context.Context, session *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	if len(c.Routes) == 0 {
		return nil, ErrNoEgress
	}
	candidates := make([]Route, 0, len(c.Routes))
	var soonest time.Duration
	var skipped []string
	for _, route := range c.orderedRoutes(req.URL) {
		wait := c.Health.Cooling(c.SiteID, route.ID, req.URL)
		if wait <= 0 {
			candidates = append(candidates, route)
			continue
		}
		if len(candidates) == 0 {
			skipped = append(skipped, route.ID)
		}
		if soonest == 0 || wait < soonest {
			soonest = wait
		}
	}
	if len(candidates) == 0 {
		// 全部冷却：不发请求。被限流的页面再访问只会让站点重新计时。
		return nil, errAllCooling(soonest)
	}
	for _, id := range skipped {
		if c.Health.Rotated(c.SiteID, id) {
			// 连续失败已被轮换下去：备用出口就是当前的正常出口，不算降级。
			continue
		}
		// 首选出口还在冷却（被限流 / 拦截 / 连不上）：本轮能成功也只是靠备用出口，算降级。
		fetch.NoteDegraded(ctx, "出口 "+id+" 冷却中")
	}
	cooler := c
	if req.ThirdParty {
		// 冷却写进一次性的表，不影响站点。
		scratch := *c
		scratch.Health = NewHealth()
		cooler = &scratch
	}
	var resp *fetch.Response
	var err error
	// 过一次质询要开浏览器、耗时十几秒到两分钟，而不少站点只质询部分出口：GET 先把出口都试一遍，都被质询才过。
	// POST 不为质询换出口（表单、验证码 token 可能绑定 IP），原地过。
	deferSolve := c.Browser != nil && !req.NoFallback && idempotent(req.Method)
	var challenged []Route
	var challengeErr error
	for i, route := range candidates {
		resp, err = c.attempt(ctx, session, req, route, !deferSolve)
		if deferSolve && fetch.IsChallenge(err) {
			c.Clearances.markChallenged(route.ID, hostOf(req.URL))
			challenged = append(challenged, route)
			challengeErr = err
			continue
		}
		if err == nil && !fetch.IsCloudflareBlock(resp) && !(idempotent(req.Method) && (isTransientGateway(resp) || fetch.IsEmptyPage(resp))) {
			fetch.NoteRoute(ctx, route.ID)
			cooler.Health.succeed(c.SiteID, route.ID)
			return resp, nil
		}
		if req.NoFallback {
			return resp, err
		}
		reason, ok := cooler.fallbackReason(ctx, req, route, resp, err)
		if !ok {
			return resp, err
		}
		if i == len(candidates)-1 {
			if len(challenged) > 0 {
				break
			}
			// 只有一条可用出口时，对幂等请求的瞬时超时/断连或网关 5xx 原线快速重试一次，避免单次网络抖动直接判失败。
			if len(candidates) == 1 && canSingleRouteRetry(ctx, req, resp, err) {
				delay := cmp.Or(c.RetryDelay, defaultRetryDelay)
				if c.Log != nil {
					c.Log.Info("egress retry", "site", c.SiteID, "route", route.ID, "reason", reason, "delay", delay, "err", err)
				}
				fetch.NoteDegraded(ctx, "出口 "+route.ID+" 重试（"+reason+"）")
				if sleepContext(ctx, delay) {
					resp, err = c.attempt(ctx, session, req, route, true)
				}
				if err == nil && resp != nil && !fetch.IsCloudflareBlock(resp) && !isTransientGateway(resp) {
					fetch.NoteRoute(ctx, route.ID)
					cooler.Health.succeed(c.SiteID, route.ID)
				}
			}
			return resp, err
		}
		if c.Log != nil {
			c.Log.Info("egress fallback", "site", c.SiteID, "route", route.ID, "next", candidates[i+1].ID, "reason", reason, "err", err)
		}
		fetch.NoteDegraded(ctx, "出口 "+route.ID+" "+reason+"，改走 "+candidates[i+1].ID)
	}
	if len(challenged) == 0 {
		return resp, err
	}
	route := c.pickSolveRoute(challenged, hostOf(req.URL))
	resp, err = c.solveChallenge(ctx, session, req, route, hostOf(req.URL), challengeErr)
	if err == nil && !fetch.IsCloudflareBlock(resp) {
		fetch.NoteRoute(ctx, route.ID)
		cooler.Health.succeed(c.SiteID, route.ID)
		return resp, nil
	}
	var paused *SolvePausedError
	var busy *fetch.BrowserBusyError
	if !errors.As(err, &paused) && !errors.As(err, &busy) {
		cooler.fallbackReason(ctx, req, route, resp, err)
	}
	return resp, err
}

// pickSolveRoute 在被质询的出口里选一个过质询：取退避剩余时间最短的，相同时按优先级。
func (c *Client) pickSolveRoute(routes []Route, host string) Route {
	best, bestWait := routes[0], c.Clearances.solveWait(routes[0].ID, host)
	for _, route := range routes[1:] {
		if wait := c.Clearances.solveWait(route.ID, host); wait < bestWait {
			best, bestWait = route, wait
		}
	}
	return best
}

// EgressFor 对 rawURL 的请求接下来会用的出口 ID 与代理地址（第一个未冷却的出口；直连 ID 为 "direct"、代理为空串）。
// 没有可用出口时返回与 Do 相同的错误。
func (c *Client) EgressFor(rawURL string) (string, string, error) {
	if len(c.Routes) == 0 {
		return "", "", ErrNoEgress
	}
	var soonest time.Duration
	for _, route := range c.orderedRoutes(rawURL) {
		wait := c.Health.Cooling(c.SiteID, route.ID, rawURL)
		if wait <= 0 {
			return route.ID, route.Proxy, nil
		}
		if soonest == 0 || wait < soonest {
			soonest = wait
		}
	}
	return "", "", errAllCooling(soonest)
}

// ProxyFor 对 rawURL 的请求接下来会用的出口代理（第一个未冷却的出口；直连为空串）。
// 验证码求解服务据此走同一出口：有的站点只认生成 token 与提交表单来自同一 IP。
// 没有可用出口时返回与 Do 相同的错误：空串会被求解服务当成直连，而提交表单的请求此时也发不出去。
func (c *Client) ProxyFor(rawURL string) (string, error) {
	_, proxy, err := c.EgressFor(rawURL)
	return proxy, err
}

func errAllCooling(soonest time.Duration) error {
	return fmt.Errorf("all egress routes cooling down: %w", &fetch.RateLimitError{RetryAfter: soonest})
}

// cfClearance Cloudflare 过质询后下发的放行 Cookie（绑定出口 IP 与 UA）。
const cfClearance = "cf_clearance"

// chromeOrClient 有 Chrome TLS/H2 指纹客户端时优先用它，否则回落标准 HTTP 客户端。
func chromeOrClient(route Route) fetch.Client {
	if route.Chrome != nil {
		return route.Chrome
	}
	return route.Client
}

// canDirectBrowser 浏览器（FlareSolverr）能否原样表达该请求：普通 GET 或表单 POST，无自定义头、无 JSON、需跟随跳转。
func canDirectBrowser(req *fetch.Request) bool {
	if req.JSON != nil || len(req.Header) > 0 || req.NoRedirect {
		return false
	}
	return req.Method == "" || req.Method == http.MethodGet || req.Method == http.MethodPost
}

// attempt 用一个出口发请求。solve 为 true 且配置了 Browser 时，遇到 Cloudflare 质询在同一出口过质询、
// 缓存 (cf_clearance, UA) 供同出口同域名所有会话复用，并用 Chrome 指纹客户端重放原始请求；否则返回质询错误。
func (c *Client) attempt(ctx context.Context, session *fetch.Session, req *fetch.Request, route Route, solve bool) (*fetch.Response, error) {
	host := hostOf(req.URL)
	if c.Clearances != nil && session != nil && session.Cookie(cfClearance) == "" {
		if cached, ok := c.Clearances.Get(route.ID, host); ok {
			applyClearance(session, cached)
		}
	}
	httpClient := route.Client
	if route.Chrome != nil && (c.PreferChrome || (c.Browser != nil && session != nil && session.Cookie(cfClearance) != "")) {
		httpClient = route.Chrome
	}
	started := time.Now()
	resp, err := httpClient.Do(ctx, session, req)
	if err == nil && resp != nil && resp.StatusCode < 400 && !fetch.IsCloudflareBlock(resp) && !req.ThirdParty {
		c.Health.recordLatency(c.SiteID, route.ID, time.Since(started))
	}
	if (fetch.IsChallenge(err) || fetch.IsCloudflareBlock(resp)) && session != nil {
		if stale := session.Cookie(cfClearance); stale != "" {
			// 失效或不匹配的 cf_clearance（站点改了 Cloudflare 规则、换了出口 IP 或浏览器升级）会被直接拦截，
			// 带着它连浏览器也过不去（FlareSolverr 会误报 IP 被封）：清缓存、丢 Cookie 后重试一次。
			c.Clearances.Invalidate(route.ID, host, stale)
			session.DropCookie(cfClearance)
			resp, err = httpClient.Do(ctx, session, req)
		}
	}
	resp, err = c.passAnubis(ctx, httpClient, session, req, route, resp, err)
	if !solve || c.Browser == nil || !fetch.IsChallenge(err) {
		return resp, err
	}
	return c.solveChallenge(ctx, session, req, route, host, err)
}

// anubisAttempts 一次请求里解 Anubis 质询的次数上限：站点多实例时答案偶尔落到不认识该质询的实例上被拒。
const anubisAttempts = 3

// passAnubis 遇到 Anubis 工作量证明页时在同一出口上算出答案并提交（通行 Cookie 进会话），再重发原请求。
// 解不了（算法不支持、难度过高、一直被拒）时原样返回拦截错误，由上层换出口。
func (c *Client) passAnubis(ctx context.Context, httpClient fetch.Client, session *fetch.Session, req *fetch.Request, route Route, resp *fetch.Response, err error) (*fetch.Response, error) {
	if session == nil || !idempotent(req.Method) {
		return resp, err
	}
	for i := 0; i < anubisAttempts && ctx.Err() == nil; i++ {
		var blocked *fetch.BlockedError
		if !errors.As(err, &blocked) || blocked.Kind != "anubis" {
			break
		}
		passURL, ok := fetch.AnubisPassURL(resp)
		if !ok {
			break
		}
		if c.Log != nil {
			c.Log.Info("anubis challenge solving", "site", c.SiteID, "route", route.ID, "url", req.URL, "attempt", i+1)
		}
		fetch.NoteChallenge(ctx)
		_, _ = httpClient.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: passURL})
		resp, err = httpClient.Do(ctx, session, req)
	}
	return resp, err
}

// solveChallenge 经由 Browser 过 Cloudflare 质询（同 route+host 单飞去重），并把拿到的
// cf_clearance + UA 写入共享缓存与当前会话，再按请求形态返回结果或用 Chrome 客户端重放原始请求。
// 该出口近期屡次失败时不开浏览器，返回包着 challenge（站点给出的质询错误）的 SolvePausedError。
func (c *Client) solveChallenge(ctx context.Context, session *fetch.Session, req *fetch.Request, route Route, host string, challenge error) (*fetch.Response, error) {
	directBrowser := canDirectBrowser(req)
	var browserResp *fetch.Response

	cl, shared, err := c.Clearances.Do(ctx, route.ID, host, func() (Clearance, error) {
		browserReq := req
		if !directBrowser {
			browserReq = &fetch.Request{Method: http.MethodGet, URL: req.URL}
		}
		if wait := c.Clearances.beginSolve(route.ID, host); wait > 0 {
			return Clearance{}, &SolvePausedError{RetryAfter: wait, Err: challenge}
		}
		if c.Log != nil {
			c.Log.Info("cloudflare challenge solving", "site", c.SiteID, "route", route.ID, "host", host, "url", browserReq.URL)
		}
		fetch.NoteChallenge(ctx)
		resp, bErr := c.Browser.Do(ctx, session, browserReq, route.Proxy)
		// 调用方主动取消、没排上浏览器名额都不说明浏览器过不了盾，不计入。
		var busy *fetch.BrowserBusyError
		if !errors.Is(ctx.Err(), context.Canceled) && !errors.As(bErr, &busy) {
			c.Clearances.endSolve(route.ID, host, bErr == nil)
		}
		if bErr != nil {
			return Clearance{}, bErr
		}
		browserResp = resp
		cookie := extractClearance(session)
		ua := ""
		if session != nil {
			ua = session.UserAgent()
		}
		return Clearance{Cookie: cookie, UserAgent: ua}, nil
	})
	if err != nil {
		return nil, err
	}
	if shared {
		applyClearance(session, cl)
		return chromeOrClient(route).Do(ctx, session, req)
	}
	if directBrowser && browserResp != nil {
		// Chrome 打开 JSON / 纯文本接口时会包一层 <html>...<body><pre>...</pre></body></html>；
		// 拿到 cf_clearance 后用 Chrome 指纹客户端重放原始请求以取得裸响应与完整响应头，
		// 若重放失败再回落剥离 <pre> 壳。
		if unwrapped, wrapped := fetch.UnwrapChromePre(browserResp.Body); wrapped {
			if replay, rErr := chromeOrClient(route).Do(ctx, session, req); rErr == nil {
				return replay, nil
			}
			copied := *browserResp
			copied.Body = unwrapped
			return &copied, nil
		}
		return browserResp, nil
	}
	return chromeOrClient(route).Do(ctx, session, req)
}

// fallbackReason 判断能否换下一个出口，并按原因冷却当前出口。
func (c *Client) fallbackReason(ctx context.Context, req *fetch.Request, route Route, resp *fetch.Response, err error) (string, bool) {
	if ctx.Err() != nil {
		return "", false
	}
	reason, ok := c.classifyFailure(req, route, resp, err)
	if ok {
		c.Health.fail(c.SiteID, route.ID)
	}
	return reason, ok
}

// classifyFailure 判断失败能否换出口并按原因冷却该出口；同站点连续失败时冷却逐次翻倍（见 backoff）。
func (c *Client) classifyFailure(req *fetch.Request, route Route, resp *fetch.Response, err error) (string, bool) {
	streak := c.Health.failures(c.SiteID, route.ID) + 1
	cool := func(key coolKey, d time.Duration) { c.Health.cool(key, backoff(d, streak)) }
	var rateLimit *fetch.RateLimitError
	if errors.As(err, &rateLimit) {
		// 站点拒绝了请求、未处理：任何方法都可换线。
		wait := cmp.Or(rateLimit.RetryAfter, c.RateLimitCooldown, defaultRateLimitCooldown)
		cool(limitKey(c.SiteID, route.ID, req.URL), wait)
		return "rate limited", true
	}
	var blocked *fetch.BlockedError
	if errors.As(err, &blocked) {
		// 反爬墙按 IP 拦截：该出口对这个站点冷却，换下一个出口；调度器按限流同样放慢节奏。
		cool(limitKey(c.SiteID, route.ID, req.URL), cmp.Or(c.RateLimitCooldown, defaultRateLimitCooldown))
		return "blocked by " + blocked.Kind, true
	}
	if isConnectError(err) {
		key := coolKey{route: route.ID, scope: hostOf(req.URL)}
		if proxyFault(route, err) {
			key.scope = ""
		}
		cool(key, connectCooldown)
		return "connect failed", true
	}
	if idempotent(req.Method) && (fetch.IsChallenge(err) || fetch.IsCloudflareBlock(resp)) {
		cool(coolKey{site: c.SiteID, route: route.ID, scope: hostOf(req.URL)}, challengeCooldown)
		return "cloudflare blocked", true
	}
	if err == nil && idempotent(req.Method) && fetch.IsEmptyPage(resp) {
		// GET 拿到空白文档：源站按 IP 丢弃了请求（LowEndRack），按拦截处理。
		cool(limitKey(c.SiteID, route.ID, req.URL), cmp.Or(c.RateLimitCooldown, defaultRateLimitCooldown))
		return "blocked by empty page", true
	}
	if idempotent(req.Method) && isTransientGateway(resp) {
		return fmt.Sprintf("http %d", resp.StatusCode), true
	}
	if idempotent(req.Method) && isNetworkError(err) {
		// 请求可能已到达站点；只有幂等请求可以安全重发。
		return "network error", true
	}
	return "", false
}

// isTransientGateway 源站或 Cloudflare 边缘偶发网关错误（不含 Cloudflare 人机质询页）。
func isTransientGateway(resp *fetch.Response) bool {
	if resp == nil || fetch.IsCloudflareChallenge(resp) {
		return false
	}
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		520, 522, 524:
		return true
	}
	return false
}

// canSingleRouteRetry 单出口时是否值得原地快速重试一次：仅限幂等请求的瞬时网关 5xx，
// 或非明确拒绝连接的传输层超时/断连（调用方 ctx 仍未取消）。
func canSingleRouteRetry(ctx context.Context, req *fetch.Request, resp *fetch.Response, err error) bool {
	if ctx.Err() != nil || !idempotent(req.Method) {
		return false
	}
	if isTransientGateway(resp) {
		return true
	}
	if !isNetworkError(err) {
		return false
	}
	return !isConnectError(err) || isTimeoutError(err)
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func idempotent(method string) bool {
	switch strings.ToUpper(method) {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// isConnectError 连接阶段失败（拨号、代理握手、DNS）：请求尚未发出，任何方法都可安全重试。
func isConnectError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" || opErr.Op == "proxyconnect" || strings.HasPrefix(opErr.Op, "socks") {
			return true
		}
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// proxyFault 连接失败是否出在代理本身（拨号 / 握手代理失败），而非目标站点不可达。
// 直连出口连不上只说明目标站点挂了，不能让其它站点也绕开直连。
func proxyFault(route Route, err error) bool {
	if route.Proxy == "" {
		return false
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && (opErr.Op == "proxyconnect" || strings.HasPrefix(opErr.Op, "socks"))
}

// isNetworkError 传输层错误（含超时、连接被重置），不含 HTTP 状态与质询。
func isNetworkError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}
