package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/store"
)

// fakeTelegram is a minimal Bot API: getMe, a getUpdates queue the test feeds, and recorded sends.
type fakeTelegram struct {
	mu      sync.Mutex
	updates []string
	sent    []map[string]any
	nextID  int
}

func (f *fakeTelegram) push(update string) {
	f.mu.Lock()
	f.nextID++
	f.updates = append(f.updates, strings.Replace(update, "{", `{"update_id":`+itoa(f.nextID)+`,`, 1))
	f.mu.Unlock()
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func (f *fakeTelegram) sentTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, m := range f.sent {
		out = append(out, m["text"].(string))
	}
	return out
}

func (f *fakeTelegram) lastButtons() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.Marshal(f.sent[len(f.sent)-1]["reply_markup"])
	return string(raw)
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch method {
	case "getMe":
		w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"test_bot","is_bot":true}}`))
	case "getUpdates":
		for range 20 {
			f.mu.Lock()
			if len(f.updates) > 0 {
				out := "[" + strings.Join(f.updates, ",") + "]"
				f.updates = nil
				f.mu.Unlock()
				w.Write([]byte(`{"ok":true,"result":` + out + `}`))
				return
			}
			f.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		w.Write([]byte(`{"ok":true,"result":[]}`))
	default:
		f.mu.Lock()
		if method == "sendMessage" || method == "editMessageText" {
			f.sent = append(f.sent, body)
		}
		f.mu.Unlock()
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}
}

func newUserTestServer(t *testing.T) (*testServer, *fakeTelegram, *engine.Engine) {
	t.Helper()
	ctx := context.Background()
	tg := &fakeTelegram{}
	tgServer := httptest.NewServer(tg)
	t.Cleanup(tgServer.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng, err := engine.New(engine.Options{Store: st, TelegramAPI: tgServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	settings := eng.Settings()
	settings.PublicBot = engine.PublicBotSettings{Enabled: true, Token: "T0KEN", SubLimit: 2}
	if err := eng.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	handler, err := New(ctx, Options{Engine: eng, Store: st, Password: "pw", Static: fstest.MapFS{"index.html": {Data: []byte("spa")}}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	deadline := time.Now().Add(5 * time.Second)
	for eng.PublicBotStatus()["ready"] != true && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return &testServer{t: t, http: server, client: server.Client(), store: st, api: handler}, tg, eng
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTelegramLoginFollowAndPermissions(t *testing.T) {
	server, tg, _ := newUserTestServer(t)
	ctx := context.Background()
	for _, site := range []domain.Site{
		{ID: "s1", Kind: "whmcs", Name: "Shop", BaseURL: "https://shop.test", Enabled: true, Config: map[string]string{"groups": "g"}, HiddenProducts: []string{"hidden"}},
	} {
		if err := server.store.SaveSite(ctx, site); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"p1", "p2", "p3", "hidden"} {
		if err := server.store.UpsertProduct(ctx, "s1", domain.Product{ID: id, SiteID: "s1", Name: "Plan " + id, URL: "https://shop.test/" + id, Stock: domain.Stock{Status: domain.StockOut}}); err != nil {
			t.Fatal(err)
		}
	}

	// 1) start: deep link to the bot
	resp, body, _ := server.do(http.MethodPost, "/api/user/login", "{}")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body["url"].(string), "https://t.me/test_bot?start=login_") {
		t.Fatalf("login start: %d %v", resp.StatusCode, body)
	}
	token := body["token"].(string)
	if _, body, _ := server.do(http.MethodPost, "/api/user/login/poll", `{"token":"`+token+`"}`); body["state"] != "pending" {
		t.Fatalf("pending: %v", body)
	}
	// 2) /start in Telegram -> confirmation button, nothing logged in yet
	tg.push(`{"message":{"message_id":1,"from":{"id":42,"username":"alice","first_name":"Alice"},"chat":{"id":42,"type":"private"},"text":"/start login_` + token + `"}}`)
	waitFor(t, "confirmation message", func() bool { return len(tg.sentTexts()) > 0 })
	if !strings.Contains(tg.lastButtons(), "login:"+token) {
		t.Fatalf("confirmation needs a login button: %s", tg.lastButtons())
	}
	if _, body, _ := server.do(http.MethodPost, "/api/user/login/poll", `{"token":"`+token+`"}`); body["state"] != "pending" {
		t.Fatalf("still pending before confirm: %v", body)
	}
	// 3) confirm -> poll returns done and sets the user cookie (once)
	tg.push(`{"callback_query":{"id":"q1","from":{"id":42,"username":"alice","first_name":"Alice"},"data":"login:` + token + `","message":{"message_id":9,"chat":{"id":42}}}}`)
	var cookie *http.Cookie
	waitFor(t, "login done", func() bool {
		req, _ := http.NewRequest(http.MethodPost, server.http.URL+"/api/user/login/poll", strings.NewReader(`{"token":"`+token+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		for _, c := range resp.Cookies() {
			if c.Name == userCookie {
				cookie = c
			}
		}
		return out["state"] == "done"
	})
	if cookie == nil {
		t.Fatal("no user cookie")
	}
	if _, body, _ := server.do(http.MethodPost, "/api/user/login/poll", `{"token":"`+token+`"}`); body["state"] != "expired" {
		t.Fatalf("token is single use: %v", body)
	}
	server.cookie = cookie

	resp, body, _ = server.do(http.MethodGet, "/api/user/me", "")
	if resp.StatusCode != http.StatusOK || body["user"].(map[string]any)["telegram_username"] != "alice" {
		t.Fatalf("me: %d %v", resp.StatusCode, body)
	}
	// follow: limit 2, hidden products refused
	for _, id := range []string{"p1", "p2"} {
		if resp, body, _ := server.do(http.MethodPost, "/api/user/subs", `{"site_id":"s1","product_id":"`+id+`"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("follow %s: %d %v", id, resp.StatusCode, body)
		}
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/user/subs", `{"site_id":"s1","product_id":"p3"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("over the limit: %d", resp.StatusCode)
	}
	if resp, _, _ := server.do(http.MethodDelete, "/api/user/subs/s1/p2", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("unfollow: %d", resp.StatusCode)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/user/subs", `{"site_id":"s1","product_id":"hidden"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("hidden product: %d", resp.StatusCode)
	}
	_, _, subs := server.do(http.MethodGet, "/api/user/subs", "")
	if len(subs) != 1 || subs[0].(map[string]any)["product"].(map[string]any)["name"] != "Plan p1" {
		t.Fatalf("subs: %v", subs)
	}
	// A user session is not an admin session: no orders, watches, sites, settings or users.
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/sites/s1/products/p1/order"},
		{http.MethodGet, "/api/watches"},
		{http.MethodPost, "/api/watches"},
		{http.MethodGet, "/api/sites"},
		{http.MethodGet, "/api/settings"},
		{http.MethodGet, "/api/users"},
		{http.MethodGet, "/api/me"},
	} {
		if resp, _, _ := server.do(c.method, c.path, "{}"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("user reached %s %s: %d", c.method, c.path, resp.StatusCode)
		}
	}
	// public products: visible ones only, for anyone
	server.cookie = nil
	resp, body, _ = server.do(http.MethodGet, "/api/public/products", "")
	if resp.StatusCode != http.StatusOK || len(body["products"].([]any)) != 3 {
		t.Fatalf("public products: %d %v", resp.StatusCode, body)
	}
	if resp, _, _ := server.do(http.MethodGet, "/api/user/me", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("visitor me: %d", resp.StatusCode)
	}
	// admin disables the user -> their session stops working
	server.login()
	users, _ := server.store.ListUsers(ctx)
	if resp, _, _ := server.do(http.MethodPut, "/api/users/"+users[0].ID, `{"disabled":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("disable: %d", resp.StatusCode)
	}
	server.cookie = cookie
	if resp, _, _ := server.do(http.MethodGet, "/api/user/me", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("disabled user still signed in: %d", resp.StatusCode)
	}
}

func TestLoginDeniedAndForgedCookie(t *testing.T) {
	server, tg, _ := newUserTestServer(t)
	_, body, _ := server.do(http.MethodPost, "/api/user/login", "{}")
	token := body["token"].(string)
	tg.push(`{"callback_query":{"id":"q","from":{"id":7},"data":"deny:` + token + `","message":{"message_id":1,"chat":{"id":7}}}}`)
	waitFor(t, "denied", func() bool {
		_, body, _ := server.do(http.MethodPost, "/api/user/login/poll", `{"token":"`+token+`"}`)
		return body["state"] == "denied"
	})
	server.cookie = &http.Cookie{Name: userCookie, Value: "someid.99999999999.deadbeef"}
	if resp, _, _ := server.do(http.MethodGet, "/api/user/me", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged cookie accepted: %d", resp.StatusCode)
	}
}

func TestLoginResumeLinkReturnsToOrigin(t *testing.T) {
	server, tg, eng := newUserTestServer(t)
	ctx := context.Background()
	settings := eng.Settings()
	settings.PublicBot.SiteURL = server.http.URL // the domain the browser is on
	if err := eng.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	_, body, _ := server.do(http.MethodPost, "/api/user/login", `{"redirect":"/products?q=tokyo"}`)
	token := body["token"].(string)
	tg.push(`{"callback_query":{"id":"q","from":{"id":77,"first_name":"C"},"data":"login:` + token + `","message":{"message_id":5,"chat":{"id":77}}}}`)
	var resumeURL string
	waitFor(t, "resume button", func() bool {
		if len(tg.sentTexts()) == 0 {
			return false
		}
		markup := tg.lastButtons()
		i := strings.Index(markup, server.http.URL+"/login?resume=")
		if i < 0 {
			return false
		}
		resumeURL = markup[i:]
		resumeURL = resumeURL[:strings.IndexByte(resumeURL, '"')]
		return true
	})
	code := resumeURL[strings.Index(resumeURL, "resume=")+len("resume="):]
	resp, body, _ := server.do(http.MethodPost, "/api/user/login/resume", `{"code":"`+code+`"}`)
	if resp.StatusCode != http.StatusOK || body["redirect"] != "/products?q=tokyo" {
		t.Fatalf("resume: %d %v", resp.StatusCode, body)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == userCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("resume must set the user cookie")
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/user/login/resume", `{"code":"`+code+`"}`); resp.StatusCode != http.StatusGone {
		t.Fatalf("resume code is single use: %d", resp.StatusCode)
	}
	// open redirects are dropped; unknown hosts do not become the link origin
	_, body, _ = server.do(http.MethodPost, "/api/user/login", `{"redirect":"//evil.test/x"}`)
	if eng.LoginOrigin("evil.test") != "" {
		t.Fatal("foreign host accepted as origin")
	}
}
