// Package tgbot is a small Telegram Bot API client for the public restockd bot: one bot serves many users.
//
//   - Updates are read with long polling (getUpdates) and handed to a Handler (commands, button presses).
//   - Messages go through a send queue drained by a few workers under Telegram's limits: a global token
//     bucket (about 25 messages per second, below the documented 30) and at most one message per second
//     per chat. A 429 pauses all sending for retry_after; a 403 (the user stopped or blocked the bot) is
//     reported through Handler.Blocked and the message is dropped.
//
// The queue is bounded; when it is full Send returns false instead of blocking the caller (the poller).
package tgbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiBase        = "https://api.telegram.org"
	pollTimeout    = 50 // seconds, getUpdates long poll
	globalRate     = 25 // messages per second
	perChatGap     = time.Second
	queueSize      = 20000
	sendWorkers    = 4
	maxSendRetries = 3
)

// Button is an inline keyboard button: URL opens a link, Data is sent back as a callback query.
type Button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Data string `json:"callback_data,omitempty"`
}

// Message is one outgoing text message (HTML parse mode).
type Message struct {
	ChatID  int64
	Text    string
	Buttons [][]Button
	// EditID edits that message instead of sending a new one (button answers).
	EditID int64
}

// User is the sender of an update.
type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	IsBot     bool   `json:"is_bot"`
}

// DisplayName "First Last".
func (u User) DisplayName() string {
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

// Handler reacts to bot updates.
type Handler interface {
	// Command is a private-chat text message; command is e.g. "/start" and arg the rest of the text.
	Command(ctx context.Context, from User, chatID int64, command, arg string)
	// Message is any other private-chat message (text, or media with an optional caption).
	Message(ctx context.Context, from User, chatID, messageID int64, text string, hasMedia bool)
	// Callback is an inline button press; the returned text is shown as a toast (may be empty).
	Callback(ctx context.Context, from User, chatID, messageID int64, data string) string
	// Blocked is called when sending to chatID fails with 403 (user stopped the bot).
	Blocked(chatID int64)
}

// Bot is the client. Zero value is not usable; use New.
type Bot struct {
	base    string
	token   string
	http    *http.Client
	log     *slog.Logger
	queue   chan Message
	limiter *limiter

	mu       sync.Mutex
	lastChat map[int64]time.Time
	username string
}

// New creates a bot client. httpClient may be nil.
func New(token string, httpClient *http.Client, log *slog.Logger) *Bot {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: (pollTimeout + 15) * time.Second}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Bot{base: apiBase, token: token, http: httpClient, log: log.With("component", "tgbot"), queue: make(chan Message, queueSize), limiter: newLimiter(globalRate), lastChat: map[int64]time.Time{}}
}

// SetBaseURL points the client at another Bot API server (tests, local bot API).
func (b *Bot) SetBaseURL(base string) { b.base = strings.TrimRight(base, "/") }

// Username is the bot's @username (without @) after Me succeeded.
func (b *Bot) Username() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.username
}

// APIError is a Bot API error response.
type APIError struct {
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %d: %s", e.Code, e.Description)
}

func (b *Bot) call(ctx context.Context, method string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base+"/bot"+b.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return redactToken(err, b.token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		return redactToken(err, b.token)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("telegram %s: http %d", method, resp.StatusCode)
	}
	if !envelope.OK {
		return &APIError{Code: envelope.ErrorCode, Description: envelope.Description, RetryAfter: envelope.Parameters.RetryAfter}
	}
	if out != nil {
		return json.Unmarshal(envelope.Result, out)
	}
	return nil
}

// redactToken keeps the bot token out of error messages (url.Error includes the request URL).
func redactToken(err error, token string) error {
	if token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "<token>"))
}

// Me checks the token and remembers the bot username.
func (b *Bot) Me(ctx context.Context) (User, error) {
	var me User
	if err := b.call(ctx, "getMe", map[string]any{}, &me); err != nil {
		return me, err
	}
	b.mu.Lock()
	b.username = me.Username
	b.mu.Unlock()
	return me, nil
}

// Send queues a message; false when the queue is full (the message is dropped).
func (b *Bot) Send(message Message) bool {
	select {
	case b.queue <- message:
		return true
	default:
		b.log.Warn("send queue full, message dropped", "chat", message.ChatID)
		return false
	}
}

// Forward forwards a message (e.g. user feedback with screenshots) to another chat, synchronously.
func (b *Bot) Forward(ctx context.Context, toChat, fromChat, messageID int64) error {
	if err := b.limiter.wait(ctx); err != nil {
		return err
	}
	return b.call(ctx, "forwardMessage", map[string]any{"chat_id": toChat, "from_chat_id": fromChat, "message_id": messageID}, nil)
}

// Command is one entry of the bot's command menu.
type Command struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// SetCommands sets the command menu shown in Telegram's input field.
func (b *Bot) SetCommands(ctx context.Context, commands []Command) error {
	return b.call(ctx, "setMyCommands", map[string]any{"commands": commands}, nil)
}

// QueueLen is the number of queued messages.
func (b *Bot) QueueLen() int { return len(b.queue) }

// SendNow sends synchronously (still rate limited), for replies whose result matters.
func (b *Bot) SendNow(ctx context.Context, message Message) error {
	return b.deliver(ctx, message)
}

// Run polls updates and drains the send queue until ctx ends.
func (b *Bot) Run(ctx context.Context, handler Handler) {
	var wg sync.WaitGroup
	for range sendWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.sendLoop(ctx, handler)
		}()
	}
	b.pollLoop(ctx, handler)
	wg.Wait()
}

func (b *Bot) sendLoop(ctx context.Context, handler Handler) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-b.queue:
			err := b.deliver(ctx, message)
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Code == http.StatusForbidden {
				handler.Blocked(message.ChatID)
				continue
			}
			if err != nil && ctx.Err() == nil {
				b.log.Warn("send failed", "chat", message.ChatID, "err", err)
			}
		}
	}
}

// deliver sends one message with rate limiting and 429 / transient retries.
func (b *Bot) deliver(ctx context.Context, message Message) error {
	var err error
	for attempt := range maxSendRetries {
		if err = b.waitChat(ctx, message.ChatID); err != nil {
			return err
		}
		if err = b.limiter.wait(ctx); err != nil {
			return err
		}
		err = b.sendOnce(ctx, message)
		var apiErr *APIError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests:
			pause := time.Duration(max(apiErr.RetryAfter, 1)) * time.Second
			b.limiter.pause(pause)
			continue
		case errors.As(err, &apiErr):
			return err // 400 / 403: retrying will not help
		default:
			if attempt < maxSendRetries-1 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(attempt+1) * time.Second):
				}
			}
		}
	}
	return err
}

func (b *Bot) sendOnce(ctx context.Context, message Message) error {
	payload := map[string]any{"chat_id": message.ChatID, "text": message.Text, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}}
	if len(message.Buttons) > 0 {
		payload["reply_markup"] = map[string]any{"inline_keyboard": message.Buttons}
	}
	if message.EditID != 0 {
		payload["message_id"] = message.EditID
		delete(payload, "link_preview_options")
		err := b.call(ctx, "editMessageText", payload, nil)
		var apiErr *APIError
		if errors.As(err, &apiErr) && strings.Contains(apiErr.Description, "message is not modified") {
			return nil
		}
		return err
	}
	return b.call(ctx, "sendMessage", payload, nil)
}

// waitChat keeps at least perChatGap between messages to the same chat.
func (b *Bot) waitChat(ctx context.Context, chatID int64) error {
	for {
		b.mu.Lock()
		now := time.Now()
		next := b.lastChat[chatID].Add(perChatGap)
		if !now.Before(next) {
			b.lastChat[chatID] = now
			if len(b.lastChat) > 50000 { // forget idle chats
				for id, at := range b.lastChat {
					if now.Sub(at) > time.Minute {
						delete(b.lastChat, id)
					}
				}
			}
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(next.Sub(now)):
		}
	}
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64           `json:"message_id"`
		From      User            `json:"from"`
		Text      string          `json:"text"`
		Caption   string          `json:"caption"`
		Photo     json.RawMessage `json:"photo"`
		Document  json.RawMessage `json:"document"`
		Video     json.RawMessage `json:"video"`
		Chat      struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
	CallbackQuery *struct {
		ID      string `json:"id"`
		From    User   `json:"from"`
		Data    string `json:"data"`
		Message *struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

func (b *Bot) pollLoop(ctx context.Context, handler Handler) {
	var offset int64
	backoff := time.Second
	for ctx.Err() == nil {
		var updates []update
		err := b.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": pollTimeout, "allowed_updates": []string{"message", "callback_query"}}, &updates)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log.Warn("getUpdates failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		for _, u := range updates {
			offset = u.UpdateID + 1
			b.dispatch(ctx, handler, u)
		}
	}
}

func (b *Bot) dispatch(ctx context.Context, handler Handler, u update) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("update handler panic", "panic", r)
		}
	}()
	switch {
	case u.Message != nil:
		m := u.Message
		if m.Chat.Type != "private" || m.From.IsBot {
			return
		}
		if !strings.HasPrefix(m.Text, "/") {
			hasMedia := len(m.Photo) > 0 || len(m.Document) > 0 || len(m.Video) > 0
			text := m.Text
			if text == "" {
				text = m.Caption
			}
			if text != "" || hasMedia {
				handler.Message(ctx, m.From, m.Chat.ID, m.MessageID, text, hasMedia)
			}
			return
		}
		fields := strings.Fields(m.Text)
		command := strings.ToLower(fields[0])
		if at := strings.IndexByte(command, '@'); at > 0 {
			command = command[:at]
		}
		// arg: everything after the command ("/search 洛杉矶 家宽" -> "洛杉矶 家宽")
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), fields[0]))
		handler.Command(ctx, m.From, m.Chat.ID, command, arg)
	case u.CallbackQuery != nil:
		q := u.CallbackQuery
		var chatID, messageID int64
		if q.Message != nil {
			chatID, messageID = q.Message.Chat.ID, q.Message.MessageID
		}
		toast := handler.Callback(ctx, q.From, chatID, messageID, q.Data)
		payload := map[string]any{"callback_query_id": q.ID}
		if toast != "" {
			payload["text"] = toast
		}
		if err := b.call(ctx, "answerCallbackQuery", payload, nil); err != nil {
			b.log.Debug("answerCallbackQuery", "err", err)
		}
	}
}

// limiter is a token bucket with a pause (after 429).
type limiter struct {
	mu       sync.Mutex
	rate     float64
	tokens   float64
	last     time.Time
	pauseEnd time.Time
}

func newLimiter(perSecond int) *limiter {
	return &limiter{rate: float64(perSecond), tokens: float64(perSecond), last: time.Now()}
}

func (l *limiter) pause(d time.Duration) {
	l.mu.Lock()
	if end := time.Now().Add(d); end.After(l.pauseEnd) {
		l.pauseEnd = end
	}
	l.mu.Unlock()
}

func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := time.Now()
		var delay time.Duration
		if now.Before(l.pauseEnd) {
			delay = l.pauseEnd.Sub(now)
		} else {
			l.tokens = min(l.rate, l.tokens+now.Sub(l.last).Seconds()*l.rate)
			l.last = now
			if l.tokens >= 1 {
				l.tokens--
				l.mu.Unlock()
				return nil
			}
			delay = time.Duration((1 - l.tokens) / l.rate * float64(time.Second))
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// EscapeHTML escapes text for parse_mode HTML.
func EscapeHTML(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}

// FormatID is a helper for callback data.
func FormatID(id int64) string { return strconv.FormatInt(id, 10) }
