package engine

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

func TestPhantomStockPausesAutoOrderUntilRestock(t *testing.T) {
	ctx := context.Background()
	engine, st, site, _ := newAutoWatchEngine(t)
	pollWith(t, engine, site.ID, domain.StockOut)
	account, err := engine.SaveAccount(ctx, AccountInput{SiteID: site.ID, Label: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SetCookies(ctx, account.ID, []*http.Cookie{{Name: "sid", Value: "s1"}}, ""); err != nil {
		t.Fatal(err)
	}
	watch, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "41", AccountID: account.ID, AutoOrder: true, Notify: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	fakeState.mu.Lock()
	fakeState.orders, fakeState.orderErr = nil, provider.ErrOutOfStock
	fakeState.mu.Unlock()
	t.Cleanup(func() {
		fakeState.mu.Lock()
		fakeState.orderErr = nil
		fakeState.mu.Unlock()
	})
	// 补货 → 锁单报缺货
	pollWith(t, engine, site.ID, domain.StockIn)
	waitFor(t, "first attempt", func() bool { return fakeState.orderCount() == 1 })
	waitFor(t, "phantom mark", func() bool { return engine.phantoms.held(site.ID, "41", time.Now()) })
	clearTrigger := func() {
		stored, _ := st.GetWatch(ctx, watch.ID)
		stored.LastTriggered = time.Time{} // 跳过 45 s 重试冷却
		if err := st.SaveWatch(ctx, stored); err != nil {
			t.Fatal(err)
		}
	}
	// 站点仍显示有货：不再重试
	clearTrigger()
	pollWith(t, engine, site.ID, domain.StockIn)
	time.Sleep(200 * time.Millisecond)
	if n := fakeState.orderCount(); n != 1 {
		t.Fatalf("phantom stock must not be retried every poll: %d attempts", n)
	}
	// 真售罄再补货：恢复锁单
	pollWith(t, engine, site.ID, domain.StockOut)
	clearTrigger()
	pollWith(t, engine, site.ID, domain.StockIn)
	waitFor(t, "retry after real restock", func() bool { return fakeState.orderCount() == 2 })
}

func TestPhantomHoldExpires(t *testing.T) {
	p := phantomStock{until: map[string]time.Time{}}
	now := time.Now()
	p.mark("s", "p", now)
	if !p.held("s", "p", now.Add(time.Hour)) || p.held("s", "p", now.Add(phantomHold)) {
		t.Fatal("hold should last phantomHold")
	}
}
