package store

import (
	"context"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestPollSamples(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	add := func(site string, at time.Time, state domain.PollState) {
		t.Helper()
		if err := st.AddPollSample(ctx, domain.PollSample{SiteID: site, At: at, NextAt: at.Add(time.Minute), State: state, Reason: "r"}); err != nil {
			t.Fatal(err)
		}
	}
	add("a", t0.Add(-3*time.Hour), domain.PollUp)      // 回看范围外
	add("a", t0.Add(-30*time.Minute), domain.PollDown) // 窗口前最近一条
	add("a", t0.Add(-40*time.Minute), domain.PollUp)
	add("a", t0.Add(time.Minute), domain.PollUp)
	add("a", t0.Add(2*time.Minute), domain.PollDegraded)
	add("b", t0.Add(5*time.Minute), domain.PollUp)
	add("b", t0.Add(2*time.Hour), domain.PollUp) // 窗口外

	got, err := st.PollSamples(ctx, "", t0, t0.Add(time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got["a"]); n != 3 {
		t.Fatalf("a samples = %d, want 3: %+v", n, got["a"])
	}
	if first := got["a"][0]; !first.At.Equal(t0.Add(-30*time.Minute)) || first.State != domain.PollDown {
		t.Fatalf("a first = %+v, want the down sample before the window", first)
	}
	if got["a"][2].State != domain.PollDegraded || got["a"][2].Reason != "r" {
		t.Fatalf("a last = %+v", got["a"][2])
	}
	if n := len(got["b"]); n != 1 {
		t.Fatalf("b samples = %d, want 1", n)
	}
	only, err := st.PollSamples(ctx, "b", t0, t0.Add(3*time.Hour), time.Hour)
	if err != nil || len(only) != 1 || len(only["b"]) != 2 {
		t.Fatalf("site filter = %+v, %v", only, err)
	}
	if state, err := st.LastPollState(ctx, "a"); err != nil || state != domain.PollDegraded {
		t.Fatalf("last state = %q, %v", state, err)
	}
	if state, err := st.LastPollState(ctx, "none"); err != nil || state != "" {
		t.Fatalf("missing site = %q, %v", state, err)
	}
	if err := st.PrunePollSamples(ctx, t0); err != nil {
		t.Fatal(err)
	}
	got, _ = st.PollSamples(ctx, "", t0.Add(-5*time.Hour), t0.Add(5*time.Hour), time.Hour)
	if len(got["a"]) != 2 || len(got["b"]) != 2 {
		t.Fatalf("after prune = %+v", got)
	}
}
