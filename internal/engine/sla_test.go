package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
)

func sample(at time.Time, every time.Duration, state domain.PollState, reason string) domain.PollSample {
	return domain.PollSample{At: at, NextAt: at.Add(every), State: state, Reason: reason, DurationMs: 1000}
}

// 每分钟一轮，4 小时窗口、1 小时一桶：
// 桶 0 全正常；桶 1 有 10 分钟失败（部分不可用）；桶 2 前 40 分钟失败（不可用）；
// 桶 3 前 30 分钟降级，之后服务停止（无数据）。
func TestBuildSiteSLA(t *testing.T) {
	since := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := since.Add(4 * time.Hour)
	var samples []domain.PollSample
	samples = append(samples, sample(since.Add(-time.Minute), time.Minute, domain.PollUp, "")) // 窗口前一条
	for m := 0; m < 210; m++ {
		at := since.Add(time.Duration(m) * time.Minute)
		state, reason := domain.PollUp, ""
		switch {
		case m >= 70 && m < 80, m >= 120 && m < 160:
			state, reason = domain.PollDown, "timeout"
		case m >= 180:
			state, reason = domain.PollDegraded, "出口 dmit 冷却中"
		}
		samples = append(samples, sample(at, time.Minute, state, reason))
	}
	sla := buildSiteSLA(samples, since, now, time.Hour, 4, true)
	wantStates := []string{SLAUp, SLAPartial, SLADown, SLADegraded}
	for i, want := range wantStates {
		if got := sla.Buckets[i].State; got != want {
			t.Errorf("bucket %d state = %s, want %s (%+v)", i, got, want, sla.Buckets[i])
		}
	}
	if b := sla.Buckets[1]; b.DownSec != 600 || b.Failed != 10 || b.Reason != "timeout" {
		t.Errorf("bucket 1 = %+v", b)
	}
	// 最后一条 209 分记录有效到 210 + 4 分钟宽限，之后无数据。
	if b := sla.Buckets[3]; b.DegradedSec != 34*60 || b.NoDataSec != 26*60 {
		t.Errorf("bucket 3 = %+v", b)
	}
	if sla.State != SLANoData {
		t.Errorf("state = %s, want nodata", sla.State)
	}
	if sla.Failed != 50 || sla.Degraded != 30 || sla.Polls != 210 {
		t.Errorf("counts = polls %d failed %d degraded %d", sla.Polls, sla.Failed, sla.Degraded)
	}
	covered := float64(sla.UpSec + sla.DegradedSec + sla.DownSec)
	if want := (covered - 3000) / covered * 100; sla.Uptime == nil || fmt.Sprintf("%.3f", *sla.Uptime) != fmt.Sprintf("%.3f", want) {
		t.Errorf("uptime = %v, want %.3f", sla.Uptime, want)
	}
	if len(sla.Incidents) != 3 || sla.Outages != 2 {
		t.Fatalf("incidents = %+v", sla.Incidents)
	}
	// 新的在前：降级（未持续到现在）→ 40 分钟不可用 → 10 分钟不可用。
	if got := sla.Incidents[0]; got.Kind != SLADegraded || got.Ongoing || got.Polls != 30 || !got.End.Equal(since.Add(214*time.Minute)) {
		t.Errorf("incident 0 = %+v", got)
	}
	if got := sla.Incidents[1]; got.Kind != SLADown || got.Start != since.Add(120*time.Minute) || got.End != since.Add(160*time.Minute) || got.Reason != "timeout" {
		t.Errorf("incident 1 = %+v", got)
	}
	if got := sla.Incidents[2]; got.End.Sub(got.Start) != 10*time.Minute {
		t.Errorf("incident 2 = %+v", got)
	}
	if len(sla.Samples) != 80 {
		t.Errorf("samples = %d, want 80 non-up", len(sla.Samples))
	}
}

// 低频站点：窗口前那条失败记录决定起点状态；持续到现在的失败是进行中的事件。
func TestBuildSiteSLAOngoingDown(t *testing.T) {
	since := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := since.Add(90 * time.Minute)
	samples := []domain.PollSample{
		sample(since.Add(-20*time.Minute), time.Hour, domain.PollUp, ""),
		sample(since.Add(30*time.Minute), time.Hour, domain.PollDown, "rate_limited"),
	}
	sla := buildSiteSLA(samples, since, now, 30*time.Minute, 4, true)
	if sla.State != SLADown || sla.StateSince == nil || !sla.StateSince.Equal(since.Add(30*time.Minute)) || sla.StateReason != "rate_limited" {
		t.Fatalf("state = %s since %v reason %q", sla.State, sla.StateSince, sla.StateReason)
	}
	if sla.Buckets[0].State != SLAUp || sla.Buckets[1].State != SLADown || sla.Buckets[3].State != SLANoData {
		t.Fatalf("buckets = %+v", sla.Buckets)
	}
	if len(sla.Incidents) != 1 || !sla.Incidents[0].Ongoing {
		t.Fatalf("incidents = %+v", sla.Incidents)
	}
	if sla.LastSuccess == nil || !sla.LastSuccess.Equal(since.Add(-20*time.Minute)) {
		t.Fatalf("last success = %v", sla.LastSuccess)
	}
	if list := buildSiteSLA(samples, since, now, 30*time.Minute, 4, false); list.Samples != nil || list.Incidents != nil || list.Outages != 1 {
		t.Fatalf("list view should omit details: %+v", list)
	}
}

// 手动停用：停用标记到重新启用后第一轮之间算停用，不计入可用率，也会结束进行中的事件。
func TestBuildSiteSLAPaused(t *testing.T) {
	since := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := since.Add(4 * time.Hour)
	samples := []domain.PollSample{
		sample(since, time.Hour, domain.PollDown, "timeout"),
		{At: since.Add(30 * time.Minute), NextAt: since.Add(30 * time.Minute), State: domain.PollPaused},
		sample(since.Add(3*time.Hour), time.Hour, domain.PollUp, ""),
	}
	sla := buildSiteSLA(samples, since, now, time.Hour, 4, true)
	want := []string{SLADown, SLAPaused, SLAPaused, SLAUp}
	for i := range want {
		if sla.Buckets[i].State != want[i] {
			t.Errorf("bucket %d = %+v, want %s", i, sla.Buckets[i], want[i])
		}
	}
	if sla.PausedSec != 150*60 || sla.DownSec != 30*60 || sla.NoDataSec != 0 || sla.Polls != 2 {
		t.Errorf("totals = paused %d down %d nodata %d polls %d", sla.PausedSec, sla.DownSec, sla.NoDataSec, sla.Polls)
	}
	if sla.Uptime == nil || *sla.Uptime < 66.6 || *sla.Uptime > 66.7 {
		t.Errorf("uptime = %v, want 60/90 min", sla.Uptime)
	}
	if len(sla.Incidents) != 1 || !sla.Incidents[0].End.Equal(since.Add(30*time.Minute)) || sla.Incidents[0].Ongoing {
		t.Errorf("incidents = %+v", sla.Incidents)
	}
	// 停用至今：当前状态为停用。
	still := buildSiteSLA(samples[:2], since, now, time.Hour, 4, false)
	if still.State != SLAPaused || still.StateSince == nil || !still.StateSince.Equal(since.Add(30*time.Minute)) {
		t.Errorf("state = %s since %v", still.State, still.StateSince)
	}
}

func TestBucketStateBlip(t *testing.T) {
	cases := []struct {
		bucket SLABucket
		want   string
	}{
		{SLABucket{UpSec: 3540, DownSec: 60, Failed: 1, Polls: 60}, SLADegraded},
		{SLABucket{UpSec: 3480, DownSec: 120, Failed: 2, Polls: 60}, SLAPartial},
		{SLABucket{DownSec: 3600, Failed: 1, Polls: 1}, SLADown},
		{SLABucket{UpSec: 3600, Polls: 60}, SLAUp},
		{SLABucket{NoDataSec: 3600}, SLANoData},
	}
	for _, c := range cases {
		if got := bucketState(c.bucket); got != c.want {
			t.Errorf("bucketState(%+v) = %s, want %s", c.bucket, got, c.want)
		}
	}
}

func TestPollSampleStates(t *testing.T) {
	t0 := time.Now()
	ctx, report := fetch.WithReport(context.Background())
	fetch.NoteRoute(ctx, "direct")
	if s := pollSample("s", t0, t0, time.Second, 5, nil, report); s.State != domain.PollUp || s.Route != "direct" {
		t.Fatalf("up = %+v", s)
	}
	fetch.NoteDegraded(ctx, "出口 dmit 冷却中")
	fetch.NoteDegraded(ctx, "出口 dmit 冷却中")
	if s := pollSample("s", t0, t0, time.Second, 5, nil, report); s.State != domain.PollDegraded || s.Reason != "出口 dmit 冷却中" {
		t.Fatalf("degraded = %+v", s)
	}
	if s := pollSample("s", t0, t0, time.Second, 0, nil, nil); s.State != domain.PollDegraded {
		t.Fatalf("empty catalog = %+v", s)
	}
	err := fmt.Errorf("catalog: %w", &fetch.RateLimitError{RetryAfter: time.Minute})
	if s := pollSample("s", t0, t0, time.Second, 0, err, report); s.State != domain.PollDown || s.Reason != "rate_limited" {
		t.Fatalf("down = %+v", s)
	}
	cases := map[string]error{
		"cooling":  fmt.Errorf("all egress routes cooling down: %w", &fetch.RateLimitError{}),
		"timeout":  context.DeadlineExceeded,
		"http_5xx": &fetch.HTTPError{StatusCode: 502},
		"error":    errors.New("parse catalog: no products table"),
	}
	for want, err := range cases {
		if got := classifyPollError(err); got != want {
			t.Errorf("classify(%v) = %s, want %s", err, got, want)
		}
	}
}

func TestSLAStep(t *testing.T) {
	if got := slaStep(72, 72); got != time.Hour {
		t.Fatal(got)
	}
	if got := slaStep(24, 72); got != 20*time.Minute {
		t.Fatal(got)
	}
	if got := slaStep(1, 720); got != time.Minute {
		t.Fatal(got)
	}
}
