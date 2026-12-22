package egress

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

const (
	// defaultClearanceTTL 当浏览器返回的 cf_clearance 没有过期时间时的默认缓存时长。
	defaultClearanceTTL = 25 * time.Minute
	// clearanceExpiryMargin 提前失效缓冲，避免在临界点把刚过期的 cf_clearance 发给站点。
	clearanceExpiryMargin = 30 * time.Second
)

// Clearance 某条出口线路在目标域名上通过 Cloudflare 质询得到的放行凭证。
// Cloudflare 将 cf_clearance 绑定到 (域名, 出口 IP, User-Agent)，与站点业务账号无关，
// 因此同出口 + 同域名的匿名轮询、账号校验与自动锁单可以共享同一份凭证。
type Clearance struct {
	Cookie    *http.Cookie
	UserAgent string
	ExpiresAt time.Time
}

type clearanceKey struct {
	route string
	host  string
}

type clearanceFlight struct {
	done chan struct{}
	cl   Clearance
	err  error
}

// ClearanceCache 跨会话共享的 Cloudflare 放行凭证缓存 + 同 (route, host) 并发去重（singleflight）。
type ClearanceCache struct {
	mu       sync.Mutex
	entries  map[clearanceKey]Clearance
	inflight map[clearanceKey]*clearanceFlight
	now      func() time.Time
	gate     solveGate
}

// NewClearanceCache 创建 Cloudflare 放行凭证缓存。
func NewClearanceCache() *ClearanceCache {
	return &ClearanceCache{
		entries:  map[clearanceKey]Clearance{},
		inflight: map[clearanceKey]*clearanceFlight{},
		now:      time.Now,
		gate:     newSolveGate(),
	}
}

func normHost(host string) string {
	return strings.ToLower(strings.TrimSpace(host))
}

// Get 返回该 (routeID, host) 尚未过期的放行凭证。
func (c *ClearanceCache) Get(routeID, host string) (Clearance, bool) {
	if c == nil {
		return Clearance{}, false
	}
	key := clearanceKey{route: routeID, host: normHost(host)}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.Cookie == nil || entry.Cookie.Value == "" {
		return Clearance{}, false
	}
	if !entry.ExpiresAt.After(c.now().Add(clearanceExpiryMargin)) {
		delete(c.entries, key)
		return Clearance{}, false
	}
	copied := *entry.Cookie
	entry.Cookie = &copied
	return entry, true
}

// Set 缓存新的放行凭证。
func (c *ClearanceCache) Set(routeID, host string, cookie *http.Cookie, userAgent string) Clearance {
	if cookie == nil || cookie.Value == "" {
		return Clearance{}
	}
	now := time.Now()
	if c != nil && c.now != nil {
		now = c.now()
	}
	copied := *cookie
	expiresAt := copied.Expires
	if expiresAt.IsZero() {
		expiresAt = now.Add(defaultClearanceTTL)
	}
	entry := Clearance{Cookie: &copied, UserAgent: userAgent, ExpiresAt: expiresAt}
	if c == nil {
		return entry
	}
	key := clearanceKey{route: routeID, host: normHost(host)}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, existing := range c.entries {
		if !existing.ExpiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	c.entries[key] = entry
	return entry
}

// Invalidate 清除已失效的缓存凭证；仅当缓存里仍是 staleValue（或 staleValue 为空）时才删，
// 避免并发场景下误删其它协程刚刚重新求解出的新凭证。
func (c *ClearanceCache) Invalidate(routeID, host, staleValue string) {
	if c == nil {
		return
	}
	key := clearanceKey{route: routeID, host: normHost(host)}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	if staleValue == "" || entry.Cookie == nil || entry.Cookie.Value == staleValue {
		delete(c.entries, key)
	}
}

// ResetRoute 清除某条出口代理下的全部缓存凭证（代理地址变化后旧 IP 的 cf_clearance 不再有效）。
func (c *ClearanceCache) ResetRoute(routeID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.route == routeID {
			delete(c.entries, k)
		}
	}
}

// Do 对同一 (routeID, host) 的质询求解做并发合并：同一时刻只允许一个协程调用浏览器，
// 其余等待并复用结果；如果进入时缓存中已有更新后的有效凭证则直接返回（shared=true）。
func (c *ClearanceCache) Do(ctx context.Context, routeID, host string, solve func() (Clearance, error)) (cl Clearance, shared bool, err error) {
	if c == nil {
		cl, err = solve()
		return cl, false, err
	}
	key := clearanceKey{route: routeID, host: normHost(host)}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && entry.Cookie != nil && entry.Cookie.Value != "" && entry.ExpiresAt.After(c.now().Add(clearanceExpiryMargin)) {
		copied := *entry.Cookie
		entry.Cookie = &copied
		c.mu.Unlock()
		return entry, true, nil
	}
	if flight, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-flight.done:
			return flight.cl, true, flight.err
		case <-ctx.Done():
			return Clearance{}, true, ctx.Err()
		}
	}
	flight := &clearanceFlight{done: make(chan struct{})}
	c.inflight[key] = flight
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
		close(flight.done)
	}()

	flight.cl, flight.err = solve()
	if flight.err == nil && flight.cl.Cookie != nil && flight.cl.Cookie.Value != "" {
		flight.cl = c.Set(routeID, host, flight.cl.Cookie, flight.cl.UserAgent)
	}
	return flight.cl, false, flight.err
}

// applyClearance 将缓存的 cf_clearance 与匹配 UA 注入会话（保留原有业务 Cookie）。
func applyClearance(session *fetch.Session, cl Clearance) {
	if session == nil || cl.Cookie == nil || cl.Cookie.Value == "" {
		return
	}
	if cl.UserAgent != "" {
		session.SetUserAgent(cl.UserAgent)
	}
	copied := *cl.Cookie
	session.SetCookies([]*http.Cookie{&copied})
}

// extractClearance 从会话中提取当前 cf_clearance Cookie。
func extractClearance(session *fetch.Session) *http.Cookie {
	if session == nil {
		return nil
	}
	for _, cookie := range session.Cookies() {
		if cookie != nil && cookie.Name == cfClearance && cookie.Value != "" {
			copied := *cookie
			return &copied
		}
	}
	return nil
}
