package fetch

import (
	"context"
	"net/http/httptrace"
	"sync"
	"time"
)

// Probe 记录一轮操作里第一个 HTTP 请求的时间线，用来估算「从开始到请求抵达站点」要多久：
// 调度据此提前出发，让请求恰好在计划时刻到达。只有 HTTPClient 发出的请求会被记录。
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

// traceFirst 给探针的第一个请求挂上 httptrace；没有探针或已记录过时原样返回。
func traceFirst(ctx context.Context) context.Context {
	probe, _ := ctx.Value(probeKey{}).(*Probe)
	if probe == nil {
		return ctx
	}
	first := false
	probe.once.Do(func() { first = true })
	if !first {
		return ctx
	}
	// 跳转会再次触发回调，只留第一跳。
	mark := func(at *time.Time) {
		probe.mu.Lock()
		defer probe.mu.Unlock()
		if at.IsZero() {
			*at = time.Now()
		}
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest:         func(httptrace.WroteRequestInfo) { mark(&probe.wrote) },
		GotFirstResponseByte: func() { mark(&probe.firstByte) },
	})
}
