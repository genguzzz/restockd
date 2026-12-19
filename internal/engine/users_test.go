package engine

import (
	"context"
	"encoding/json"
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
		default:
			mu.Lock()
			sent = append(sent, body)
			mu.Unlock()
			w.Write([]byte(`{"ok":true,"result":{}}`))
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
