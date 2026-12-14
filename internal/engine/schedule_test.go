package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

func at(clock string) time.Time {
	t, err := time.Parse(time.DateTime+".000", "2026-12-06 "+clock)
	if err != nil {
		panic(err)
	}
	return t
}

func TestAlignUp(t *testing.T) {
	cases := []struct {
		t        string
		interval time.Duration
		want     string
	}{
		{"12:01:17.000", 3 * time.Minute, "12:03:00.000"},
		{"12:03:00.000", 3 * time.Minute, "12:03:00.000"}, // 正好在网格上
		{"12:03:00.001", 3 * time.Minute, "12:06:00.000"},
		{"12:59:30.000", 5 * time.Minute, "13:00:00.000"},
		{"12:00:00.500", time.Minute, "12:01:00.000"},
		{"12:58:00.000", time.Hour, "13:00:00.000"},
		{"12:00:05.000", 70 * time.Second, "12:01:10.000"}, // 不整除一小时的间隔：每个整点重新起算
		{"12:58:30.000", 70 * time.Second, "13:00:00.000"}, // 12:59:30 离整点只剩 30s，舍掉
		{"13:30:00.000", 2 * time.Hour, "14:00:00.000"},    // 超过 1 小时：从 UTC 零点起算
	}
	for _, c := range cases {
		if got := alignUp(at(c.t), c.interval); !got.Equal(at(c.want)) {
			t.Errorf("alignUp(%s, %s) = %s, want %s", c.t, c.interval, got.Format(time.TimeOnly), c.want)
		}
	}
	// 不同时区的同一时刻对齐结果一样：网格以 UTC 为原点。
	shanghai := time.FixedZone("CST", 8*3600)
	if got := alignUp(at("12:01:17.000").In(shanghai), 3*time.Minute); !got.Equal(at("12:03:00.000")) {
		t.Fatalf("grid must not depend on the time zone: %s", got)
	}
}

func TestPacerLead(t *testing.T) {
	var p pacer
	if p.lead() != defaultLead {
		t.Fatalf("no samples: %s", p.lead())
	}
	for _, ms := range []int{180, 95, 240, 130} {
		p.observe(time.Duration(ms) * time.Millisecond)
	}
	if p.lead() != 95*time.Millisecond {
		t.Fatalf("lead should be the fastest recent arrival, got %s", p.lead())
	}
	// 旧样本滑出窗口。
	for range leadSamples {
		p.observe(150 * time.Millisecond)
	}
	if p.lead() != 150*time.Millisecond {
		t.Fatalf("stale samples must expire, got %s", p.lead())
	}
	p.samples = []time.Duration{time.Minute}
	if p.lead() != maxLead {
		t.Fatalf("lead must be capped, got %s", p.lead())
	}
}

func TestPacerNext(t *testing.T) {
	p := pacer{samples: []time.Duration{120 * time.Millisecond}}
	interval := 3 * time.Minute
	// 上次在网格上：下一格正好隔一个间隔，出发时刻提前 120ms。
	slot := p.next(at("12:00:00.400"), at("12:00:00.000").Add(70*time.Second), interval)
	if !slot.Equal(at("12:03:00.000")) || !p.departure(slot).Equal(at("12:02:59.880")) {
		t.Fatalf("slot %s departure %s", slot.Format(time.TimeOnly), p.departure(slot).Format("15:04:05.000"))
	}
	// 来不及按提前量出发：顺延一格，不迟到。
	if slot := p.next(at("12:02:59.950"), at("12:01:10.000"), interval); !slot.Equal(at("12:06:00.000")) {
		t.Fatalf("too late for 12:03, got %s", slot.Format(time.TimeOnly))
	}
	// 启动 / 手动轮询不在网格上：至少隔安全下限，然后回到最近的网格。
	if slot := p.next(at("12:01:17.000"), at("12:01:17.000").Add(70*time.Second), interval); !slot.Equal(at("12:03:00.000")) {
		t.Fatalf("off-grid poll should rejoin the grid at 12:03, got %s", slot.Format(time.TimeOnly))
	}
}

func TestBackoff(t *testing.T) {
	last, now := at("12:00:00.000"), at("12:00:00.800")
	interval := 10 * time.Second
	if got := backoff(last, now, interval, 1, errors.New("x")); !got.Equal(last.Add(interval)) {
		t.Fatalf("first failure retries on the next slot, got %s", got)
	}
	if got := backoff(last, now, interval, 3, errors.New("x")); !got.Equal(last.Add(40 * time.Second)) {
		t.Fatalf("third failure %s", got)
	}
	if got := backoff(last, now, interval, 30, errors.New("x")); !got.Equal(last.Add(maxBackoff)) {
		t.Fatalf("cap %s", got)
	}
	if got := backoff(last, now, time.Hour, 1, errors.New("x")); !got.Equal(last.Add(maxBackoff)) {
		t.Fatalf("long intervals retry within maxBackoff, got %s", got)
	}
	// Retry-After 从收到响应时算起。
	if got := backoff(last, now, interval, 1, &fetch.RateLimitError{RetryAfter: 2 * time.Minute}); !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("retry-after %s", got)
	}
}

func TestThrottled(t *testing.T) {
	last := time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)
	cases := []struct {
		cooling int
		want    time.Duration
	}{{0, 0}, {1, 2 * time.Minute}, {2, 4 * time.Minute}, {3, 8 * time.Minute}, {9, 8 * time.Minute}}
	for _, c := range cases {
		if got := throttled(last, time.Minute, c.cooling).Sub(last); got != c.want {
			t.Errorf("cooling=%d: got %v, want %v", c.cooling, got, c.want)
		}
	}
}
