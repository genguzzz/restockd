package fetch

import (
	"context"
	"net/http/httptrace"
	"sync"
	"time"
)

// Probe 记录一轮操作里第一个 HTTP 请求的时间线，用来估算「从开始到请求抵达站点」要多久：
// 调度据此提前出发，让请求恰好在计划时刻到达。HTTPClient 与 ChromeClient 发出的请求会被记录（浏览器回落不记录）。
type Probe struct {
	start time.Time

	once             sync.Once
	mu               sync.Mutex
	wrote, firstByte time.Time
}

type probeKey struct{}

// WithProbe 从现在开始计时，返回带探针的 ctx。
func WithProbe(ctx context.Context) (context.Context, *Probe) {
	probe := &Probe{start: time.Now()}
	return context.WithValue(ctx, probeKey{}, probe), probe
}

// Arrival 估算请求抵达站点用时：开始 → 请求写完（本地准备、DNS、建连、TLS）加单程（首字节往返的一半）。
// 往返里含站点处理时间，所以这是偏大的估计；没有记录到完整请求时 ok 为 false。
func (p *Probe) Arrival() (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.wrote.IsZero() || p.firstByte.IsZero() {
		return 0, false
	}
	return p.wrote.Sub(p.start) + p.firstByte.Sub(p.wrote)/2, true
}

// claimFirst 返回 ctx 上尚未记录过请求的探针，并占用它；没有探针或已被占用时返回 nil。
func claimFirst(ctx context.Context) *Probe {
	probe, _ := ctx.Value(probeKey{}).(*Probe)
	if probe == nil {
		return nil
	}
	first := false
	probe.once.Do(func() { first = true })
	if !first {
		return nil
	}
	return probe
}

// markWrote 请求写完（已含 DNS、建连、TLS）；跳转会再次触发回调，只留第一跳。
func (p *Probe) markWrote() { p.mark(&p.wrote) }

// markFirstByte 收到响应首字节；同样只留第一跳。
func (p *Probe) markFirstByte() { p.mark(&p.firstByte) }

func (p *Probe) mark(at *time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at.IsZero() {
		*at = time.Now()
	}
}

// traceFirst 给探针的第一个请求挂上 httptrace；没有探针或已记录过时原样返回。
func traceFirst(ctx context.Context) context.Context {
	probe := claimFirst(ctx)
	if probe == nil {
		return ctx
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest:         func(httptrace.WroteRequestInfo) { probe.markWrote() },
		GotFirstResponseByte: probe.markFirstByte,
	})
}
