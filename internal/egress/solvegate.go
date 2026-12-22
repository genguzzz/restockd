package egress

import (
	"fmt"
	"sync"
	"time"
)

const (
	// challengedTTL 出口在某域名上被质询后，多久之内排在没被质询的出口后面；到期再试一次原顺序。
	challengedTTL = 30 * time.Minute
	// solveBackoffBase / solveBackoffMax 同一出口 + 域名过质询失败后的退避：按 2^(次数-1) 翻倍。
	solveBackoffBase = 2 * time.Minute
	solveBackoffMax  = time.Hour
	// solveOutageAfter 所有站点合计连续失败这么多次，视为浏览器整体过不了盾（Cloudflare 改了检测、容器出问题）：
	// 此后每 solveProbeInterval 只放行一次试探，任意一次成功即全部恢复。
	solveOutageAfter   = 6
	solveProbeInterval = 5 * time.Minute
)

// SolvePausedError 该出口最近过质询失败，浏览器暂不再试。Err 为站点给出的质询错误。
type SolvePausedError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *SolvePausedError) Error() string {
	return fmt.Sprintf("%v (browser solving paused for %s after repeated failures)", e.Err, e.RetryAfter.Round(time.Second))
}

func (e *SolvePausedError) Unwrap() error { return e.Err }

type solveFailure struct {
	streak int
	until  time.Time
}

// solveGate 过质询的节流：每次失败要占一个浏览器约两分钟，连续失败还照常重试会把共享的 FlareSolverr 拖垮。
type solveGate struct {
	mu         sync.Mutex
	failures   map[clearanceKey]solveFailure
	challenged map[clearanceKey]time.Time
	streak     int
	probeAt    time.Time
}

func newSolveGate() solveGate {
	return solveGate{failures: map[clearanceKey]solveFailure{}, challenged: map[clearanceKey]time.Time{}}
}

func (g *solveGate) wait(key clearanceKey, now time.Time) time.Duration {
	until := g.failures[key].until
	if g.streak >= solveOutageAfter && g.probeAt.After(until) {
		until = g.probeAt
	}
	return max(0, until.Sub(now))
}

// solveWait 距离可以再次在该出口过质询的时间，0 为现在就可以。
func (c *ClearanceCache) solveWait(routeID, host string) time.Duration {
	if c == nil {
		return 0
	}
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	return c.gate.wait(clearanceKey{route: routeID, host: normHost(host)}, c.now())
}

// beginSolve 申请一次过质询；返回非 0 表示还要等这么久。整体失效期间放行即占用本轮试探名额。
func (c *ClearanceCache) beginSolve(routeID, host string) time.Duration {
	if c == nil {
		return 0
	}
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	now := c.now()
	if wait := c.gate.wait(clearanceKey{route: routeID, host: normHost(host)}, now); wait > 0 {
		return wait
	}
	if c.gate.streak >= solveOutageAfter {
		c.gate.probeAt = now.Add(solveProbeInterval)
	}
	return 0
}

// endSolve 记录过质询结果；成功说明浏览器可用，清掉所有出口的退避。
func (c *ClearanceCache) endSolve(routeID, host string, ok bool) {
	if c == nil {
		return
	}
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	if ok {
		c.gate.streak = 0
		c.gate.probeAt = time.Time{}
		clear(c.gate.failures)
		return
	}
	now := c.now()
	key := clearanceKey{route: routeID, host: normHost(host)}
	failure := c.gate.failures[key]
	failure.streak++
	wait := solveBackoffBase
	for i := 1; i < failure.streak && wait < solveBackoffMax; i++ {
		wait *= 2
	}
	failure.until = now.Add(min(wait, solveBackoffMax))
	c.gate.failures[key] = failure
	c.gate.streak++
	if c.gate.streak == solveOutageAfter {
		c.gate.probeAt = now.Add(solveProbeInterval)
	}
}

// markChallenged 记下该出口访问该域名会被质询。
func (c *ClearanceCache) markChallenged(routeID, host string) {
	if c == nil {
		return
	}
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	c.gate.challenged[clearanceKey{route: routeID, host: normHost(host)}] = c.now().Add(challengedTTL)
}

// needsSolve 该出口最近在该域名上被质询过，且手上没有可用的放行凭证。
func (c *ClearanceCache) needsSolve(routeID, host string) bool {
	if c == nil {
		return false
	}
	key := clearanceKey{route: routeID, host: normHost(host)}
	c.gate.mu.Lock()
	until, ok := c.gate.challenged[key]
	if ok && !until.After(c.now()) {
		delete(c.gate.challenged, key)
		ok = false
	}
	c.gate.mu.Unlock()
	if !ok {
		return false
	}
	_, cleared := c.Get(routeID, host)
	return !cleared
}
