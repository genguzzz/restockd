// 节点池：机场订阅与手动粘贴的分享链接，经内置 sing-box 变成本机代理出口。
//
// 每个启用的节点占一个本机 mixed 入站端口（HTTP + SOCKS5 同端口），出口层把它当作普通代理
// socks5://127.0.0.1:<port> 使用；每个订阅另有一个「整组」出口，站点选它时按顺序展开成组内节点、逐个回退。
// 节点按出站配置去重（NodeKey），端口记在节点上：订阅刷新后同一节点的端口与出口 ID 不变，站点里的选择不失效。
package proxypool

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// ManualSource 手动粘贴导入的节点的来源。
	ManualSource = "manual"
	// NodePrefix / GroupPrefix 节点出口与订阅整组出口的 ID 前缀。
	NodePrefix  = "node-"
	GroupPrefix = "sub-"

	DefaultPortBase  = 23000
	MaxNodes         = 500
	MaxSubscriptions = 30
	// SubUserAgent 机场按 UA 决定返回格式；带 sing-box 字样多数会给通用格式或 sing-box 配置。
	SubUserAgent = "v2rayN/7.10 sing-box"
)

// ErrNotFound 订阅或节点不存在。
var ErrNotFound = errors.New("not found")

// InputError 用户输入有误（接口返回 400）。
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func inputf(format string, a ...any) error { return &InputError{Msg: fmt.Sprintf(format, a...)} }

// Subscription 一个机场订阅。URL 含账号 token，对外只给 MaskURL。
type Subscription struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	Enabled     bool      `json:"enabled"`
	UpdateHours int       `json:"update_hours"`
	Egress      string    `json:"egress,omitempty"` // 下载订阅用的出口，空 = 直连
	UpdatedAt   time.Time `json:"updated_at,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	Traffic     *Traffic  `json:"traffic,omitempty"`
}

// Traffic 订阅响应头 subscription-userinfo（字节；Expire 为 Unix 秒）。
type Traffic struct {
	Upload   int64 `json:"upload"`
	Download int64 `json:"download"`
	Total    int64 `json:"total"`
	Expire   int64 `json:"expire"`
}

// TestResult 节点连通性测试结果。
type TestResult struct {
	OK       bool      `json:"ok"`
	Ms       int64     `json:"ms,omitempty"`
	IP       string    `json:"ip,omitempty"`
	Loc      string    `json:"loc,omitempty"`
	Error    string    `json:"error,omitempty"`
	TestedAt time.Time `json:"tested_at"`
}

// Node 一个节点；ID 即出口 ID。
type Node struct {
	ID        string         `json:"id"`
	Key       string         `json:"key"`
	Name      string         `json:"name"`
	Source    string         `json:"source"`
	Enabled   bool           `json:"enabled"`
	LocalPort int            `json:"local_port"`
	Outbound  map[string]any `json:"outbound"`
	Test      *TestResult    `json:"test,omitempty"`
}

// State 持久化的节点池。
type State struct {
	Subscriptions []Subscription `json:"subscriptions"`
	Nodes         []Node         `json:"nodes"`
}

// Exit 节点池提供给出口层的一个代理出口。
type Exit struct {
	ID        string
	Name      string
	URL       string
	Enabled   bool
	Group     string // 所属订阅 ID；手动导入为空
	GroupName string
}

// Group 订阅整组出口：按顺序展开成组内启用的节点。
type Group struct {
	ID      string
	Name    string
	Enabled bool
	Nodes   []string
}

// FetchFunc 用 egressID 指定的出口下载订阅（空 = 直连），返回正文与响应头。
type FetchFunc func(ctx context.Context, egressID, rawURL string) (body string, header http.Header, err error)

// Options 节点池依赖。
type Options struct {
	Runner   Runner
	PortBase int // 0 = DefaultPortBase；入站只监听 127.0.0.1（无认证，不能对外开放）
	Persist  func(ctx context.Context, state State) error
	Fetch    FetchFunc
	OnChange func()
}

// Pool 节点池。
type Pool struct {
	opts  Options
	mu    sync.Mutex
	state State
	// refreshing 正在下载的订阅：同一订阅同时只刷新一次。
	refreshing map[string]bool
}

// New 用已持久化的 state 构造节点池并启动 sing-box（state 可为零值）。
func New(state State, opts Options) *Pool {
	opts.PortBase = cmp.Or(opts.PortBase, DefaultPortBase)
	p := &Pool{opts: opts, state: state, refreshing: map[string]bool{}}
	p.mu.Lock()
	p.applyLocked()
	p.mu.Unlock()
	return p
}

// GroupID 订阅整组出口 ID。
func GroupID(subID string) string { return GroupPrefix + subID }

// MaskURL 只保留协议和主机：订阅地址里带账号 token。
func MaskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "…"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// Snapshot 当前状态副本。
func (p *Pool) Snapshot() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	return State{Subscriptions: slices.Clone(p.state.Subscriptions), Nodes: slices.Clone(p.state.Nodes)}
}

// Status sing-box 运行状态。
func (p *Pool) Status() map[string]any {
	if p.opts.Runner == nil {
		return map[string]any{"running": false}
	}
	return p.opts.Runner.Status()
}

// Exits 节点出口（按订阅顺序，手动导入的最后）与订阅整组出口。
func (p *Pool) Exits() ([]Exit, []Group) {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := map[string]string{}
	subEnabled := map[string]bool{ManualSource: true}
	for _, sub := range p.state.Subscriptions {
		names[sub.ID] = sub.Name
		subEnabled[sub.ID] = sub.Enabled
	}
	var exits []Exit
	groups := make([]Group, 0, len(p.state.Subscriptions))
	for _, sub := range p.state.Subscriptions {
		group := Group{ID: GroupID(sub.ID), Name: sub.Name, Enabled: sub.Enabled}
		for _, node := range p.state.Nodes {
			if node.Source != sub.ID {
				continue
			}
			exits = append(exits, p.exitLocked(node, sub.ID, sub.Name, sub.Enabled))
			if node.Enabled && sub.Enabled {
				group.Nodes = append(group.Nodes, node.ID)
			}
		}
		groups = append(groups, group)
	}
	for _, node := range p.state.Nodes {
		if _, ok := names[node.Source]; !ok {
			exits = append(exits, p.exitLocked(node, "", "", true))
		}
	}
	return exits, groups
}

func (p *Pool) exitLocked(node Node, group, groupName string, sourceEnabled bool) Exit {
	return Exit{
		ID: node.ID, Name: node.Name, Enabled: node.Enabled && sourceEnabled,
		URL:   "socks5://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(node.LocalPort)),
		Group: group, GroupName: groupName,
	}
}

// SubscriptionInput 新建 / 修改订阅。URL 为空表示不改。
type SubscriptionInput struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Enabled     *bool  `json:"enabled"`
	UpdateHours *int   `json:"update_hours"`
	Egress      string `json:"egress"`
}

func validateSubURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", inputf("订阅地址必须是 http(s) 链接")
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return r < 33 }) {
		return "", inputf("订阅地址里有空白或控制字符")
	}
	return raw, nil
}

func (in SubscriptionInput) apply(sub *Subscription) error {
	if in.URL != "" {
		u, err := validateSubURL(in.URL)
		if err != nil {
			return err
		}
		sub.URL = u
	}
	if name := strings.TrimSpace(in.Name); name != "" {
		sub.Name = CleanName(name, "")
	}
	if sub.Name == "" {
		if u, err := url.Parse(sub.URL); err == nil {
			sub.Name = u.Hostname()
		}
	}
	if in.Enabled != nil {
		sub.Enabled = *in.Enabled
	}
	if in.UpdateHours != nil {
		if *in.UpdateHours < 0 || *in.UpdateHours > 24*30 {
			return inputf("自动更新间隔应为 0–720 小时")
		}
		sub.UpdateHours = *in.UpdateHours
	}
	sub.Egress = strings.TrimSpace(in.Egress)
	return nil
}

// AddSubscription 登记订阅并立即下载；下载失败时订阅仍保存（带错误），可稍后刷新。
func (p *Pool) AddSubscription(ctx context.Context, in SubscriptionInput) (Subscription, error) {
	if in.URL == "" {
		return Subscription{}, inputf("订阅地址必填")
	}
	sub := Subscription{ID: randomID(), Enabled: true, UpdateHours: 24}
	if err := in.apply(&sub); err != nil {
		return Subscription{}, err
	}
	p.mu.Lock()
	if len(p.state.Subscriptions) >= MaxSubscriptions {
		p.mu.Unlock()
		return Subscription{}, inputf("最多 %d 个订阅", MaxSubscriptions)
	}
	if slices.ContainsFunc(p.state.Subscriptions, func(s Subscription) bool { return s.URL == sub.URL }) {
		p.mu.Unlock()
		return Subscription{}, inputf("这个订阅已经添加过")
	}
	p.state.Subscriptions = append(p.state.Subscriptions, sub)
	err := p.commitLocked(ctx)
	p.mu.Unlock()
	if err != nil {
		return Subscription{}, err
	}
	return p.Refresh(ctx, sub.ID)
}

// UpdateSubscription 修改订阅；地址变了会重新下载。
func (p *Pool) UpdateSubscription(ctx context.Context, id string, in SubscriptionInput) (Subscription, error) {
	p.mu.Lock()
	i := slices.IndexFunc(p.state.Subscriptions, func(s Subscription) bool { return s.ID == id })
	if i < 0 {
		p.mu.Unlock()
		return Subscription{}, ErrNotFound
	}
	sub := p.state.Subscriptions[i]
	oldURL := sub.URL
	if err := in.apply(&sub); err != nil {
		p.mu.Unlock()
		return Subscription{}, err
	}
	p.state.Subscriptions[i] = sub
	err := p.commitLocked(ctx)
	p.mu.Unlock()
	if err != nil {
		return Subscription{}, err
	}
	if sub.URL != oldURL {
		return p.Refresh(ctx, id)
	}
	return sub, nil
}

// DeleteSubscription 删除订阅及其节点，返回被删的节点出口 ID 与整组出口 ID。
func (p *Pool) DeleteSubscription(ctx context.Context, id string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.IndexFunc(p.state.Subscriptions, func(s Subscription) bool { return s.ID == id })
	if i < 0 {
		return nil, ErrNotFound
	}
	p.state.Subscriptions = slices.Delete(p.state.Subscriptions, i, i+1)
	removed := []string{GroupID(id)}
	p.state.Nodes = slices.DeleteFunc(p.state.Nodes, func(n Node) bool {
		if n.Source == id {
			removed = append(removed, n.ID)
			return true
		}
		return false
	})
	return removed, p.commitLocked(ctx)
}

// Refresh 下载并解析订阅，与已有节点合并：同一节点保留 ID、端口、启用状态与测试结果，订阅里没有了的删掉。
func (p *Pool) Refresh(ctx context.Context, id string) (Subscription, error) {
	p.mu.Lock()
	i := slices.IndexFunc(p.state.Subscriptions, func(s Subscription) bool { return s.ID == id })
	if i < 0 {
		p.mu.Unlock()
		return Subscription{}, ErrNotFound
	}
	if p.refreshing[id] {
		p.mu.Unlock()
		return Subscription{}, inputf("这个订阅正在更新")
	}
	p.refreshing[id] = true
	sub := p.state.Subscriptions[i]
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.refreshing, id)
		p.mu.Unlock()
	}()

	var parsed *ParseResult
	var traffic *Traffic
	body, header, err := p.opts.Fetch(ctx, sub.Egress, sub.URL)
	if err == nil {
		parsed, err = ParseSubscription(body)
		if raw := header.Get("Subscription-Userinfo"); raw != "" {
			info := ParseUserinfoHeader(raw)
			traffic = &Traffic{Upload: int64(info["upload"]), Download: int64(info["download"]), Total: int64(info["total"]), Expire: int64(info["expire"])}
		}
	}
	if err == nil && len(parsed.Nodes) == 0 {
		err = inputf("订阅里没有可用节点（跳过 %d 条）", len(parsed.Skipped))
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	i = slices.IndexFunc(p.state.Subscriptions, func(s Subscription) bool { return s.ID == id })
	if i < 0 {
		return Subscription{}, ErrNotFound // 下载期间被删了
	}
	sub = p.state.Subscriptions[i]
	if err != nil {
		sub.LastError = trimError(err)
		p.state.Subscriptions[i] = sub
		if commitErr := p.commitLocked(ctx); commitErr != nil {
			return sub, commitErr
		}
		return sub, err
	}
	if err := p.mergeLocked(id, parsed.Nodes, true); err != nil {
		sub.LastError = trimError(err)
		p.state.Subscriptions[i] = sub
		_ = p.commitLocked(ctx)
		return sub, err
	}
	sub.LastError, sub.UpdatedAt = "", time.Now().UTC()
	if traffic != nil {
		sub.Traffic = traffic
	}
	p.state.Subscriptions[i] = sub
	return sub, p.commitLocked(ctx)
}

// ImportResult 粘贴导入结果。
type ImportResult struct {
	Added  int      `json:"added"`
	Total  int      `json:"total"`
	Errors []string `json:"errors"`
}

// ImportText 粘贴的分享链接（或整段订阅内容）导入为手动节点；已有的节点跳过。
func (p *Pool) ImportText(ctx context.Context, text string) (ImportResult, error) {
	parsed, err := ParseSubscription(text)
	if err != nil {
		return ImportResult{}, inputf("%s", err.Error())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	before := len(p.state.Nodes)
	if err := p.mergeLocked(ManualSource, parsed.Nodes, false); err != nil {
		return ImportResult{}, err
	}
	result := ImportResult{Added: len(p.state.Nodes) - before, Total: len(parsed.Nodes), Errors: parsed.Skipped}
	if result.Errors == nil {
		result.Errors = []string{}
	}
	return result, p.commitLocked(ctx)
}

// mergeLocked 把 parsed 并入 source。replace 时删除该来源里不再出现的节点。
func (p *Pool) mergeLocked(source string, parsed []ParsedNode, replace bool) error {
	byKey := map[string]int{}
	for i, node := range p.state.Nodes {
		byKey[node.Key] = i
	}
	seen := map[string]bool{}
	var added []Node
	for _, item := range parsed {
		key := NodeKey(item.Outbound)
		if seen[key] {
			continue
		}
		seen[key] = true
		if i, ok := byKey[key]; ok {
			if p.state.Nodes[i].Source == source {
				p.state.Nodes[i].Name = item.Name
				p.state.Nodes[i].Outbound = item.Outbound
			}
			continue // 已在别的来源里：保留一份
		}
		added = append(added, Node{Key: key, Name: item.Name, Source: source, Enabled: true, Outbound: item.Outbound})
	}
	if replace {
		p.state.Nodes = slices.DeleteFunc(p.state.Nodes, func(n Node) bool { return n.Source == source && !seen[n.Key] })
	}
	if len(p.state.Nodes)+len(added) > MaxNodes {
		return inputf("节点总数超过上限 %d", MaxNodes)
	}
	used := map[int]bool{}
	ids := map[string]bool{}
	for _, node := range p.state.Nodes {
		used[node.LocalPort] = true
		ids[node.ID] = true
	}
	port := p.opts.PortBase
	for _, node := range added {
		for used[port] {
			port++
		}
		used[port] = true
		node.LocalPort = port
		node.ID = nodeID(node.Key, ids)
		ids[node.ID] = true
		p.state.Nodes = append(p.state.Nodes, node)
	}
	return nil
}

func nodeID(key string, taken map[string]bool) string {
	for n := 10; n <= len(key); n += 2 {
		if id := NodePrefix + key[:n]; !taken[id] {
			return id
		}
	}
	return NodePrefix + randomID()
}

// NodeInput 修改节点。
type NodeInput struct {
	Name    string `json:"name"`
	Enabled *bool  `json:"enabled"`
}

// UpdateNode 改名 / 启用停用。
func (p *Pool) UpdateNode(ctx context.Context, id string, in NodeInput) (Node, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.IndexFunc(p.state.Nodes, func(n Node) bool { return n.ID == id })
	if i < 0 {
		return Node{}, ErrNotFound
	}
	if name := strings.TrimSpace(in.Name); name != "" {
		p.state.Nodes[i].Name = CleanName(name, "")
	}
	if in.Enabled != nil {
		p.state.Nodes[i].Enabled = *in.Enabled
	}
	return p.state.Nodes[i], p.commitLocked(ctx)
}

// DeleteNodes 删除节点（订阅里的节点下次刷新会回来，想长期不用请停用）。
func (p *Pool) DeleteNodes(ctx context.Context, ids []string) (int, error) {
	drop := map[string]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	before := len(p.state.Nodes)
	p.state.Nodes = slices.DeleteFunc(p.state.Nodes, func(n Node) bool { return drop[n.ID] })
	deleted := before - len(p.state.Nodes)
	if deleted == 0 {
		return 0, nil
	}
	return deleted, p.commitLocked(ctx)
}

// SetTests 记录测试结果（不重启 sing-box）。
func (p *Pool) SetTests(ctx context.Context, results map[string]TestResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.state.Nodes {
		if result, ok := results[p.state.Nodes[i].ID]; ok {
			result := result
			p.state.Nodes[i].Test = &result
		}
	}
	return p.persistLocked(ctx)
}

// DueRefresh 到了自动更新时间的订阅。
func (p *Pool) DueRefresh(now time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var due []string
	for _, sub := range p.state.Subscriptions {
		if !sub.Enabled || sub.UpdateHours <= 0 || p.refreshing[sub.ID] {
			continue
		}
		if now.Sub(sub.UpdatedAt) >= time.Duration(sub.UpdateHours)*time.Hour {
			due = append(due, sub.ID)
		}
	}
	return due
}

// Shutdown 停止 sing-box。
func (p *Pool) Shutdown() {
	if p.opts.Runner != nil {
		p.opts.Runner.Shutdown()
	}
}

// commitLocked 持久化、重建 sing-box 配置并通知出口层。
func (p *Pool) commitLocked(ctx context.Context) error {
	if err := p.persistLocked(ctx); err != nil {
		return err
	}
	p.applyLocked()
	if p.opts.OnChange != nil {
		go p.opts.OnChange() // 回调会再读节点池，不能在锁里调
	}
	return nil
}

func (p *Pool) persistLocked(ctx context.Context) error {
	if p.opts.Persist == nil {
		return nil
	}
	return p.opts.Persist(ctx, p.state)
}

func (p *Pool) applyLocked() {
	if p.opts.Runner == nil {
		return
	}
	enabledSubs := map[string]bool{ManualSource: true}
	for _, sub := range p.state.Subscriptions {
		enabledSubs[sub.ID] = sub.Enabled
	}
	var nodes []map[string]any
	for _, node := range p.state.Nodes {
		if !node.Enabled || !enabledSubs[node.Source] {
			continue
		}
		nodes = append(nodes, map[string]any{"id": node.ID, "local_port": node.LocalPort, "outbound": node.Outbound})
	}
	if len(nodes) == 0 {
		p.opts.Runner.Apply(nil)
		return
	}
	p.opts.Runner.Apply(BuildSingboxConfig(nodes))
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func trimError(err error) string {
	msg := err.Error()
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}
