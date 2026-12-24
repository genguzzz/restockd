// Package notify 通知抽象：Telegram、SMTP 邮件与 Bark（iOS 推送），统一由 Hub 按设置分发。
package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/genguzzz/restockd/internal/domain"
)

// QRCode 随通知附带的支付二维码图片与说明。
type QRCode struct {
	Kind     domain.PayQRKind
	Label    string
	Content  string
	DeepLink string
	Note     string
	Native   bool
	PNG      []byte
}

// Message 一条通知。
type Message struct {
	Title string
	Body  string
	URL   string
	// Event 事件类型，用于按设置过滤（restock / order / challenge ...）。
	Event string
	// QRs 可选支付二维码图片列表（Telegram 发图/相册、Email 内嵌图片）。
	QRs []QRCode
	// Links 付款链接以外的附加链接（如账号管理页）。
	Links []Link
}

// Link 通知里的附加链接。
type Link struct {
	Label string
	URL   string
}

// telegramLinks 附加链接，每行一个。
func telegramLinks(links []Link) string {
	var lines []string
	for _, link := range links {
		if isHTTPURL(link.URL) {
			lines = append(lines, `<a href="`+html.EscapeString(link.URL)+`">`+html.EscapeString(link.Label)+`</a>`)
		}
	}
	return strings.Join(lines, "\n")
}

// plainLinks 纯文本通道的附加链接。
func plainLinks(links []Link) string {
	var b strings.Builder
	for _, link := range links {
		if isHTTPURL(link.URL) {
			b.WriteString("\n" + link.Label + ": " + link.URL)
		}
	}
	return b.String()
}

// Notifier 统一通知接口。
type Notifier interface {
	Name() string
	Send(ctx context.Context, message Message) error
}

// defaultClient Telegram / Bark 共用的 HTTP 客户端。
var defaultClient = &http.Client{Timeout: 15 * time.Second}

// TelegramConfig Telegram Bot 配置。
type TelegramConfig struct {
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"bot_token"`
	ChatID   string `json:"chat_id"`
	// APIBase 可替换为自建反代，默认 https://api.telegram.org。
	APIBase string `json:"api_base"`
}

func (c TelegramConfig) ready() bool { return c.BotToken != "" && c.ChatID != "" }

// EmailConfig SMTP 配置。端口 465 走隐式 TLS；其余端口服务器支持即升级 STARTTLS，
// StartTLS=true 表示必须加密，服务器不支持时拒绝发送。
type EmailConfig struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	From     string `json:"from"`
	To       string `json:"to"`
	StartTLS bool   `json:"starttls"`
}

func (c EmailConfig) ready() bool { return c.Host != "" && c.From != "" && len(c.recipients()) > 0 }

func (c EmailConfig) recipients() []string { return splitList(c.To) }

// BarkConfig Bark（https://github.com/Finb/bark-server）iOS 推送配置。
// DeviceURLs 为设备地址 https://<server>/<device key>，多个用逗号或换行分隔；含设备 key，属于密钥。
type BarkConfig struct {
	Enabled    bool   `json:"enabled"`
	DeviceURLs string `json:"device_urls"`
	// Group 通知分组（iOS 通知中心按组折叠），默认 restockd。
	Group string `json:"group"`
	// Sound 铃声名（Bark App 内置铃声），空为系统默认。
	Sound string `json:"sound"`
	// Icon 通知图标 URL（iOS 15+），可空。
	Icon string `json:"icon"`
}

func (c BarkConfig) ready() bool { return len(c.Targets()) > 0 }

// Targets 解析设备地址列表，忽略非 http(s) 项。
func (c BarkConfig) Targets() []string {
	var targets []string
	for _, item := range splitList(c.DeviceURLs) {
		item = strings.TrimRight(item, "/")
		if strings.HasPrefix(item, "https://") || strings.HasPrefix(item, "http://") {
			targets = append(targets, item)
		}
	}
	return targets
}

// splitList 与 provider.SplitList 同一语义：逗号、分号、空白（含换行）分隔。notify 不依赖 provider，故单独保留。
func splitList(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || unicode.IsSpace(r) })
}

// postJSON POST JSON 并读取响应（最多 4 KiB）；secret 非空时从所有错误里抹掉（URL 里的 bot token / 设备 key）。
func postJSON(ctx context.Context, client *http.Client, target string, payload []byte, secret string) (int, []byte, error) {
	redact := func(err error) error {
		if secret == "" {
			return err
		}
		return errors.New(strings.ReplaceAll(err.Error(), secret, "***"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, redact(err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, redact(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, body, nil
}

// barkTimeSensitive 需要立即处理的事件用 timeSensitive（可突破专注模式），其余为普通推送。
var barkTimeSensitive = map[domain.EventType]bool{domain.EventRestock: true, domain.EventOrder: true, domain.EventChallenge: true, domain.EventAccount: true, domain.EventPollError: true}

// Bark iOS 推送（也会同步到配对的 Apple Watch）。
type Bark struct {
	Config BarkConfig
	Client *http.Client
}

type barkPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Group string `json:"group,omitempty"`
	URL   string `json:"url,omitempty"`
	Level string `json:"level,omitempty"`
	Sound string `json:"sound,omitempty"`
	Icon  string `json:"icon,omitempty"`
}

// Name 实现 Notifier。
func (b *Bark) Name() string { return "bark" }

// Send 实现 Notifier：向每个设备 POST JSON，任一失败返回错误（错误里隐去设备 key）。
func (b *Bark) Send(ctx context.Context, message Message) error {
	targets := b.Config.Targets()
	if len(targets) == 0 {
		return errors.New("bark: no device url")
	}
	payload := barkPayload{Title: message.Title, Body: message.Body + plainLinks(message.Links), Group: b.Config.Group, URL: message.URL, Level: "active", Sound: b.Config.Sound, Icon: b.Config.Icon}
	if payload.Group == "" {
		payload.Group = "restockd"
	}
	if payload.Body == "" {
		payload.Body = message.Title
	}
	if barkTimeSensitive[domain.EventType(message.Event)] {
		payload.Level = "timeSensitive"
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var failures []string
	for _, target := range targets {
		if err := b.send(ctx, target, raw); err != nil {
			failures = append(failures, maskBarkURL(target)+": "+err.Error())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("bark: %s", strings.Join(failures, "; "))
	}
	return nil
}

func (b *Bark) send(ctx context.Context, target string, raw []byte) error {
	status, body, err := postJSON(ctx, b.Client, target, raw, target)
	if err != nil {
		return err
	}
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &result); err != nil || status != http.StatusOK || result.Code != http.StatusOK {
		return fmt.Errorf("http %d %s", status, strings.TrimSpace(result.Message))
	}
	return nil
}

// maskBarkURL 只保留协议与主机：https://bark.example.com/…（路径里的设备 key 及其后的段一律隐去）。
func maskBarkURL(target string) string {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" {
		return "bark"
	}
	return parsed.Scheme + "://" + parsed.Host + "/…"
}

// Telegram Bot 通知。
type Telegram struct {
	Config TelegramConfig
	Client *http.Client
}

// Name 实现 Notifier。
func (t *Telegram) Name() string { return "telegram" }

// Send 实现 Notifier：有支付二维码图片时发送单图（sendPhoto）或相册（sendMediaGroup），失败自动回退纯文本。
func (t *Telegram) Send(ctx context.Context, message Message) error {
	base := strings.TrimRight(t.Config.APIBase, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	photos := usableQRs(message.QRs)
	if len(photos) == 1 {
		if err := t.sendPhoto(ctx, base, message, photos[0]); err == nil {
			return nil
		} else {
			slog.Warn("telegram sendPhoto failed, falling back to text", "err", err)
		}
		return t.sendTextFallback(ctx, base, message)
	}
	if len(photos) > 1 {
		if err := t.sendMediaGroup(ctx, base, message, photos); err == nil {
			return nil
		} else {
			slog.Warn("telegram sendMediaGroup failed, falling back to text", "err", err)
		}
		return t.sendTextFallback(ctx, base, message)
	}
	return t.sendText(ctx, base, message)
}

func (t *Telegram) sendTextFallback(ctx context.Context, base string, message Message) error {
	// 发图耗时可能已接近原 ctx 截止时间；若剩余不足 5s 则分配独立 10s 兜底上下文确保文本通知送达。
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 5*time.Second {
		fbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return t.sendText(fbCtx, base, message)
	}
	return t.sendText(ctx, base, message)
}

func (t *Telegram) sendText(ctx context.Context, base string, message Message) error {
	text := formatTelegramText(message)
	payload, err := json.Marshal(map[string]any{"chat_id": t.Config.ChatID, "text": text, "parse_mode": "HTML", "disable_web_page_preview": true})
	if err != nil {
		return err
	}
	status, body, err := postJSON(ctx, t.Client, base+"/bot"+t.Config.BotToken+"/sendMessage", payload, t.Config.BotToken)
	if err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("telegram: http %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (t *Telegram) sendPhoto(ctx context.Context, base string, message Message, qr QRCode) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("chat_id", t.Config.ChatID)
	_ = writer.WriteField("parse_mode", "HTML")
	caption := formatTelegramCaption(message, qr)
	_ = writer.WriteField("caption", caption)
	if markup := telegramButtons(message); markup != "" {
		_ = writer.WriteField("reply_markup", markup)
	}
	part, err := writer.CreateFormFile("photo", "qrcode.png")
	if err != nil {
		return err
	}
	if _, err := part.Write(qr.PNG); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	status, respBody, err := postMultipart(ctx, t.Client, base+"/bot"+t.Config.BotToken+"/sendPhoto", writer.FormDataContentType(), body.Bytes(), t.Config.BotToken)
	if err != nil {
		return fmt.Errorf("telegram sendPhoto: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("telegram sendPhoto: http %d: %s", status, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (t *Telegram) sendMediaGroup(ctx context.Context, base string, message Message, photos []QRCode) error {
	if len(photos) > 10 {
		photos = photos[:10]
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("chat_id", t.Config.ChatID)
	media := make([]map[string]any, 0, len(photos))
	for i, qr := range photos {
		field := fmt.Sprintf("qr%d", i)
		part, err := writer.CreateFormFile(field, fmt.Sprintf("qrcode-%d.png", i))
		if err != nil {
			return err
		}
		if _, err := part.Write(qr.PNG); err != nil {
			return err
		}
		item := map[string]any{
			"type":       "photo",
			"media":      "attach://" + field,
			"parse_mode": "HTML",
		}
		// 只给第一张写说明：相册里有两张以上带 caption 时，Telegram 聊天界面一条都不显示，
		// 用户就分不清哪张是支付宝、哪张是微信。
		if i == 0 {
			item["caption"] = formatTelegramCaption(message, photos...)
		}
		media = append(media, item)
	}
	mediaJSON, err := json.Marshal(media)
	if err != nil {
		return err
	}
	_ = writer.WriteField("media", string(mediaJSON))
	if err := writer.Close(); err != nil {
		return err
	}
	status, respBody, err := postMultipart(ctx, t.Client, base+"/bot"+t.Config.BotToken+"/sendMediaGroup", writer.FormDataContentType(), body.Bytes(), t.Config.BotToken)
	if err != nil {
		return fmt.Errorf("telegram sendMediaGroup: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("telegram sendMediaGroup: http %d: %s", status, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func postMultipart(ctx context.Context, client *http.Client, target, contentType string, payload []byte, secret string) (int, []byte, error) {
	redact := func(err error) error {
		if secret == "" {
			return err
		}
		return errors.New(strings.ReplaceAll(err.Error(), secret, "***"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, redact(err)
	}
	req.Header.Set("Content-Type", contentType)
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, redact(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, body, nil
}

func formatTelegramText(message Message) string {
	text := "<b>" + html.EscapeString(message.Title) + "</b>"
	if message.Body != "" {
		text += "\n" + html.EscapeString(message.Body)
	}
	if message.URL != "" {
		text += "\n" + html.EscapeString(message.URL)
	}
	if links := telegramLinks(message.Links); links != "" {
		text += "\n" + links
	}
	return text
}

func formatTelegramQRLine(qr QRCode) string {
	line := "<b>" + html.EscapeString(qr.Label) + "</b>"
	if qr.Note != "" {
		line += " · " + html.EscapeString(qr.Note)
	}
	return line
}

// formatTelegramCaption 图片说明；多张图时按相册顺序逐张标注「第 N 张」。
func formatTelegramCaption(message Message, qrs ...QRCode) string {
	titleLine := "<b>" + html.EscapeString(message.Title) + "</b>"
	qrLines := make([]string, 0, len(qrs))
	for i, qr := range qrs {
		line := formatTelegramQRLine(qr)
		if len(qrs) > 1 {
			line = fmt.Sprintf("第 %d 张：%s", i+1, line)
		}
		qrLines = append(qrLines, line)
	}
	qrLine := strings.Join(qrLines, "\n")
	linkLine := ""
	if isHTTPURL(message.URL) {
		linkLine = `<a href="` + html.EscapeString(message.URL) + `">打开付款链接</a>`
	}
	build := func(body string) string {
		parts := []string{titleLine}
		if body != "" {
			parts = append(parts, html.EscapeString(body))
		}
		parts = append(parts, qrLine)
		if linkLine != "" {
			parts = append(parts, linkLine)
		}
		if links := telegramLinks(message.Links); links != "" {
			parts = append(parts, links)
		}
		return strings.Join(parts, "\n")
	}
	// Telegram 的 1024 上限按解析后的可见文字算（UTF-16 码元），标签和链接地址不计。
	// 超长时只裁正文和标题，始终保留二维码标注与付款链接，否则分不清哪张是支付宝、哪张是微信。
	if room := maxCaptionUnits - telegramVisibleLen(build(message.Body)); room < 0 {
		keep := max(0, utf16Len(message.Body)+room-1)
		if keep == 0 {
			titleLine = "<b>" + html.EscapeString(truncateUTF16(message.Title, 200)) + "</b>"
			return build("")
		}
		return build(truncateUTF16(message.Body, keep))
	}
	return build(message.Body)
}

const maxCaptionUnits = 1000

var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

// telegramVisibleLen 去掉标签并还原实体后的长度；传入的文字都已转义，尖括号只会来自标签。
func telegramVisibleLen(s string) int {
	return utf16Len(html.UnescapeString(htmlTagPattern.ReplaceAllString(s, "")))
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func truncateUTF16(s string, maxUnits int) string {
	units := 0
	var b strings.Builder
	for _, r := range s {
		n := 1
		if r > 0xFFFF {
			n = 2
		}
		if units+n > maxUnits {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		units += n
	}
	return b.String()
}

// telegramButtons 付款链接和附加链接的按钮。Telegram InlineKeyboardButton.url 仅支持 http(s)/tg 协议，绝不放入 alipays:// 以免 API 报 400。
func telegramButtons(message Message) string {
	var rows [][]map[string]string
	for _, link := range append([]Link{{Label: "打开付款链接", URL: message.URL}}, message.Links...) {
		if isHTTPURL(link.URL) {
			rows = append(rows, []map[string]string{{"text": link.Label, "url": link.URL}})
		}
	}
	if len(rows) == 0 {
		return ""
	}
	raw, err := json.Marshal(map[string]any{"inline_keyboard": rows})
	if err != nil {
		return ""
	}
	return string(raw)
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func usableQRs(qrs []QRCode) []QRCode {
	var out []QRCode
	for _, qr := range qrs {
		if len(qr.PNG) > 0 {
			out = append(out, qr)
		}
	}
	return out
}

// Email SMTP 通知。
type Email struct {
	Config EmailConfig
}

// Name 实现 Notifier。
func (e *Email) Name() string { return "email" }

// Send 实现 Notifier。
func (e *Email) Send(ctx context.Context, message Message) error {
	cfg := e.Config
	if !cfg.ready() {
		return errors.New("email: host, from and to are required")
	}
	recipients := cfg.recipients()
	port := cfg.Port
	if port == 0 {
		port = 587
	}
	address := net.JoinHostPort(cfg.Host, strconv.Itoa(port))
	tlsConfig := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if port == 465 {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return fmt.Errorf("email: dial: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("email: %w", err)
	}
	defer client.Close()
	if port != 465 {
		// 服务器支持就加密：smtp.PlainAuth 拒绝在明文连接上向非本机发送密码。
		if offered, _ := client.Extension("STARTTLS"); offered {
			if err := client.StartTLS(tlsConfig); err != nil {
				return fmt.Errorf("email: starttls: %w", err)
			}
		} else if cfg.StartTLS {
			return errors.New("email: server does not offer STARTTLS")
		}
	}
	if cfg.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return fmt.Errorf("email: auth: %w", err)
		}
	}
	if err := client.Mail(cfg.From); err != nil {
		return fmt.Errorf("email: mail from: %w", err)
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return fmt.Errorf("email: rcpt %s: %w", recipient, err)
		}
	}
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("email: data: %w", err)
	}
	if _, err := writer.Write(BuildMIME(cfg.From, recipients, message)); err != nil {
		return fmt.Errorf("email: write: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("email: close: %w", err)
	}
	return client.Quit()
}

// BuildMIME 生成邮件正文：无二维码时为纯文本；含二维码 PNG 时生成 multipart/alternative + multipart/related 内嵌图片。
func BuildMIME(from string, to []string, message Message) []byte {
	photos := usableQRs(message.QRs)
	if len(photos) == 0 {
		return buildPlainMIME(from, to, message)
	}
	return buildHTMLWithQRMIME(from, to, message, photos)
}

func sanitizeHeaderValue(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(v))
}

func normalizeCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}

func randomBoundary(prefix string) string {
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	return prefix + "-" + hex.EncodeToString(buf)
}

func buildPlainMIME(from string, to []string, message Message) []byte {
	var buf bytes.Buffer
	body := message.Body
	if message.URL != "" {
		body += "\n\n" + message.URL
	}
	body += plainLinks(message.Links)
	cleanTo := make([]string, 0, len(to))
	for _, r := range to {
		cleanTo = append(cleanTo, sanitizeHeaderValue(r))
	}
	fmt.Fprintf(&buf, "From: %s\r\n", sanitizeHeaderValue(from))
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(cleanTo, ", "))
	fmt.Fprintf(&buf, "Subject: =?UTF-8?B?%s?=\r\n", base64.StdEncoding.EncodeToString([]byte(message.Title)))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	buf.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	buf.WriteString(normalizeCRLF(body))
	buf.WriteString("\r\n")
	return buf.Bytes()
}

func buildHTMLWithQRMIME(from string, to []string, message Message, photos []QRCode) []byte {
	altBoundary := randomBoundary("restockd-alt")
	relBoundary := randomBoundary("restockd-rel")

	cleanTo := make([]string, 0, len(to))
	for _, r := range to {
		cleanTo = append(cleanTo, sanitizeHeaderValue(r))
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", sanitizeHeaderValue(from))
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(cleanTo, ", "))
	fmt.Fprintf(&buf, "Subject: =?UTF-8?B?%s?=\r\n", base64.StdEncoding.EncodeToString([]byte(message.Title)))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	buf.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", altBoundary)

	// 1. 纯文本回退部分
	plain := message.Body
	if message.URL != "" {
		plain += "\n\n付款链接: " + message.URL
	}
	plain += plainLinks(message.Links)
	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	// 正文用 base64：HTML 是很长的单行，8bit 会超过 SMTP 每行 998 字节的上限。
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	writeWrappedBase64(&buf, []byte(normalizeCRLF(plain)))

	// 2. HTML + CID 内嵌二维码部分
	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	fmt.Fprintf(&buf, "Content-Type: multipart/related; boundary=%q\r\n\r\n", relBoundary)

	fmt.Fprintf(&buf, "--%s\r\n", relBoundary)
	buf.WriteString("Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	writeWrappedBase64(&buf, []byte(buildEmailHTML(message, photos)))

	for i, qr := range photos {
		cid := fmt.Sprintf("payqr-%d@restockd", i)
		fmt.Fprintf(&buf, "--%s\r\n", relBoundary)
		fmt.Fprintf(&buf, "Content-Type: image/png; name=\"payqr-%d.png\"\r\n", i)
		buf.WriteString("Content-Transfer-Encoding: base64\r\n")
		fmt.Fprintf(&buf, "Content-ID: <%s>\r\n", cid)
		fmt.Fprintf(&buf, "Content-Disposition: inline; filename=\"payqr-%d.png\"\r\n\r\n", i)
		writeWrappedBase64(&buf, qr.PNG)
	}

	fmt.Fprintf(&buf, "--%s--\r\n", relBoundary)
	fmt.Fprintf(&buf, "--%s--\r\n", altBoundary)
	return buf.Bytes()
}

func buildEmailHTML(message Message, photos []QRCode) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;color:#1f2937;line-height:1.6;margin:0;padding:16px;background:#f8fafc">`)
	b.WriteString(`<div style="max-width:560px;margin:0 auto;background:#ffffff;border:1px solid #e5e7eb;border-radius:12px;padding:20px">`)
	b.WriteString(`<h2 style="margin:0 0 12px;font-size:18px;color:#111827">` + html.EscapeString(message.Title) + `</h2>`)
	if message.Body != "" {
		b.WriteString(`<div style="white-space:pre-line;font-size:14px;color:#374151;margin-bottom:16px">` + html.EscapeString(message.Body) + `</div>`)
	}
	for i, qr := range photos {
		cid := fmt.Sprintf("payqr-%d@restockd", i)
		badge := "网页链接码"
		badgeBg := "#eff6ff"
		badgeColor := "#1d4ed8"
		if qr.Native {
			badge = "原生扫码直付"
			badgeBg = "#ecfdf5"
			badgeColor = "#047857"
		}
		b.WriteString(`<div style="border:1px solid #e5e7eb;border-radius:10px;padding:14px;margin-bottom:12px;text-align:center;background:#fafafa">`)
		b.WriteString(`<div style="margin-bottom:8px;font-size:15px;font-weight:600">` + html.EscapeString(qr.Label) + ` <span style="display:inline-block;padding:2px 8px;border-radius:999px;font-size:11px;font-weight:500;background:` + badgeBg + `;color:` + badgeColor + `">` + badge + `</span></div>`)
		b.WriteString(`<img src="cid:` + cid + `" alt="` + html.EscapeString(qr.Label) + `" width="240" height="240" style="display:block;margin:8px auto;border:1px solid #e5e7eb;border-radius:8px;background:#ffffff" />`)
		if qr.Note != "" {
			b.WriteString(`<div style="font-size:12px;color:#6b7280;margin-top:6px">` + html.EscapeString(qr.Note) + `</div>`)
		}
		b.WriteString(`</div>`)
	}
	if isHTTPURL(message.URL) {
		b.WriteString(`<div style="text-align:center;margin-top:16px"><a href="` + html.EscapeString(message.URL) + `" style="display:inline-block;padding:10px 20px;border-radius:8px;background:#18a058;color:#ffffff;text-decoration:none;font-size:14px;font-weight:600">打开付款链接</a></div>`)
	}
	for _, link := range message.Links {
		if isHTTPURL(link.URL) {
			b.WriteString(`<div style="text-align:center;margin-top:12px;font-size:14px"><a href="` + html.EscapeString(link.URL) + `">` + html.EscapeString(link.Label) + `</a></div>`)
		}
	}
	b.WriteString(`</div></body></html>`)
	return b.String()
}

func writeWrappedBase64(buf *bytes.Buffer, raw []byte) {
	enc := base64.StdEncoding.EncodeToString(raw)
	for len(enc) > 76 {
		buf.WriteString(enc[:76])
		buf.WriteString("\r\n")
		enc = enc[76:]
	}
	if len(enc) > 0 {
		buf.WriteString(enc)
		buf.WriteString("\r\n")
	}
}

// Settings Hub 的整体配置。
type Settings struct {
	Telegram TelegramConfig
	Email    EmailConfig
	Bark     BarkConfig
	Events   []string
}

// 通道状态（Hub.Channels）。
const (
	ChannelOK            = "ok"
	ChannelDisabled      = "disabled"
	ChannelNotConfigured = "not_configured"
)

// Hub 按设置分发通知；设置可热更新。
type Hub struct {
	mu        sync.RWMutex
	notifiers []Notifier
	events    map[string]bool
	channels  map[string]string
}

// NewHub 创建空 Hub。
func NewHub() *Hub {
	return &Hub{events: map[string]bool{}, channels: map[string]string{}}
}

// Apply 按设置重建通知器列表：启用且配置完整的通道才会发送。
func (h *Hub) Apply(settings Settings) {
	var notifiers []Notifier
	channels := map[string]string{}
	add := func(enabled, ready bool, notifier Notifier) {
		switch {
		case !enabled:
			channels[notifier.Name()] = ChannelDisabled
		case !ready:
			channels[notifier.Name()] = ChannelNotConfigured
		default:
			channels[notifier.Name()] = ChannelOK
			notifiers = append(notifiers, notifier)
		}
	}
	add(settings.Telegram.Enabled, settings.Telegram.ready(), &Telegram{Config: settings.Telegram})
	add(settings.Email.Enabled, settings.Email.ready(), &Email{Config: settings.Email})
	add(settings.Bark.Enabled, settings.Bark.ready(), &Bark{Config: settings.Bark})
	h.set(notifiers, settings.Events, channels)
}

// SetNotifiers 直接注入（测试用），注入的通道状态记为 ok。
func (h *Hub) SetNotifiers(notifiers []Notifier, events []string) {
	channels := map[string]string{}
	for _, notifier := range notifiers {
		channels[notifier.Name()] = ChannelOK
	}
	h.set(notifiers, events, channels)
}

func (h *Hub) set(notifiers []Notifier, events []string, channels map[string]string) {
	allowed := map[string]bool{}
	for _, event := range events {
		allowed[event] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notifiers = notifiers
	h.events = allowed
	h.channels = channels
}

// Channels 各通道状态（通道名 → ChannelOK / ChannelDisabled / ChannelNotConfigured），供界面展示与测试通知汇报。
func (h *Hub) Channels() map[string]string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return maps.Clone(h.channels)
}

// Notify 过滤事件类型后并发发送，返回各通道结果；未订阅的事件直接忽略。
// 订阅了 poll_error 时，站点恢复（poll_recovered）也会一并通知。
func (h *Hub) Notify(ctx context.Context, message Message) map[string]error {
	h.mu.RLock()
	notifiers := h.notifiers
	allowed := len(h.events) == 0 || message.Event == "" || h.events[message.Event] ||
		(message.Event == string(domain.EventPollRecovered) && h.events[string(domain.EventPollError)])
	h.mu.RUnlock()
	results := map[string]error{}
	if !allowed {
		return results
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, notifier := range notifiers {
		wg.Add(1)
		go func(item Notifier) {
			defer wg.Done()
			err := item.Send(ctx, message)
			mu.Lock()
			results[item.Name()] = err
			mu.Unlock()
		}(notifier)
	}
	wg.Wait()
	return results
}
