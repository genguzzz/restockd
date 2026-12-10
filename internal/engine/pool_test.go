package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

func noticeTitles(capture *captureNotifier, contains string) []string {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	var titles []string
	for _, message := range capture.messages {
		if strings.Contains(message.Title, contains) {
			titles = append(titles, message.Title)
		}
	}
	return titles
}

func poolAccount(t *testing.T, engine *Engine, site domain.Site, label, password string, priority int) domain.Account {
	t.Helper()
	account, err := engine.SaveAccount(context.Background(), AccountInput{SiteID: site.ID, Label: label, Username: ptr(label + "@example.com"), Password: &password, Priority: &priority})
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func TestPoolRotatesOnRejectedPassword(t *testing.T) {
	ctx := context.Background()
	engine, st, site, capture := newAuthEngine(t)
	// 顺序看 priority，不看创建先后。
	good := poolAccount(t, engine, site, "good", "right", 1)
	bad := poolAccount(t, engine, site, "bad", "wrong", 0)
	watch, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "1", AccountID: domain.PoolAccount, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	order, err := engine.OrderWatch(ctx, watch.ID, false, true)
	if err != nil || order.Status != domain.OrderPlaced || order.AccountID != good.ID {
		t.Fatalf("pool should fall through to the next account: %v %+v", err, order)
	}
	stored, _ := st.GetAccount(ctx, bad.ID)
	if !stored.CredentialsRejected || stored.PoolUsable() {
		t.Fatalf("rejected account must leave the pool: %+v", stored)
	}
	waitFor(t, "pool switch notice", func() bool { return len(noticeTitles(capture, "号池切换: bad")) == 1 })

	// 之后直接用新首选，不再尝试被拒的账号。
	authState.reset()
	if order, err := engine.OrderWatch(ctx, watch.ID, false, true); err != nil || order.AccountID != good.ID {
		t.Fatalf("second order: %v %+v", err, order)
	}
	if logins, orders := authState.reset(); logins != 0 || orders != 1 {
		t.Fatalf("want 1 order without login, got logins=%d orders=%d", logins, orders)
	}

	// 最后一个账号也被拒（站点改了密码、会话过期）：号池空了，下单直接报错并提醒。
	if _, err := setCredentials(engine, good, "good@example.com", ptr("wrong")); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SetCookies(ctx, good.ID, []*http.Cookie{{Name: "sid", Value: "stale"}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.OrderWatch(ctx, watch.ID, false, true); err == nil {
		t.Fatal("order with a rejected password must fail")
	}
	waitFor(t, "empty pool notice", func() bool { return len(noticeTitles(capture, "号池已无可用账号")) == 1 })
	if _, err := engine.OrderWatch(ctx, watch.ID, false, true); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("want ErrPoolEmpty, got %v", err)
	}
}

func TestAccountFailureClassification(t *testing.T) {
	for err, want := range map[error]bool{errAutoLogin: true, ErrNoCredentials: true, errors.New("out of stock"): false, context.Canceled: false} {
		if accountFailure(err) != want {
			t.Fatalf("accountFailure(%v) != %v", err, want)
		}
	}
}

func TestAccountCheckerFindsRejectedPassword(t *testing.T) {
	ctx := context.Background()
	engine, st, site, capture := newAuthEngine(t)
	first := poolAccount(t, engine, site, "first", "right", 0)
	second := poolAccount(t, engine, site, "second", "right", 1)
	if _, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "1", AccountID: domain.PoolAccount, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// 站点把 first 的密码改了。
	if _, err := setCredentials(engine, first, "first@example.com", ptr("wrong")); err != nil {
		t.Fatal(err)
	}
	// 每拍每站点只校验一个账号：两拍才全部校验完，最久未校验的先来。
	engine.checkAccounts(ctx)
	if logins, _ := authState.reset(); logins != 1 {
		t.Fatalf("one account per site per tick, got %d logins", logins)
	}
	engine.checkAccounts(ctx)
	engine.checkAccounts(ctx) // 都刚校验过（或被拒）：不再登录
	if logins, _ := authState.reset(); logins != 1 {
		t.Fatalf("want exactly one more login, got %d", logins)
	}
	a, _ := st.GetAccount(ctx, first.ID)
	b, _ := st.GetAccount(ctx, second.ID)
	if !a.CredentialsRejected || b.Status != domain.AccountActive {
		t.Fatalf("check results: first=%+v second=%+v", a, b)
	}
	waitFor(t, "pool switch notice", func() bool { return len(noticeTitles(capture, "号池切换: first")) == 1 })

	// 间隔为 0 关闭巡检。
	settings := engine.Settings()
	settings.Accounts.CheckIntervalMin = 0
	engine.ApplySettings(settings)
	engine.mu.Lock()
	clear(engine.autoChecks)
	engine.mu.Unlock()
	engine.checkAccounts(ctx)
	if logins, _ := authState.reset(); logins != 0 {
		t.Fatalf("disabled checker must not log in, got %d", logins)
	}
}

func TestAccountActionRequiredLeavesPoolUntilChecked(t *testing.T) {
	ctx := context.Background()
	engine, st, site, capture := newAuthEngine(t)
	phone := poolAccount(t, engine, site, "needsphone", "right", 0)
	good := poolAccount(t, engine, site, "good", "right", 1)
	watch, _ := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "1", AccountID: domain.PoolAccount, Enabled: true})
	order, err := engine.OrderWatch(ctx, watch.ID, false, true)
	if err != nil || order.AccountID != good.ID {
		t.Fatalf("pool should move past the account that needs action: %v %+v", err, order)
	}
	stored, _ := st.GetAccount(ctx, phone.ID)
	if stored.ActionRequired == "" || stored.PoolUsable() || stored.CredentialsRejected {
		t.Fatalf("account must be flagged, out of the pool, password not rejected: %+v", stored)
	}
	waitFor(t, "action notice", func() bool { return len(noticeTitles(capture, "账号需要在站点上处理: needsphone")) == 1 })

	// 固定账号的关注：被标记时直接不下单，不再去站点碰壁。
	fixed, _ := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "1", AccountID: phone.ID, Enabled: true})
	authState.reset()
	if _, err := engine.OrderWatch(ctx, fixed.ID, false, true); !errors.Is(err, provider.ErrAccountAction) {
		t.Fatalf("want ErrAccountAction before ordering, got %v", err)
	}
	if _, orders := authState.reset(); orders != 0 {
		t.Fatalf("flagged account must not reach the site, got %d orders", orders)
	}
	// 校验成功（用户在站点上处理完）后恢复。
	if checked, err := engine.CheckAccount(ctx, phone.ID); err != nil || checked.ActionRequired != "" || !checked.PoolUsable() {
		t.Fatalf("check should clear the flag: %v %+v", err, checked)
	}
}
