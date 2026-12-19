package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/egress"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/proxypool"
	"github.com/genguzzz/restockd/internal/store"
)

// ProxyPoolKey 节点池在 settings 表里的键。
const ProxyPoolKey = "proxypool"

const (
	subscriptionFetchTimeout = 30 * time.Second
	proxyRefreshTick         = 5 * time.Minute
	proxyTestWorkers         = 8
)

// startProxyPool 载入节点池并启动内置 sing-box。
func (e *Engine) startProxyPool(ctx context.Context) error {
	var state proxypool.State
	if err := e.store.GetSetting(ctx, ProxyPoolKey, &state); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("load proxy pool: %w", err)
	}
	opts := e.proxyOpts
	if opts.Runner == nil {
		opts.Runner = proxypool.NewSingBoxRunner()
	}
	opts.Persist = func(ctx context.Context, state proxypool.State) error {
		return e.store.PutSetting(context.WithoutCancel(ctx), ProxyPoolKey, state)
	}
	opts.Fetch = e.fetchSubscription
	e.proxyPool = proxypool.New(state, opts)
	if msg, _ := e.proxyPool.Status()["error"].(string); msg != "" {
		e.log.Warn("sing-box not running", "err", msg)
	}
	return nil
}

// composeEgress 设置里的代理 + 节点池出口（节点与订阅整组）。
func (e *Engine) composeEgress(base egress.Settings) egress.Settings {
	if e.proxyPool == nil {
		return base
	}
	exits, groups := e.proxyPool.Exits()
	out := egress.Settings{Proxies: slices.Clone(base.Proxies), Default: base.Default, PollExclude: base.PollExclude, Groups: map[string][]string{}}
	for _, exit := range exits {
		out.Proxies = append(out.Proxies, egress.Proxy{ID: exit.ID, Name: exit.Name, URL: exit.URL, Enabled: exit.Enabled})
	}
	for _, group := range groups {
		out.Groups[group.ID] = group.Nodes
	}
	return out
}

// syncProxyEgress 节点池变化后：重建出口登记表、清掉站点 / 关注里已不存在的节点出口、推送新状态。
func (e *Engine) syncProxyEgress(ctx context.Context) {
	settings := e.Settings()
	e.egress.Apply(e.composeEgress(settings.Egress))
	if err := e.pruneSiteEgress(context.WithoutCancel(ctx), settings.Egress); err != nil {
		e.log.Warn("prune site egress", "err", err)
	}
	e.bus.Publish("proxypool", e.ProxyPoolView())
}

// fetchSubscription 经指定出口下载订阅。
func (e *Engine) fetchSubscription(ctx context.Context, egressID, rawURL string) (string, http.Header, error) {
	route, err := e.egress.Route(cmp.Or(egressID, egress.Direct))
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, subscriptionFetchTimeout)
	defer cancel()
	session, err := fetch.NewSession(rawURL, nil, proxypool.SubUserAgent)
	if err != nil {
		return "", nil, err
	}
	resp, err := route.Client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: rawURL,
		Header: http.Header{"User-Agent": {proxypool.SubUserAgent}, "Accept": {"*/*"}}})
	if err != nil {
		return "", nil, fmt.Errorf("download subscription: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("download subscription: http %d", resp.StatusCode)
	}
	return string(resp.Body), resp.Header, nil
}

// proxyRefresher 按各订阅的自动更新间隔刷新。
func (e *Engine) proxyRefresher() {
	defer e.wg.Done()
	ticker := time.NewTicker(proxyRefreshTick)
	defer ticker.Stop()
	for {
		for _, id := range e.proxyPool.DueRefresh(time.Now()) {
			if _, err := e.RefreshProxySubscription(e.rootCtx, id); err != nil && e.rootCtx.Err() == nil {
				e.log.Warn("refresh proxy subscription", "subscription", id, "err", err)
			}
		}
		select {
		case <-e.rootCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ---- 对外视图与操作 ----

// ProxyPoolStatus 内置 sing-box 状态。
type ProxyPoolStatus struct {
	Running   bool   `json:"running"`
	Version   string `json:"version"`
	Error     string `json:"error,omitempty"`
	Nodes     int    `json:"nodes"`
	StartedAt string `json:"started_at,omitempty"`
}

// ProxySubscriptionView 订阅（地址打码）。
type ProxySubscriptionView struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	URLMasked   string             `json:"url_masked"`
	Enabled     bool               `json:"enabled"`
	UpdateHours int                `json:"update_hours"`
	Egress      string             `json:"egress"`
	GroupID     string             `json:"group_id"`
	UpdatedAt   *time.Time         `json:"updated_at,omitempty"`
	LastError   string             `json:"last_error,omitempty"`
	NodeCount   int                `json:"node_count"`
	Traffic     *proxypool.Traffic `json:"traffic,omitempty"`
}

// ProxyNodeView 节点（不含出站配置里的密码等）。
type ProxyNodeView struct {
	ID         string                `json:"id"`
	Name       string                `json:"name"`
	Type       string                `json:"type"`
	Server     string                `json:"server"`
	Port       int                   `json:"port"`
	Source     string                `json:"source"`
	SourceName string                `json:"source_name"`
	Enabled    bool                  `json:"enabled"`
	LocalPort  int                   `json:"local_port"`
	Test       *proxypool.TestResult `json:"test,omitempty"`
}

// ProxyPoolView 代理订阅页的完整数据。
type ProxyPoolView struct {
	Status        ProxyPoolStatus         `json:"status"`
	Subscriptions []ProxySubscriptionView `json:"subscriptions"`
	Nodes         []ProxyNodeView         `json:"nodes"`
}

// ProxyPoolView 当前节点池视图。
func (e *Engine) ProxyPoolView() ProxyPoolView {
	state := e.proxyPool.Snapshot()
	status := e.proxyPool.Status()
	view := ProxyPoolView{Subscriptions: []ProxySubscriptionView{}, Nodes: []ProxyNodeView{}}
	view.Status.Running, _ = status["running"].(bool)
	view.Status.Version, _ = status["version"].(string)
	view.Status.Error, _ = status["error"].(string)
	view.Status.StartedAt, _ = status["started_at"].(string)
	names := map[string]string{proxypool.ManualSource: "手动导入"}
	counts := map[string]int{}
	for _, node := range state.Nodes {
		counts[node.Source]++
	}
	for _, sub := range state.Subscriptions {
		names[sub.ID] = sub.Name
		item := ProxySubscriptionView{ID: sub.ID, Name: sub.Name, URLMasked: proxypool.MaskURL(sub.URL), Enabled: sub.Enabled,
			UpdateHours: sub.UpdateHours, Egress: sub.Egress, GroupID: proxypool.GroupID(sub.ID), LastError: sub.LastError,
			NodeCount: counts[sub.ID], Traffic: sub.Traffic}
		if !sub.UpdatedAt.IsZero() {
			at := sub.UpdatedAt
			item.UpdatedAt = &at
		}
		view.Subscriptions = append(view.Subscriptions, item)
	}
	for _, node := range state.Nodes {
		item := ProxyNodeView{ID: node.ID, Name: node.Name, Source: node.Source, SourceName: names[node.Source],
			Enabled: node.Enabled, LocalPort: node.LocalPort, Test: node.Test}
		item.Type, _ = node.Outbound["type"].(string)
		item.Server, _ = node.Outbound["server"].(string)
		item.Port = intOf(node.Outbound["server_port"])
		view.Nodes = append(view.Nodes, item)
		if node.Enabled {
			view.Status.Nodes++
		}
	}
	return view
}

func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case interface{ Int64() (int64, error) }:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// proxyErr 节点池的输入错误映射为 ErrInvalid、不存在映射为 store.ErrNotFound。
func proxyErr(err error) error {
	var input *proxypool.InputError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &input):
		return tagged{err: err, tag: ErrInvalid}
	case errors.Is(err, proxypool.ErrNotFound):
		return store.ErrNotFound
	}
	return err
}

func (e *Engine) subscriptionView(id string) ProxySubscriptionView {
	for _, sub := range e.ProxyPoolView().Subscriptions {
		if sub.ID == id {
			return sub
		}
	}
	return ProxySubscriptionView{ID: id}
}

func (e *Engine) checkEgressID(id string) error {
	if id == "" || id == egress.Direct {
		return nil
	}
	if _, err := e.egress.Route(id); err != nil {
		return tagged{err: fmt.Errorf("下载订阅用的出口 %s 不可用: %w", id, err), tag: ErrInvalid}
	}
	return nil
}

// AddProxySubscription 添加订阅并立即下载。下载失败时订阅已保存，返回订阅和错误。
func (e *Engine) AddProxySubscription(ctx context.Context, in proxypool.SubscriptionInput) (ProxySubscriptionView, error) {
	if err := e.checkEgressID(in.Egress); err != nil {
		return ProxySubscriptionView{}, err
	}
	sub, err := e.proxyPool.AddSubscription(ctx, in)
	if sub.ID != "" {
		e.syncProxyEgress(ctx)
	}
	return e.subscriptionView(sub.ID), proxyErr(err)
}

// UpdateProxySubscription 修改订阅。
func (e *Engine) UpdateProxySubscription(ctx context.Context, id string, in proxypool.SubscriptionInput) (ProxySubscriptionView, error) {
	if err := e.checkEgressID(in.Egress); err != nil {
		return ProxySubscriptionView{}, err
	}
	_, err := e.proxyPool.UpdateSubscription(ctx, id, in)
	if errors.Is(err, proxypool.ErrNotFound) {
		return ProxySubscriptionView{}, proxyErr(err)
	}
	e.syncProxyEgress(ctx)
	return e.subscriptionView(id), proxyErr(err)
}

// DeleteProxySubscription 删除订阅及其节点。
func (e *Engine) DeleteProxySubscription(ctx context.Context, id string) error {
	if _, err := e.proxyPool.DeleteSubscription(ctx, id); err != nil {
		return proxyErr(err)
	}
	e.syncProxyEgress(ctx)
	return nil
}

// RefreshProxySubscription 立即下载订阅并更新节点。
func (e *Engine) RefreshProxySubscription(ctx context.Context, id string) (ProxySubscriptionView, error) {
	_, err := e.proxyPool.Refresh(ctx, id)
	if errors.Is(err, proxypool.ErrNotFound) {
		return ProxySubscriptionView{}, proxyErr(err)
	}
	e.syncProxyEgress(ctx)
	return e.subscriptionView(id), proxyErr(err)
}

// ImportProxyNodes 粘贴分享链接导入节点。
func (e *Engine) ImportProxyNodes(ctx context.Context, text string) (proxypool.ImportResult, error) {
	result, err := e.proxyPool.ImportText(ctx, text)
	if err != nil {
		return result, proxyErr(err)
	}
	e.syncProxyEgress(ctx)
	return result, nil
}

// UpdateProxyNode 改名 / 启停节点。
func (e *Engine) UpdateProxyNode(ctx context.Context, id string, in proxypool.NodeInput) (ProxyNodeView, error) {
	if _, err := e.proxyPool.UpdateNode(ctx, id, in); err != nil {
		return ProxyNodeView{}, proxyErr(err)
	}
	e.syncProxyEgress(ctx)
	for _, node := range e.ProxyPoolView().Nodes {
		if node.ID == id {
			return node, nil
		}
	}
	return ProxyNodeView{}, store.ErrNotFound
}

// DeleteProxyNodes 删除节点。
func (e *Engine) DeleteProxyNodes(ctx context.Context, ids []string) (int, error) {
	deleted, err := e.proxyPool.DeleteNodes(ctx, ids)
	if err != nil {
		return 0, proxyErr(err)
	}
	if deleted > 0 {
		e.syncProxyEgress(ctx)
	}
	return deleted, nil
}

// TestProxyNodes 经各节点访问 Cloudflare trace 测延迟和出口 IP；ids 为空测全部启用节点。
func (e *Engine) TestProxyNodes(ctx context.Context, ids []string) (map[string]*proxypool.TestResult, error) {
	if len(ids) == 0 {
		for _, node := range e.ProxyPoolView().Nodes {
			if node.Enabled {
				ids = append(ids, node.ID)
			}
		}
	}
	results := make(map[string]proxypool.TestResult, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, proxyTestWorkers)
	for _, id := range ids {
		if !strings.HasPrefix(id, proxypool.NodePrefix) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			result := proxypool.TestResult{TestedAt: time.Now().UTC()}
			probe, err := e.TestEgress(ctx, id)
			if err != nil {
				result.Error = err.Error()
			} else {
				result.OK, result.Ms, result.IP, result.Loc, result.Error = probe.OK, probe.Ms, probe.IP, probe.Loc, probe.Error
			}
			mu.Lock()
			results[id] = result
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	if err := e.proxyPool.SetTests(context.WithoutCancel(ctx), results); err != nil {
		return nil, err
	}
	e.bus.Publish("proxypool", e.ProxyPoolView())
	out := make(map[string]*proxypool.TestResult, len(results))
	for id, result := range results {
		out[id] = &result
	}
	return out, nil
}

// EgressExit 出口选择框里的一项。
type EgressExit struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // direct / proxy / group / node
	Enabled   bool   `json:"enabled"`
	Group     string `json:"group,omitempty"`
	GroupName string `json:"group_name,omitempty"`
}

// EgressExits 所有可选出口：直连、自建代理，每个订阅先整组再节点，最后手动导入的节点。
func (e *Engine) EgressExits() []EgressExit {
	out := []EgressExit{{ID: egress.Direct, Name: "直连", Kind: "direct", Enabled: true}}
	for _, proxy := range e.Settings().Egress.Proxies {
		out = append(out, EgressExit{ID: proxy.ID, Name: cmp.Or(proxy.Name, proxy.ID), Kind: "proxy", Enabled: proxy.Enabled})
	}
	if e.proxyPool == nil {
		return out
	}
	exits, groups := e.proxyPool.Exits()
	for _, group := range groups {
		subID := strings.TrimPrefix(group.ID, proxypool.GroupPrefix)
		out = append(out, EgressExit{ID: group.ID, Name: group.Name, Kind: "group", Enabled: group.Enabled && len(group.Nodes) > 0, Group: subID, GroupName: group.Name})
		for _, exit := range exits {
			if exit.Group == subID {
				out = append(out, EgressExit{ID: exit.ID, Name: exit.Name, Kind: "node", Enabled: exit.Enabled, Group: subID, GroupName: group.Name})
			}
		}
	}
	for _, exit := range exits {
		if exit.Group == "" {
			out = append(out, EgressExit{ID: exit.ID, Name: exit.Name, Kind: "node", Enabled: exit.Enabled})
		}
	}
	return out
}
