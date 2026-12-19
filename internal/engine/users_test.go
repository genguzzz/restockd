package engine

import (
	"context"

	"encoding/json"
	"github.com/genguzzz/restockd/internal/tgbot"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/store"
)

func TestRestockPushToSubscribers(t *testing.T) {
	var mu sync.Mutex
	var sent []map[string]any
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"b"}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			time.Sleep(100 * time.Millisecond)
			w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			mu.Lock()
			sent = append(sent, body)
			mu.Unlock()
			w.Write([]byte(`{"ok":true,"result":{}}`))
		default:
			w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tg.Close()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, err := New(Options{Store: st, TelegramAPI: tg.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	settings := e.Settings()
	settings.PublicBot = PublicBotSettings{Enabled: true, Token: "x"}
	if err := e.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	for e.publicBot() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	alice, _, _ := st.LoginTelegramUser(ctx, 42, "a", "A")
	bob, _, _ := st.LoginTelegramUser(ctx, 43, "b", "B")
	_, _ = st.AddUserSub(ctx, alice.ID, "s1", "p1", 0)
	_, _ = st.AddUserSub(ctx, bob.ID, "s1", "p1", 0)
	_ = st.SetUserFlag(ctx, bob.ID, store.UserNotify, false)
	site := domain.Site{ID: "s1", Name: "Shop <1>", Enabled: true}
	product := domain.Product{ID: "p1", Name: "Tokyo & Pro", URL: "https://shop.test/p1", Region: "日本 东京", Prices: []domain.Price{{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 500, Currency: "USD"}}}}
	event := domain.Event{Type: domain.EventRestock, SiteID: "s1", ProductID: "p1", Detail: "上次补货 2 天前"}
	e.notifySubscribers(site, event, product)
	e.notifySubscribers(site, event, product) // flapping stock within 5 minutes: no second push
	e.notifySubscribers(site, domain.Event{Type: domain.EventSoldOut, SiteID: "s1", ProductID: "p1"}, product)
	hidden := site
	hidden.HiddenProducts = []string{"p1"}
	e.users.mu.Lock()
	e.users.notified = map[string]time.Time{} // not de-dup: the hidden product itself must be skipped
	e.users.mu.Unlock()
	e.notifySubscribers(hidden, event, product)
	off := site
	off.Enabled = false
	e.notifySubscribers(off, event, product)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 {
		t.Fatalf("want exactly one push (alice), got %d: %v", len(sent), sent)
	}
	msg := sent[0]
	text := msg["text"].(string)
	if int64(msg["chat_id"].(float64)) != 42 || !strings.Contains(text, "Shop &lt;1&gt;") || !strings.Contains(text, "Tokyo &amp; Pro") || !strings.Contains(text, "5.00 USD") {
		t.Fatalf("message: %v", msg)
	}
	markup, _ := json.Marshal(msg["reply_markup"])
	if !strings.Contains(string(markup), "https://shop.test/p1") || !strings.Contains(string(markup), "unsub:") {
		t.Fatalf("buttons: %s", markup)
	}
}

// fakeTG records every Bot API call by method.
type fakeTG struct {
	mu    sync.Mutex
	calls map[string][]map[string]any
}

func (f *fakeTG) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch method {
	case "getMe":
		w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"b"}}`))
		return
	case "getUpdates":
		time.Sleep(100 * time.Millisecond)
		w.Write([]byte(`{"ok":true,"result":[]}`))
		return
	}
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string][]map[string]any{}
	}
	f.calls[method] = append(f.calls[method], body)
	f.mu.Unlock()
	w.Write([]byte(`{"ok":true,"result":{}}`))
}

func (f *fakeTG) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[method])
}

func newBotEngine(t *testing.T) (*Engine, *store.Store, *fakeTG) {
	t.Helper()
	fake := &fakeTG{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, _ := New(Options{Store: st, TelegramAPI: server.URL})
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Stop)
	settings := e.Settings()
	settings.PublicBot = PublicBotSettings{Enabled: true, Token: "x"}
	settings.Telegram.ChatID = "999" // admin chat for feedback
	if err := e.SaveSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	for e.publicBot() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	return e, st, fake
}

func TestFeedbackFlowStoresAndForwards(t *testing.T) {
	e, st, fake := newBotEngine(t)
	ctx := context.Background()
	h := botHandler{e: e}
	from := tgbotUser(55, "carol", "Carol")
	h.Message(ctx, from, 55, 1, "hello", false) // not in feedback mode: treated as a search, nothing stored
	h.Command(ctx, from, 55, "/feedback", "")
	h.Message(ctx, from, 55, 2, "页面打不开", true)
	items, _ := st.ListFeedback(ctx, 10)
	if len(items) != 1 || items[0].Text != "页面打不开" || !items[0].HasMedia || items[0].TelegramUsername != "carol" {
		t.Fatalf("feedback: %+v", items)
	}
	if fake.count("forwardMessage") != 1 {
		t.Fatalf("feedback must be forwarded to the admin chat, got %d", fake.count("forwardMessage"))
	}
	h.Message(ctx, from, 55, 3, "second message", false) // feedback mode is one-shot
	if items, _ := st.ListFeedback(ctx, 10); len(items) != 1 {
		t.Fatalf("only the message right after /feedback is feedback: %d", len(items))
	}
	if err := st.SetFeedbackHandled(ctx, items[0].ID, true); err != nil {
		t.Fatal(err)
	}
}

func TestSiteFollowersGetPushed(t *testing.T) {
	e, st, fake := newBotEngine(t)
	ctx := context.Background()
	if err := st.SaveSite(ctx, domain.Site{ID: "s1", Kind: "whmcs", Name: "Shop", Enabled: true, Config: map[string]string{"groups": "g"}}); err != nil {
		t.Fatal(err)
	}
	h := botHandler{e: e}
	from := tgbotUser(66, "dan", "Dan")
	if msg := h.Callback(ctx, from, 66, 0, "ts:0:s1"); !strings.Contains(msg, "已关注") {
		t.Fatalf("follow site via bot: %q", msg)
	}
	user, err := st.UserByTelegramID(ctx, 66)
	if err != nil {
		t.Fatal("bot follow must create the user (same account as web login)")
	}
	if subs, _ := st.UserSiteSubs(ctx, user.ID); len(subs) != 1 {
		t.Fatalf("site follow stored: %v", subs)
	}
	before := fake.count("sendMessage")
	e.notifySubscribers(domain.Site{ID: "s1", Name: "Shop", Enabled: true}, domain.Event{Type: domain.EventRestock, SiteID: "s1", ProductID: "any"}, domain.Product{ID: "any", Name: "Any"})
	deadline := time.Now().Add(3 * time.Second)
	for fake.count("sendMessage") == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fake.count("sendMessage") != before+1 {
		t.Fatalf("site follower must get the restock push")
	}
	if msg := h.Callback(ctx, from, 66, 0, "us:s1"); msg != "已取消关注站点" {
		t.Fatalf("unfollow: %q", msg)
	}
}

func tgbotUser(id int64, username, first string) tgbot.User {
	return tgbot.User{ID: id, Username: username, FirstName: first}
}
