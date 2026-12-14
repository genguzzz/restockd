package engine

import (
	"context"
	"net/url"
	"path/filepath"
	"slices"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/store"
)

func TestWatchedProducts(t *testing.T) {
	watches := []domain.Watch{
		{ProductID: "46", Enabled: true, Notify: true},
		{ProductID: "46", Enabled: true, AutoOrder: true},
		{ProductID: "108", Enabled: true, AutoOrder: true},
		{ProductID: "7", Enabled: false, Notify: true},
	}
	if got := watchedProducts(watches); !slices.Equal(got, []string{"46", "108"}) {
		t.Fatalf("unexpected watched products %v", got)
	}
}

func TestTransientPollErrorAlertsAfterThreshold(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng, err := New(Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()
	capture := &captureNotifier{}
	eng.Hub().SetNotifiers([]notify.Notifier{capture}, nil)

	fakeState.set(product("1", domain.StockOut, 500))
	defer func() {
		fakeState.mu.Lock()
		fakeState.catalogErr = nil
		fakeState.mu.Unlock()
	}()
	setErr := func(err error) {
		fakeState.mu.Lock()
		fakeState.catalogErr = err
		fakeState.mu.Unlock()
	}
	site, err := eng.SaveSite(ctx, domain.Site{ID: "tr", Kind: "fake", Name: "Transient", BaseURL: "https://tr.test", Enabled: true, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}

	timeoutErr := &url.Error{Op: "Get", URL: "https://tr.test/store", Err: context.DeadlineExceeded}

	// 单次瞬时超时后立刻恢复：记事件但不发「轮询失败 / 轮询恢复」推送告警。
	setErr(timeoutErr)
	if _, err := eng.PollNow(ctx, site.ID); err == nil {
		t.Fatal("expected timeout error")
	}
	setErr(nil)
	if _, err := eng.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	if got := capture.events(); got[string(domain.EventPollError)] != 0 || got[string(domain.EventPollRecovered)] != 0 {
		t.Fatalf("single transient blip must not push notifications: %v", got)
	}

	// 连续两次瞬时超时：第 2 次才发告警，恢复后发 1 次恢复通知。
	setErr(timeoutErr)
	_, _ = eng.PollNow(ctx, site.ID)
	_, _ = eng.PollNow(ctx, site.ID)
	waitFor(t, "poll error pushed on 2nd failure", func() bool {
		return capture.events()[string(domain.EventPollError)] == 1
	})
	setErr(nil)
	if _, err := eng.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "poll recovered pushed after alerted failure", func() bool {
		return capture.events()[string(domain.EventPollRecovered)] == 1
	})
}
