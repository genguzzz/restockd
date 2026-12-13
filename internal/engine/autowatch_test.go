package engine

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/store"
)

func newAutoWatchEngine(t *testing.T) (*Engine, *store.Store, domain.Site, *captureNotifier) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	engine, err := New(Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Stop)
	capture := &captureNotifier{}
	engine.Hub().SetNotifiers([]notify.Notifier{capture}, []string{string(domain.EventWatch)})
	fakeState.set(product("41", domain.StockOut, 500))
	site, err := engine.SaveSite(ctx, domain.Site{ID: "aw", Kind: "fake", Name: "Fake", BaseURL: "https://fake.test", Enabled: true, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return engine, st, site, capture
}

func pollWith(t *testing.T, engine *Engine, siteID string, status domain.StockStatus) {
	t.Helper()
	fakeState.set(product("41", status, 500))
	if _, err := engine.PollNow(context.Background(), siteID); err != nil {
		t.Fatal(err)
	}
}

func TestQuickSelloutsCreateWatch(t *testing.T) {
	ctx := context.Background()
	engine, st, site, capture := newAutoWatchEngine(t)
	pollWith(t, engine, site.ID, domain.StockOut)
	for round := 1; round <= 2; round++ {
		pollWith(t, engine, site.ID, domain.StockIn)
		pollWith(t, engine, site.ID, domain.StockOut)
		watches, _ := st.ListWatches(ctx, site.ID)
		if round == 1 && len(watches) != 0 {
			t.Fatalf("one quick sellout must not add a watch: %+v", watches)
		}
		if round == 2 {
			if len(watches) != 1 {
				t.Fatalf("two quick sellouts should add a watch, got %+v", watches)
			}
			w := watches[0]
			if !w.Enabled || !w.Notify || w.AutoOrder || w.Origin != domain.WatchOriginAuto || w.ProductName != "P41" {
				t.Fatalf("unexpected auto watch (no accounts → notify only): %+v", w)
			}
		}
	}
	waitFor(t, "auto watch notice", func() bool { return len(noticeTitles(capture, "热门自动关注")) == 1 })
	// 再秒没一次不会重复添加。
	pollWith(t, engine, site.ID, domain.StockIn)
	pollWith(t, engine, site.ID, domain.StockOut)
	if watches, _ := st.ListWatches(ctx, site.ID); len(watches) != 1 {
		t.Fatalf("duplicate auto watch: %+v", watches)
	}
}

func TestColdWatchPausedAndResumedWhenHot(t *testing.T) {
	ctx := context.Background()
	engine, st, site, capture := newAutoWatchEngine(t)
	pollWith(t, engine, site.ID, domain.StockOut)
	watch, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "41", Notify: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if watch.EnabledAt.IsZero() {
		t.Fatal("new enabled watch must record EnabledAt")
	}
	pollWith(t, engine, site.ID, domain.StockIn)
	watches, _ := st.ListWatches(ctx, site.ID)
	settings := engine.Settings().AutoWatch
	if engine.pauseColdWatches(ctx, site, settings, watches, time.Now().Add(10*time.Minute)) {
		t.Fatal("10 minutes in stock is not cold yet")
	}
	if !engine.pauseColdWatches(ctx, site, settings, watches, time.Now().Add(31*time.Minute)) {
		t.Fatal("31 minutes in stock should pause the watch")
	}
	stored, _ := st.GetWatch(ctx, watch.ID)
	if stored.Enabled || !stored.AutoPaused {
		t.Fatalf("watch should be auto-paused: %+v", stored)
	}
	waitFor(t, "pause notice", func() bool { return len(noticeTitles(capture, "冷门停用关注")) == 1 })

	// 手动编辑但保持停用：标记保留。
	stored.Coupon = "X"
	if saved, err := engine.SaveWatch(ctx, stored); err != nil || !saved.AutoPaused {
		t.Fatalf("auto-paused flag lost on edit: %v %+v", err, saved)
	}

	// 售罄后再两次秒没：自动恢复。
	pollWith(t, engine, site.ID, domain.StockOut)
	pollWith(t, engine, site.ID, domain.StockIn)
	pollWith(t, engine, site.ID, domain.StockOut)
	pollWith(t, engine, site.ID, domain.StockIn)
	pollWith(t, engine, site.ID, domain.StockOut)
	stored, _ = st.GetWatch(ctx, watch.ID)
	if !stored.Enabled || stored.AutoPaused {
		t.Fatalf("hot product should resume its paused watch: %+v", stored)
	}
	waitFor(t, "resume notice", func() bool { return len(noticeTitles(capture, "热门恢复关注")) == 1 })
}

func TestManuallyDisabledWatchNotResumed(t *testing.T) {
	ctx := context.Background()
	engine, st, site, _ := newAutoWatchEngine(t)
	pollWith(t, engine, site.ID, domain.StockOut)
	watch, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "41", Notify: true, Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		pollWith(t, engine, site.ID, domain.StockIn)
		pollWith(t, engine, site.ID, domain.StockOut)
	}
	stored, _ := st.GetWatch(ctx, watch.ID)
	if stored.Enabled {
		t.Fatalf("manually disabled watch must stay disabled: %+v", stored)
	}
	if watches, _ := st.ListWatches(ctx, site.ID); len(watches) != 1 {
		t.Fatalf("no extra watch for a product the user already has: %+v", watches)
	}
}
