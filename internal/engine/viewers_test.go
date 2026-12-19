package engine

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/store"
)

// lazyProvider 间隔很短的假站点，用来观察调度。
type lazyProvider struct{ polls atomic.Int32 }

var lazyState = &lazyProvider{}

func init() {
	provider.Register(provider.Meta{Kind: "fakelazy", Name: "fakelazy", DefaultInterval: time.Second, Caps: provider.Capabilities{Catalog: true}}, func(domain.Site) (provider.Provider, error) {
		return lazyState, nil
	})
}

func (f *lazyProvider) Meta() provider.Meta {
	meta, _ := provider.Lookup("fakelazy")
	return meta
}

func (f *lazyProvider) Catalog(context.Context, provider.Env) (domain.Catalog, error) {
	f.polls.Add(1)
	return domain.Catalog{Products: []domain.Product{product("1", domain.StockOut, 100)}}, nil
}

func nextPollIn(t *testing.T, st *store.Store, siteID string) time.Duration {
	t.Helper()
	return time.Until(nextPollAt(t, st, siteID))
}

func nextPollAt(t *testing.T, st *store.Store, siteID string) time.Time {
	t.Helper()
	site, err := st.GetSite(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	return site.NextPollAt
}

// onGrid 下次轮询排在 interval 网格上，且不超过一个间隔之后。
func onGrid(t *testing.T, st *store.Store, siteID string, interval time.Duration) bool {
	t.Helper()
	next := nextPollAt(t, st, siteID)
	return next.Equal(next.Truncate(interval)) && time.Until(next) > 0 && time.Until(next) <= interval
}

func TestOnDemandPolling(t *testing.T) {
	restore := viewerRefreshMin
	viewerRefreshMin = 0
	defer func() { viewerRefreshMin = restore }()
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	engine, _ := New(Options{Store: st})
	_ = engine.Start(ctx)
	defer engine.Stop()
	engine.Hub().SetNotifiers(nil, nil)
	lazySettings := engine.Settings()
	lazySettings.Polling.Lazy = true
	engine.ApplySettings(lazySettings)
	lazyState.polls.Store(0)
	site, err := engine.SaveSite(ctx, domain.Site{ID: "lz", Kind: "fakelazy", Name: "Lazy", BaseURL: "https://lazy.test", Enabled: true, IntervalSec: 1, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	// 无关注、无人访问：首轮后排到下一个整点。
	waitFor(t, "first poll", func() bool { return lazyState.polls.Load() >= 1 })
	waitFor(t, "idle schedule", func() bool { return onGrid(t, st, site.ID, time.Hour) })

	// 有人访问：立即刷一次，之后排到 5 分钟网格。
	before := lazyState.polls.Load()
	engine.TouchViewer()
	waitFor(t, "viewer refresh", func() bool { return lazyState.polls.Load() > before })
	waitFor(t, "viewer schedule", func() bool { return onGrid(t, st, site.ID, 5*time.Minute) })
	// 访问持续时再次 Touch 不重复触发。
	steady := lazyState.polls.Load()
	engine.TouchViewer()
	time.Sleep(200 * time.Millisecond)
	if lazyState.polls.Load() != steady {
		t.Fatal("touch while already active must not trigger another poll")
	}

	// 加关注：立即按站点间隔（1s）轮询。
	watch, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "1", Enabled: true, Notify: true})
	if err != nil {
		t.Fatal(err)
	}
	afterWatch := lazyState.polls.Load()
	waitFor(t, "watched fast polling", func() bool { return lazyState.polls.Load() >= afterWatch+2 })

	// 删关注：降回低频（访问中 → 5 分钟网格）。
	if err := engine.DeleteWatch(ctx, watch.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "back to lazy", func() bool {
		next := nextPollAt(t, st, site.ID)
		return next.Equal(next.Truncate(5*time.Minute)) && time.Until(next) > time.Second
	})
}

// limitedProvider 每次轮询都被站点限流（Retry-After 1 小时）。
type limitedProvider struct{ polls atomic.Int32 }

var limitedState = &limitedProvider{}

func init() {
	provider.Register(provider.Meta{Kind: "fakelimited", Name: "fakelimited", DefaultInterval: time.Second, Caps: provider.Capabilities{Catalog: true}}, func(domain.Site) (provider.Provider, error) {
		return limitedState, nil
	})
}

func (f *limitedProvider) Meta() provider.Meta {
	meta, _ := provider.Lookup("fakelimited")
	return meta
}

func (f *limitedProvider) Catalog(context.Context, provider.Env) (domain.Catalog, error) {
	f.polls.Add(1)
	return domain.Catalog{}, &fetch.RateLimitError{RetryAfter: time.Hour}
}

func TestWakeRespectsBackoff(t *testing.T) {
	restore := viewerRefreshMin
	viewerRefreshMin = 0
	defer func() { viewerRefreshMin = restore }()
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	engine, _ := New(Options{Store: st})
	_ = engine.Start(ctx)
	defer engine.Stop()
	engine.Hub().SetNotifiers(nil, nil)
	limitedState.polls.Store(0)
	site, err := engine.SaveSite(ctx, domain.Site{ID: "rl", Kind: "fakelimited", Name: "Limited", BaseURL: "https://limited.test", Enabled: true, IntervalSec: 1, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "rate-limited poll scheduled", func() bool {
		stored, _ := st.GetSite(ctx, site.ID)
		return stored.ConsecutiveFail == 1
	})
	if next := nextPollIn(t, st, site.ID); next < 50*time.Minute {
		t.Fatalf("Retry-After not honoured: next poll in %s", next)
	}
	engine.TouchViewer()
	engine.RescheduleSite(site.ID)
	time.Sleep(300 * time.Millisecond)
	if polls := limitedState.polls.Load(); polls != 1 {
		t.Fatalf("wake must not poll a rate-limited site early, got %d polls", polls)
	}
}

func TestSiteIntervalNeverBelowSiteSetting(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	engine, _ := New(Options{Store: st})
	engine.ApplySettings(Settings{Polling: PollingSettings{Lazy: true, IdleIntervalSec: 60, ViewerIntervalSec: 30}})
	runner := &siteRunner{site: domain.Site{ID: "x", IntervalSec: 600}, provider: lazyState}
	if interval, watched := engine.siteInterval(ctx, runner); watched || interval != 10*time.Minute {
		t.Fatalf("lazy interval must not undercut the site's own interval, got %s", interval)
	}
}

// Default (lazy off): an unwatched site polls at its own interval, not the idle hour.
func TestSiteIntervalDefaultIsSiteInterval(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	engine, _ := New(Options{Store: st})
	engine.ApplySettings(DefaultSettings())
	runner := &siteRunner{site: domain.Site{ID: "x", IntervalSec: 60}, provider: lazyState}
	if interval, _ := engine.siteInterval(ctx, runner); interval != time.Minute {
		t.Fatalf("unwatched site must poll every minute by default, got %s", interval)
	}
	// With lazy on, a site some ordinary user follows still counts as watched.
	settings := DefaultSettings()
	settings.Polling.Lazy = true
	engine.ApplySettings(settings)
	if interval, watched := engine.siteInterval(ctx, runner); watched || interval != time.Hour {
		t.Fatalf("lazy unwatched: %s %v", interval, watched)
	}
	user, _, _ := st.LoginTelegramUser(ctx, 1, "", "")
	_, _ = st.AddUserSub(ctx, user.ID, "x", "p", 0)
	if interval, watched := engine.siteInterval(ctx, runner); !watched || interval != time.Minute {
		t.Fatalf("followed site must poll at its own interval: %s %v", interval, watched)
	}
}
