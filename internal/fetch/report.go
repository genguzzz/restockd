package fetch

import (
	"context"
	"sync"
)

// Report 收集一轮轮询中「成功但打了折扣」的迹象，供可用性（SLA）统计区分正常与降级：
// 首选出口冷却被跳过、换出口回退、原地重试、过 Cloudflare 质询、适配器只拿到部分数据。
// 由出口层与适配器经 ctx 写入；ctx 上没有 Report 时所有 Note* 都是空操作。
type Report struct {
	mu sync.Mutex
	// Notes 降级原因（去重、按出现顺序），如 "fallback dmit→direct: rate limited"。
	notes []string
	// Challenges 本轮实际过 Cloudflare 质询的次数（复用放行凭证不算）；只作参考，不算降级。
	challenges int
	// Route 最后一次成功响应所用出口。
	route string
}

type reportKey struct{}

// WithReport 返回挂了新 Report 的 ctx。
func WithReport(ctx context.Context) (context.Context, *Report) {
	report := &Report{}
	return context.WithValue(ctx, reportKey{}, report), report
}

func reportFrom(ctx context.Context) *Report {
	report, _ := ctx.Value(reportKey{}).(*Report)
	return report
}

// NoteDegraded 记一条降级原因（同一文本只记一次）。
func NoteDegraded(ctx context.Context, note string) {
	report := reportFrom(ctx)
	if report == nil || note == "" {
		return
	}
	report.mu.Lock()
	defer report.mu.Unlock()
	for _, existing := range report.notes {
		if existing == note {
			return
		}
	}
	if len(report.notes) < 8 {
		report.notes = append(report.notes, note)
	}
}

// NoteChallenge 记一次过质询。
func NoteChallenge(ctx context.Context) {
	if report := reportFrom(ctx); report != nil {
		report.mu.Lock()
		report.challenges++
		report.mu.Unlock()
	}
}

// NoteRoute 记成功响应所用的出口。
func NoteRoute(ctx context.Context, route string) {
	if report := reportFrom(ctx); report != nil {
		report.mu.Lock()
		report.route = route
		report.mu.Unlock()
	}
}

// Notes 降级原因副本。
func (r *Report) Notes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.notes...)
}

// Challenges 过质询次数。
func (r *Report) Challenges() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.challenges
}

// Route 最后成功所用出口。
func (r *Report) Route() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.route
}
