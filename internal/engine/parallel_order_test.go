package engine

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

// sessionCartProvider 购物车只在会话里（IsolatedSessions）：每次登录发一个新 sid；
// PlaceOrder 记录并发度，并在两笔并行订单共用同一个 sid（共享购物车）时报错。
type sessionCartProvider struct {
	mu            sync.Mutex
	logins        int
	inFlight      map[string]bool
	sids          []string
	active        atomic.Int32
	maxConcurrent atomic.Int32
	placed        atomic.Int32
	failLogin     bool
}

var sessionCartState = &sessionCartProvider{}

func init() {
	provider.Register(provider.Meta{Kind: "sessioncart", Name: "sessioncart", MinInterval: time.Hour, DefaultInterval: time.Hour,
		Caps: provider.Capabilities{Catalog: true, Order: true, Login: true, IsolatedSessions: true}}, func(domain.Site) (provider.Provider, error) {
		return sessionCartState, nil
	})
}

func (s *sessionCartProvider) reset(failLogin bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logins, s.inFlight, s.sids, s.failLogin = 0, map[string]bool{}, nil, failLogin
	s.active.Store(0)
	s.maxConcurrent.Store(0)
	s.placed.Store(0)
}

func (s *sessionCartProvider) Meta() provider.Meta {
	meta, _ := provider.Lookup("sessioncart")
	return meta
}

func (s *sessionCartProvider) Catalog(context.Context, provider.Env) (domain.Catalog, error) {
	return domain.Catalog{Products: []domain.Product{
		product("7", domain.StockIn, 13800),
		product("8", domain.StockIn, 12800),
		product("9", domain.StockIn, 11800),
	}}, nil
}

func (s *sessionCartProvider) Quote(context.Context, provider.Env, domain.OrderSpec) (domain.Quote, error) {
	return domain.Quote{}, nil
}

func (s *sessionCartProvider) Login(_ context.Context, env provider.Env, _ domain.Credentials) (provider.SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLogin {
		return provider.SessionInfo{}, fmt.Errorf("captcha timeout")
	}
	s.logins++
	env.Session.SetCookies([]*http.Cookie{{Name: "sid", Value: fmt.Sprintf("login-%d", s.logins), Path: "/"}})
	return provider.SessionInfo{}, nil
}

func (s *sessionCartProvider) PlaceOrder(_ context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	sid := env.Session.Cookie("sid")
	if sid == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	s.mu.Lock()
	if s.inFlight[sid] {
		s.mu.Unlock()
		return domain.OrderResult{}, fmt.Errorf("%w: cart shared with a concurrent order (sid %s)", provider.ErrOrderRejected, sid)
	}
	s.inFlight[sid] = true
	s.sids = append(s.sids, sid)
	s.mu.Unlock()
	cur := s.active.Add(1)
	for {
		prev := s.maxConcurrent.Load()
		if cur <= prev || s.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(80 * time.Millisecond)
	s.active.Add(-1)
	s.mu.Lock()
	delete(s.inFlight, sid)
	s.mu.Unlock()
	s.placed.Add(1)
	return domain.OrderResult{OrderID: spec.ProductID, InvoiceID: "inv-" + spec.ProductID}, nil
}

func newSessionCartSite(t *testing.T, engine *Engine, products ...string) (domain.Site, domain.Account) {
	t.Helper()
	ctx := context.Background()
	site, err := engine.SaveSite(ctx, domain.Site{ID: "scart", Kind: "sessioncart", Name: "SessionCart", BaseURL: "https://scart.test", Enabled: true, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	user, pass := "me@example.com", "pw"
	account, err := engine.SaveAccount(ctx, AccountInput{SiteID: site.ID, Label: "main", Username: &user, Password: &pass,
		Cookies: []*http.Cookie{{Name: "sid", Value: "main", Path: "/"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range products {
		if _, err := engine.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: pid, Cycle: domain.CycleMonthly, Qty: 1, AccountID: account.ID, AutoOrder: true, MaxOrders: 1, Notify: true, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	return site, account
}

func TestSameAccountOrdersRunInParallelOnIsolatedSessions(t *testing.T) {
	ctx := context.Background()
	sessionCartState.reset(false)
	engine, st, _ := newOrderEngine(t)
	site, account := newSessionCartSite(t, engine, "7", "8", "9")

	if _, err := engine.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "three orders placed", func() bool { return sessionCartState.placed.Load() == 3 })
	if got := sessionCartState.maxConcurrent.Load(); got < 2 {
		t.Fatalf("same-account orders did not overlap: maxConcurrent=%d", got)
	}
	orders, _ := st.ListOrders(ctx, 10)
	for _, ord := range orders {
		if ord.Status != domain.OrderPlaced {
			t.Fatalf("order %s status %s err %q", ord.ProductID, ord.Status, ord.Error)
		}
	}
	sessionCartState.mu.Lock()
	sids := append([]string(nil), sessionCartState.sids...)
	logins := sessionCartState.logins
	sessionCartState.mu.Unlock()
	seen := map[string]bool{}
	for _, sid := range sids {
		if seen[sid] {
			t.Fatalf("two orders used the same session %q: %v", sid, sids)
		}
		seen[sid] = true
	}
	if !seen["main"] || logins != 2 {
		t.Fatalf("want main session + 2 isolated logins, got sids=%v logins=%d", sids, logins)
	}
	// 独立会话的 Cookie 不能写回账号，主会话保持不变。
	stored, err := st.GetAccount(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range stored.Cookies {
		if c.Name == "sid" && c.Value != "main" {
			t.Fatalf("isolated session leaked into the account: sid=%s", c.Value)
		}
	}
}

func TestIsolatedLoginFailureFallsBackToQueue(t *testing.T) {
	ctx := context.Background()
	sessionCartState.reset(true)
	engine, st, _ := newOrderEngine(t)
	site, account := newSessionCartSite(t, engine, "7", "8")

	if _, err := engine.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both orders placed on the main session", func() bool { return sessionCartState.placed.Load() == 2 })
	if got := sessionCartState.maxConcurrent.Load(); got != 1 {
		t.Fatalf("fallback should queue: maxConcurrent=%d", got)
	}
	stored, _ := st.GetAccount(ctx, account.ID)
	if stored.Status == domain.AccountExpired || stored.CredentialsRejected {
		t.Fatalf("isolated login failure must not touch the account: %+v", stored)
	}
}

func TestDuplicateWatchesOrderOnce(t *testing.T) {
	ctx := context.Background()
	sessionCartState.reset(false)
	engine, st, _ := newOrderEngine(t)
	site, _ := newSessionCartSite(t, engine, "8", "8")

	if _, err := engine.PollNow(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "one order placed", func() bool { return sessionCartState.placed.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	if got := sessionCartState.placed.Load(); got != 1 {
		t.Fatalf("duplicate watch ordered twice: placed=%d", got)
	}
	orders, _ := st.ListOrders(ctx, 10)
	if len(orders) != 1 {
		t.Fatalf("want 1 order record, got %d", len(orders))
	}
}
