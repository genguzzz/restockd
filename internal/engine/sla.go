package engine

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// 站点可用性（SLA）：每次整站轮询记一条 PollSample，查询时按时间加权还原成状态时间线，再切成等宽时间桶。
//
// 时间线：一条记录的状态从它的开始时刻持续到下一条记录；若到「排定的下一轮 + 宽限」仍无新记录
// （服务停了、站点停用、调度卡住），之后算无数据。不可用 = 轮询失败、库存停在上次成功时；
// 降级 = 拿到了数据，但靠备用出口 / 原地重试 / 首选出口冷却中，或适配器只拿到部分数据。
//
// 时间桶状态（与 statuspage 语义一致）：
//   - down（不可用）：不可用时长 ≥ 桶内有数据时长的一半；
//   - partial（部分不可用）：不可用累计 ≥ slaBlip，但不到一半；
//   - degraded（降级）：有降级，或只有短暂失败（不可用累计不到 slaBlip，仍计入不可用时长）；
//   - up（正常）/ nodata（无数据）；
//   - paused（已停用）：站点被手动停用（停用标记之后、重新启用后第一轮之前），不计入可用率，与服务故障造成的无数据区分开。

const (
	// pollSampleRetention 轮询记录保留时长（查询上限 7 天，多留一天给窗口起点前的那条）。
	pollSampleRetention = 8 * 24 * time.Hour
	// slaMaxHours 查询窗口上限。
	slaMaxHours = 7 * 24
	// slaLookback 窗口起点前回看多久找上一条记录（无关注站点 1 小时一轮，限流时最多再放慢 8 倍）。
	slaLookback = 12 * time.Hour
	// slaMinGrace 排定的下一轮之后至少再等多久才算无数据（一次轮询最长 pollTimeout）。
	slaMinGrace = 4 * time.Minute
	// slaMaxIncidents 每站点最多返回的事件条数。
	slaMaxIncidents = 100
	// slaBlip 时间桶内不可用累计短于此只算降级（一两轮抖动，下一轮就恢复），不标成部分不可用。
	slaBlip = 2 * time.Minute
	// slaMaxSamples 单站点详情最多返回的异常轮询条数。
	slaMaxSamples = 300
)

// SLA 状态（时间桶多一个 partial）。
const (
	SLAUp       = "up"
	SLADegraded = "degraded"
	SLAPartial  = "partial"
	SLADown     = "down"
	SLANoData   = "nodata"
	SLAPaused   = "paused"
)

// SLAReport 可用性报表。
type SLAReport struct {
	Since       time.Time `json:"since"`
	Until       time.Time `json:"until"`
	StepSec     int64     `json:"step_sec"`
	GeneratedAt time.Time `json:"generated_at"`
	Sites       []SiteSLA `json:"sites"`
}

// SiteSLA 单站点可用性。时长单位秒；百分比为 0–100，分母是有数据时长（无数据不计入）。
type SiteSLA struct {
	SiteID      string `json:"site_id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Enabled     bool   `json:"enabled"`
	IntervalSec int    `json:"interval_sec"`
	// State 当前状态：up / degraded / down / nodata。
	State      string     `json:"state"`
	StateSince *time.Time `json:"state_since,omitempty"`
	// StateReason 当前异常状态的原因。
	StateReason string     `json:"state_reason,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	LastPoll    *time.Time `json:"last_poll,omitempty"`
	// Uptime 可用率 =（正常 + 降级）/ 有数据时长；没有任何数据时为 nil。
	Uptime *float64 `json:"uptime,omitempty"`
	// Healthy 完全正常率 = 正常 / 有数据时长。
	Healthy     *float64 `json:"healthy,omitempty"`
	Coverage    float64  `json:"coverage"`
	UpSec       int64    `json:"up_sec"`
	DegradedSec int64    `json:"degraded_sec"`
	DownSec     int64    `json:"down_sec"`
	NoDataSec   int64    `json:"nodata_sec"`
	PausedSec   int64    `json:"paused_sec"`
	Polls       int      `json:"polls"`
	Failed      int      `json:"failed"`
	Degraded    int      `json:"degraded"`
	Challenges  int      `json:"challenges"`
	// LatencyP50 / P95 成功轮询耗时（毫秒）。
	LatencyP50 int64       `json:"latency_p50_ms"`
	LatencyP95 int64       `json:"latency_p95_ms"`
	Buckets    []SLABucket `json:"buckets"`
	// Outages 窗口内不可用事件数。
	Outages int `json:"outages"`
	// Incidents 事件（新的在前），只在查询单个站点时返回。
	Incidents []SLAIncident `json:"incidents,omitempty"`
	Reasons   []SLAReason   `json:"reasons"`
	Routes    []SLAReason   `json:"routes"`
	// Samples 窗口内的异常轮询（新的在前），只在查询单个站点时返回。
	Samples []domain.PollSample `json:"samples,omitempty"`
}

// SLABucket 一个时间桶。
type SLABucket struct {
	Start       time.Time `json:"start"`
	State       string    `json:"state"`
	UpSec       int64     `json:"up_sec"`
	DegradedSec int64     `json:"degraded_sec"`
	DownSec     int64     `json:"down_sec"`
	NoDataSec   int64     `json:"nodata_sec"`
	PausedSec   int64     `json:"paused_sec"`
	Polls       int       `json:"polls"`
	Failed      int       `json:"failed"`
	Degraded    int       `json:"degraded"`
	// Reason 桶内最常见的失败 / 降级原因。
	Reason string `json:"reason,omitempty"`
}

// SLAIncident 一段连续的不可用或降级（连续同类轮询合并）。
type SLAIncident struct {
	Kind    string    `json:"kind"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Ongoing bool      `json:"ongoing"`
	Polls   int       `json:"polls"`
	Reason  string    `json:"reason"`
	Detail  string    `json:"detail,omitempty"`
}

// SLAReason 原因（或出口）计数。
type SLAReason struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// markPaused 站点停用时记一条停用标记（最近一条已是停用标记则不重复记，启动时对停用站点也调用）。
func (e *Engine) markPaused(siteID string) {
	ctx, cancel := context.WithTimeout(e.rootCtx, 5*time.Second)
	defer cancel()
	last, err := e.store.LastPollState(ctx, siteID)
	if err != nil || last == "" || last == domain.PollPaused {
		return // 从没轮询过的站点不用标记：没有记录本来就不显示
	}
	now := time.Now().UTC()
	if err := e.store.AddPollSample(ctx, domain.PollSample{SiteID: siteID, At: now, NextAt: now, State: domain.PollPaused}); err != nil {
		e.log.Warn("record site paused", "site", siteID, "err", err)
	}
}

// recordPoll 记一次整站轮询（关停时不记）。
func (e *Engine) recordPoll(siteID string, started, next time.Time, products int, err error, report *fetch.Report) {
	if e.rootCtx.Err() != nil {
		return
	}
	sample := pollSample(siteID, started, next, time.Since(started), products, err, report)
	ctx, cancel := context.WithTimeout(e.rootCtx, 5*time.Second)
	defer cancel()
	if err := e.store.AddPollSample(ctx, sample); err != nil {
		e.log.Warn("record poll sample", "site", siteID, "err", err)
	}
}

func pollSample(siteID string, started, next time.Time, took time.Duration, products int, err error, report *fetch.Report) domain.PollSample {
	sample := domain.PollSample{SiteID: siteID, At: started, NextAt: next, State: domain.PollUp, DurationMs: took.Milliseconds(), Products: products}
	if report != nil {
		sample.Route, sample.Challenges = report.Route(), report.Challenges()
	}
	if err != nil {
		sample.State, sample.Reason, sample.Detail = domain.PollDown, classifyPollError(err), truncateText(err.Error(), 500)
		return sample
	}
	var notes []string
	if report != nil {
		notes = report.Notes()
	}
	if products == 0 {
		notes = append(notes, "未解析到商品")
	}
	if len(notes) > 0 {
		sample.State, sample.Reason = domain.PollDegraded, strings.Join(notes, "；")
	}
	return sample
}

// classifyPollError 轮询失败分类（前端按键名显示中文）。
func classifyPollError(err error) string {
	var rateLimit *fetch.RateLimitError
	var blocked *fetch.BlockedError
	var httpErr *fetch.HTTPError
	switch {
	case strings.Contains(err.Error(), "all egress routes cooling down"):
		return "cooling"
	case errors.As(err, &rateLimit):
		return "rate_limited"
	case errors.As(err, &blocked):
		return "blocked"
	case fetch.IsChallenge(err):
		return "challenge"
	case errors.Is(err, provider.ErrSessionExpired):
		return "session"
	case errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err):
		return "timeout"
	case errors.As(err, &httpErr):
		if httpErr.StatusCode >= 500 {
			return "http_5xx"
		}
		return "http_4xx"
	case isTransientPollError(err):
		return "network"
	}
	return "error"
}

func isTimeoutError(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

func truncateText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

// slaStep 时间桶宽度：窗口 / 桶数，取整到整分钟（至少 1 分钟）。
func slaStep(hours, buckets int) time.Duration {
	step := time.Duration(hours) * time.Hour / time.Duration(buckets)
	return max(time.Minute, step.Truncate(time.Minute))
}

// SLA 生成可用性报表：hours 小时窗口（1–168）、buckets 个时间桶（12–720）；siteID 非空时只看该站点并附异常轮询明细。
func (e *Engine) SLA(ctx context.Context, hours, buckets int, siteID string) (SLAReport, error) {
	hours = min(max(hours, 1), slaMaxHours)
	buckets = min(max(buckets, 12), 720)
	step := slaStep(hours, buckets)
	now := time.Now().UTC()
	// 桶边界对齐到 step 的整数倍（整点 / 整 20 分钟……），最后一个桶包含「现在」。
	until := now.Truncate(step).Add(step)
	since := until.Add(-time.Duration(buckets) * step)
	sites, err := e.store.ListSites(ctx)
	if err != nil {
		return SLAReport{}, err
	}
	samples, err := e.store.PollSamples(ctx, siteID, since, now.Add(time.Second), slaLookback)
	if err != nil {
		return SLAReport{}, err
	}
	report := SLAReport{Since: since, Until: until, StepSec: int64(step / time.Second), GeneratedAt: now, Sites: []SiteSLA{}}
	for _, site := range sites {
		if siteID != "" && site.ID != siteID {
			continue
		}
		if !site.Enabled && len(samples[site.ID]) == 0 {
			continue // 停用且窗口内没有记录：不占一行
		}
		sla := buildSiteSLA(samples[site.ID], since, now, step, buckets, siteID != "")
		sla.SiteID, sla.Name, sla.Kind, sla.Enabled = site.ID, cmp.Or(site.Name, site.ID), site.Kind, site.Enabled
		sla.IntervalSec = e.siteIntervalSec(ctx, site)
		report.Sites = append(report.Sites, sla)
	}
	if siteID != "" && len(report.Sites) == 0 {
		return SLAReport{}, invalidf("site %s not found", siteID)
	}
	return report, nil
}

// siteIntervalSec 站点当前轮询间隔（运行中取调度用的实际间隔，否则取配置值）。
func (e *Engine) siteIntervalSec(ctx context.Context, site domain.Site) int {
	e.mu.RLock()
	runner, ok := e.sites[site.ID]
	e.mu.RUnlock()
	if ok {
		interval, _ := e.siteInterval(ctx, runner)
		return int(interval / time.Second)
	}
	return site.IntervalSec
}

// slaSegment 时间线上的一段：state 为 up / degraded / down / nodata，sample 为对应记录（无数据段为 -1）。
type slaSegment struct {
	start, end time.Time
	state      string
	sample     int
}

// timeline 把记录还原成 [since, now) 内的状态时间线。
func timeline(samples []domain.PollSample, since, now time.Time) []slaSegment {
	var segments []slaSegment
	add := func(start, end time.Time, state string, sample int) {
		start, end = later(start, since), earlier(end, now)
		if !end.After(start) {
			return
		}
		if n := len(segments); n > 0 && segments[n-1].state == SLANoData && state == SLANoData {
			segments[n-1].end = end
			return
		}
		segments = append(segments, slaSegment{start: start, end: end, state: state, sample: sample})
	}
	cursor := since
	for i, sample := range samples {
		if sample.At.After(cursor) {
			add(cursor, sample.At, SLANoData, -1)
		}
		covered := sampleCoverEnd(sample)
		end := covered
		if i+1 < len(samples) {
			end = earlier(covered, samples[i+1].At)
		}
		add(sample.At, end, string(sample.State), i)
		cursor = later(cursor, end)
	}
	if now.After(cursor) {
		add(cursor, now, SLANoData, -1)
	}
	return segments
}

// sampleCoverEnd 一条记录最晚有效到何时：排定的下一轮 + 宽限（间隔的一半，至少 slaMinGrace）。
func sampleCoverEnd(sample domain.PollSample) time.Time {
	if sample.State == domain.PollPaused {
		return sample.At.Add(100 * 365 * 24 * time.Hour) // 停用一直持续到下一条记录（重新启用后的第一轮）
	}
	next := sample.NextAt
	if !next.After(sample.At) {
		next = sample.At.Add(time.Minute)
	}
	return next.Add(max(slaMinGrace, next.Sub(sample.At)/2))
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// buildSiteSLA 由一个站点的记录（含窗口前最近一条）算出各项指标。
func buildSiteSLA(samples []domain.PollSample, since, now time.Time, step time.Duration, buckets int, withSamples bool) SiteSLA {
	sla := SiteSLA{State: SLANoData, Buckets: make([]SLABucket, buckets), Reasons: []SLAReason{}, Routes: []SLAReason{}}
	for i := range sla.Buckets {
		sla.Buckets[i] = SLABucket{Start: since.Add(time.Duration(i) * step)}
	}
	segments := timeline(samples, since, now)
	bucketReasons := make([]map[string]int, buckets)
	bucketOf := func(t time.Time) int {
		return min(buckets-1, max(0, int(t.Sub(since)/step)))
	}
	// 时长：把每段切到所覆盖的桶里。
	for _, seg := range segments {
		for start := seg.start; start.Before(seg.end); {
			index := bucketOf(start)
			end := earlier(seg.end, since.Add(time.Duration(index+1)*step))
			if index == buckets-1 {
				end = seg.end
			}
			secs := int64(end.Sub(start) / time.Second)
			bucket := &sla.Buckets[index]
			switch seg.state {
			case SLAUp:
				bucket.UpSec += secs
			case SLADegraded:
				bucket.DegradedSec += secs
			case SLADown:
				bucket.DownSec += secs
			case SLAPaused:
				bucket.PausedSec += secs
			default:
				bucket.NoDataSec += secs
			}
			start = end
		}
	}
	// 次数与原因：只数窗口内开始的轮询。
	var latencies []int64
	reasons, routes := map[string]int{}, map[string]int{}
	for _, sample := range samples {
		if sample.At.Before(since) {
			continue
		}
		if sample.State == domain.PollPaused {
			continue // 停用标记不是一次轮询
		}
		index := bucketOf(sample.At)
		bucket := &sla.Buckets[index]
		bucket.Polls++
		sla.Polls++
		sla.Challenges += sample.Challenges
		if sample.Route != "" {
			routes[sample.Route]++
		}
		switch sample.State {
		case domain.PollDown:
			bucket.Failed++
			sla.Failed++
		case domain.PollDegraded:
			bucket.Degraded++
			sla.Degraded++
		}
		if sample.State != domain.PollDown {
			latencies = append(latencies, sample.DurationMs)
		}
		if sample.State != domain.PollUp {
			for _, reason := range sampleReasons(sample) {
				reasons[reason]++
				if bucketReasons[index] == nil {
					bucketReasons[index] = map[string]int{}
				}
				bucketReasons[index][reason]++
			}
		}
	}
	for i := range sla.Buckets {
		bucket := &sla.Buckets[i]
		bucket.State = bucketState(*bucket)
		if top := topReasons(bucketReasons[i], 1); len(top) > 0 {
			bucket.Reason = top[0].Key
		}
		sla.UpSec += bucket.UpSec
		sla.DegradedSec += bucket.DegradedSec
		sla.DownSec += bucket.DownSec
		sla.NoDataSec += bucket.NoDataSec
		sla.PausedSec += bucket.PausedSec
	}
	// 「现在」之后的部分不算无数据。
	window := now.Sub(since).Seconds()
	covered := sla.UpSec + sla.DegradedSec + sla.DownSec
	if covered > 0 {
		uptime := float64(sla.UpSec+sla.DegradedSec) / float64(covered) * 100
		healthy := float64(sla.UpSec) / float64(covered) * 100
		sla.Uptime, sla.Healthy = &uptime, &healthy
	}
	if window > 0 {
		sla.Coverage = min(100, float64(covered)/window*100)
	}
	sla.LatencyP50, sla.LatencyP95 = percentile(latencies, 50), percentile(latencies, 95)
	sla.Reasons, sla.Routes = topReasons(reasons, 10), topReasons(routes, 10)
	all := incidents(samples, segments, now)
	for _, incident := range all {
		if incident.Kind == SLADown {
			sla.Outages++
		}
	}
	if withSamples {
		sla.Incidents = all
		if len(sla.Incidents) > slaMaxIncidents {
			sla.Incidents = sla.Incidents[:slaMaxIncidents]
		}
	}
	// 当前状态：时间线最后一段（截止到现在）。
	if n := len(segments); n > 0 {
		last := segments[n-1]
		sla.State = last.state
		if last.state != SLANoData {
			sample := samples[last.sample]
			if last.state != SLAUp {
				sla.StateReason = sample.Reason
			}
			// 同状态连续段的起点。
			start := last.start
			for i := n - 2; i >= 0 && segments[i].state == last.state && segments[i].end.Equal(start); i-- {
				start = segments[i].start
			}
			sla.StateSince = &start
		} else {
			start := last.start
			sla.StateSince = &start
		}
	}
	for i := len(samples) - 1; i >= 0; i-- {
		if samples[i].State == domain.PollPaused {
			continue
		}
		if sla.LastPoll == nil {
			at := samples[i].At
			sla.LastPoll = &at
		}
		if samples[i].State != domain.PollDown {
			at := samples[i].At
			sla.LastSuccess = &at
			break
		}
	}
	if withSamples {
		for i := len(samples) - 1; i >= 0 && len(sla.Samples) < slaMaxSamples; i-- {
			if samples[i].State != domain.PollUp && !samples[i].At.Before(since) {
				sla.Samples = append(sla.Samples, samples[i])
			}
		}
	}
	return sla
}

// bucketState 时间桶状态，见文件头注释。
func bucketState(b SLABucket) string {
	covered := b.UpSec + b.DegradedSec + b.DownSec
	switch {
	case covered == 0 && b.Polls == 0:
		if b.PausedSec > 0 && b.PausedSec >= b.NoDataSec {
			return SLAPaused
		}
		return SLANoData
	case b.DownSec > 0 && b.DownSec*2 >= covered:
		return SLADown
	case b.DownSec >= int64(slaBlip/time.Second):
		return SLAPartial
	case b.DownSec > 0 || b.Failed > 0 || b.DegradedSec > 0 || b.Degraded > 0:
		return SLADegraded
	}
	return SLAUp
}

// sampleReasons 失败为分类键，降级为各条原因。
func sampleReasons(sample domain.PollSample) []string {
	if sample.State == domain.PollDown {
		return []string{cmp.Or(sample.Reason, "error")}
	}
	var out []string
	for _, part := range strings.Split(sample.Reason, "；") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// incidents 连续同类异常轮询合并为一段事件（新的在前）。事件止于下一条不同状态的记录，或记录失效（无数据）。
func incidents(samples []domain.PollSample, segments []slaSegment, now time.Time) []SLAIncident {
	coverEnd := map[int]time.Time{}
	for _, seg := range segments {
		if seg.sample >= 0 {
			coverEnd[seg.sample] = seg.end
		}
	}
	var out []SLAIncident
	var current *SLAIncident
	reasons := map[string]int{}
	flush := func() {
		if current != nil {
			if top := topReasons(reasons, 1); len(top) > 0 {
				current.Reason = top[0].Key
			}
			out = append(out, *current)
			current, reasons = nil, map[string]int{}
		}
	}
	for i, sample := range samples {
		end, inWindow := coverEnd[i]
		if !inWindow {
			continue // 窗口外（只用来定起点状态）
		}
		kind := string(sample.State)
		if sample.State == domain.PollUp || sample.State == domain.PollPaused {
			if current != nil {
				current.End = later(current.End, sample.At)
			}
			flush()
			continue
		}
		if current != nil && (current.Kind != kind || current.End.Before(sample.At)) {
			if current.Kind != kind {
				current.End = later(current.End, sample.At)
			}
			flush()
		}
		if current == nil {
			start := later(sample.At, segments[0].start)
			current = &SLAIncident{Kind: kind, Start: start}
		}
		current.Polls++
		current.End = end
		current.Detail = sample.Detail
		for _, reason := range sampleReasons(sample) {
			reasons[reason]++
		}
	}
	if current != nil {
		current.Ongoing = !current.End.Before(now.Add(-time.Second))
	}
	flush()
	slices.Reverse(out)
	return out
}

func topReasons(counts map[string]int, limit int) []SLAReason {
	out := make([]SLAReason, 0, len(counts))
	for key, count := range counts {
		out = append(out, SLAReason{Key: key, Count: count})
	}
	slices.SortFunc(out, func(a, b SLAReason) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Key, b.Key))
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func percentile(values []int64, p int) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	index := (len(sorted)*p + 99) / 100
	return sorted[min(len(sorted)-1, max(0, index-1))]
}
