package engine

import (
	"errors"
	"slices"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

// 对齐调度：自动轮询落在以间隔为步长的时间网格上——间隔 3 分钟就是每小时 :00、:03、:06… 的第 0 秒，
// 而不是「上次做完再等 3 分钟」。补货多在整分放出，对齐后每轮都卡在放货时刻。
// 出发时间按实测的「开始轮询 → 请求抵达站点」耗时提前（提前量），让请求本身在网格时刻到达站点。
// 启动后的首轮、手动轮询、访问触发的刷新不在网格上，之后的轮询重新回到网格。

const (
	// defaultLead 还没有测量样本时的提前量。
	defaultLead = 100 * time.Millisecond
	// maxLead 提前量上限：慢站点（过质询、代理很慢）测出的耗时不可信，不为它提前太多。
	maxLead = 3 * time.Second
	// leadSamples 参与估算的最近轮询次数。
	leadSamples = 8
)

// alignUp t 当时或之后的第一个网格时刻。网格每个整点从 :00:00 起按间隔排开（间隔超过 1 小时则从
// UTC 零点起按天排）：整除一小时的间隔（1、2、3、5 分钟……）就是固定的整分第 0 秒。70 秒这类间隔
// 每小时重新起算，并舍掉离下个整点不足一个间隔的末格——整点必定是网格时刻，相邻两格也不会比间隔更密。
// 整点按 UTC 取，结果与 t 所在时区无关。
func alignUp(t time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		return t
	}
	period := time.Hour
	if interval > period {
		period = 24 * time.Hour
	}
	origin := t.Truncate(period)
	offset := (t.Sub(origin) + interval - 1) / interval * interval
	if offset > period-interval {
		offset = period
	}
	return origin.Add(offset)
}

// pacer 单站点的节拍：记最近几轮的抵达耗时，排下一个网格时刻与出发时刻。只在调度协程内使用。
type pacer struct {
	samples []time.Duration
}

// observe 记一轮实测的抵达耗时。
func (p *pacer) observe(arrival time.Duration) {
	p.samples = append(p.samples, arrival)
	if len(p.samples) > leadSamples {
		p.samples = p.samples[1:]
	}
}

// lead 提前量：取最近几轮的最小值。抖动、排队只会把单次耗时拉长，最小值最接近真实网络耗时；
// 剩下的偏差是站点处理时间的一半（单程按首字节往返折半估算），即通常早到几毫秒到几十毫秒。
func (p *pacer) lead() time.Duration {
	if len(p.samples) == 0 {
		return defaultLead
	}
	return min(slices.Min(p.samples), maxLead)
}

// next 不早于 earliest、且现在出发还来得及的第一个网格时刻。
func (p *pacer) next(now, earliest time.Time, interval time.Duration) time.Time {
	return alignUp(later(earliest, now.Add(p.lead())), interval)
}

// departure 为在 slot 抵达站点应出发的时刻。
func (p *pacer) departure(slot time.Time) time.Time {
	return slot.Add(-p.lead())
}

// backoff 失败后最早可再轮询的时刻：从上次抵达起按间隔指数退避（封顶 maxBackoff），
// 限流时至少等到 Retry-After 之后。
func backoff(last, now time.Time, interval time.Duration, failures int, err error) time.Time {
	wait := interval
	for i := 1; i < failures && wait < maxBackoff; i++ {
		wait *= 2
	}
	until := last.Add(min(wait, maxBackoff))
	var rateLimit *fetch.RateLimitError
	if errors.As(err, &rateLimit) {
		until = later(until, now.Add(rateLimit.RetryAfter))
	}
	return until
}

// maxThrottle 限流出口拉长轮询间隔的倍数上限。
const maxThrottle = 8

// throttled 站点有出口被限流时的下次最早抵达时刻：本轮靠回退出口成功了，就放慢节奏
// （每个冷却中的出口翻一倍，至多 maxThrottle 倍），而不是按原速把剩下的出口也打到被封。
func throttled(last time.Time, interval time.Duration, coolingRoutes int) time.Time {
	if coolingRoutes <= 0 {
		return last
	}
	factor := min(1<<min(coolingRoutes, 3), maxThrottle)
	return last.Add(interval * time.Duration(factor))
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
