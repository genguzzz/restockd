package tgbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu       sync.Mutex
	sent     []map[string]any
	blocked  []int64
	commands []string
	answered int
	updates  []string
}

func (r *recorder) Command(_ context.Context, from User, chatID int64, command, arg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, command+" "+arg)
}
func (r *recorder) Callback(_ context.Context, from User, chatID, messageID int64, data string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, "cb "+data)
	return "ok"
}
func (r *recorder) Message(_ context.Context, from User, chatID, messageID int64, text string, hasMedia bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, "msg "+text)
}
func (r *recorder) Blocked(chatID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = append(r.blocked, chatID)
}

func TestBotDeliversAndHandlesUpdates(t *testing.T) {
	rec := &recorder{}
	var once sync.Once
	var calls429 int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		switch method {
		case "getMe":
			w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"test_bot","is_bot":true}}`))
		case "getUpdates":
			sent := false
			once.Do(func() {
				sent = true
				w.Write([]byte(`{"ok":true,"result":[
{"update_id":5,"message":{"message_id":1,"from":{"id":42,"first_name":"A"},"chat":{"id":42,"type":"private"},"text":"/start login_abc"}},
{"update_id":6,"message":{"message_id":2,"from":{"id":43},"chat":{"id":-100,"type":"group"},"text":"/start"}},
{"update_id":7,"callback_query":{"id":"q","from":{"id":42},"data":"unsub:9","message":{"message_id":3,"chat":{"id":42}}}}]}`))
			})
			if !sent {
				time.Sleep(50 * time.Millisecond)
				w.Write([]byte(`{"ok":true,"result":[]}`))
			}
		case "answerCallbackQuery":
			rec.mu.Lock()
			rec.answered++
			rec.mu.Unlock()
			w.Write([]byte(`{"ok":true,"result":true}`))
		case "sendMessage":
			chat := int64(body["chat_id"].(float64))
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if chat == 7 && calls429 == 0 {
				calls429++
				w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`))
				return
			}
			if chat == 403 {
				w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`))
				return
			}
			rec.sent = append(rec.sent, body)
			w.Write([]byte(`{"ok":true,"result":{}}`))
		}
	}))
	defer server.Close()
	bot := New("TOKEN", server.Client(), nil)
	bot.SetBaseURL(server.URL)
	if me, err := bot.Me(context.Background()); err != nil || bot.Username() != "test_bot" || me.ID != 1 {
		t.Fatalf("getMe: %v %v", me, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { bot.Run(ctx, rec); close(done) }()
	bot.Send(Message{ChatID: 7, Text: "retry after 429"})
	bot.Send(Message{ChatID: 403, Text: "blocked"})
	bot.Send(Message{ChatID: 8, Text: "<b>hi</b>", Buttons: [][]Button{{{Text: "go", URL: "https://x"}}}})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		ready := len(rec.sent) == 2 && len(rec.blocked) == 1 && rec.answered == 1
		rec.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.sent) != 2 || len(rec.blocked) != 1 || rec.blocked[0] != 403 {
		t.Fatalf("sent %d, blocked %v", len(rec.sent), rec.blocked)
	}
	if strings.Join(rec.commands, "|") != "/start login_abc|cb unsub:9" {
		t.Fatalf("group messages must be ignored, got %v", rec.commands)
	}
}

func TestLimiterAndPerChatGap(t *testing.T) {
	bot := New("T", nil, nil)
	start := time.Now()
	for range 3 {
		if err := bot.waitChat(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed < 2*perChatGap-50*time.Millisecond {
		t.Fatalf("same chat must be spaced %v apart, 3 sends took %v", perChatGap, elapsed)
	}
	l := newLimiter(10)
	start = time.Now()
	for range 15 {
		_ = l.wait(context.Background())
	}
	if elapsed := time.Since(start); elapsed < 400*time.Millisecond {
		t.Fatalf("burst above the bucket must wait, took %v", elapsed)
	}
}

func TestRedactToken(t *testing.T) {
	err := redactToken(errStr("Post \"https://api.telegram.org/botSECRET/getMe\": dial error"), "SECRET")
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatal(err)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }
