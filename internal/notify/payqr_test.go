package notify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/payqr"
)

func TestTelegramSendSinglePhotoAndFallback(t *testing.T) {
	png, err := payqr.EncodePNG("https://qr.alipay.com/bax_tg_test", 256)
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}

	var gotPath string
	var gotContentType string
	var gotCaption string
	var gotMarkup string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		gotCaption = r.FormValue("caption")
		gotMarkup = r.FormValue("reply_markup")
		f, _, err := r.FormFile("photo")
		if err != nil {
			t.Errorf("FormFile photo: %v", err)
		} else {
			data, _ := io.ReadAll(f)
			f.Close()
			if len(data) != len(png) {
				t.Errorf("photo size mismatch: %d vs %d", len(data), len(png))
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tg := &Telegram{Config: TelegramConfig{Enabled: true, BotToken: "SECRET_BOT_TOKEN", ChatID: "12345", APIBase: srv.URL}, Client: srv.Client()}
	msg := Message{
		Title: "DMIT 锁单成功: LAX.Pro.WEE",
		Body:  "应付 36.90 USD",
		URL:   "https://www.dmit.io/viewinvoice.php?id=123",
		Event: "order",
		QRs:   []QRCode{{Kind: domain.PayQRAlipay, Label: "支付宝扫码", Content: "https://qr.alipay.com/bax_tg_test", DeepLink: "alipays://test", Native: true, Note: "扫码直付", PNG: png}},
	}
	if err := tg.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if !strings.HasSuffix(gotPath, "/sendPhoto") {
		t.Fatalf("expected /sendPhoto, got %q", gotPath)
	}
	if !strings.HasPrefix(gotContentType, "multipart/form-data") {
		t.Fatalf("expected multipart, got %q", gotContentType)
	}
	if !strings.Contains(gotCaption, "支付宝扫码") {
		t.Fatalf("caption missing label: %q", gotCaption)
	}
	if !strings.Contains(gotMarkup, "https://www.dmit.io/viewinvoice.php?id=123") || strings.Contains(gotMarkup, "alipays://") {
		t.Fatalf("unexpected reply_markup: %q", gotMarkup)
	}

	// 验证超长 Body 裁剪后仍保留付款链接且不超 1024 UTF-16 码元
	longCaption := formatTelegramCaption(Message{
		Title: "DMIT 锁单成功",
		Body:  strings.Repeat("🔥测试超长商品描述", 120),
		URL:   "https://www.dmit.io/viewinvoice.php?id=123",
	}, msg.QRs[0])
	if !strings.Contains(longCaption, "https://www.dmit.io/viewinvoice.php?id=123") {
		t.Fatalf("long caption dropped pay url: %q", longCaption)
	}
	if n := telegramVisibleLen(longCaption); n > 1024 {
		t.Fatalf("caption exceeds 1024 UTF-16 units: %d", n)
	}

	// 验证 sendPhoto 失败时自动回退 sendMessage
	var paths []string
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/sendPhoto") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fallbackSrv.Close()
	tg.Config.APIBase = fallbackSrv.URL
	tg.Client = fallbackSrv.Client()
	if err := tg.Send(context.Background(), msg); err != nil {
		t.Fatalf("fallback send failed: %v", err)
	}
	if len(paths) != 2 || !strings.HasSuffix(paths[0], "/sendPhoto") || !strings.HasSuffix(paths[1], "/sendMessage") {
		t.Fatalf("expected sendPhoto -> sendMessage fallback, got %v", paths)
	}
}

func TestTelegramSendMediaGroup(t *testing.T) {
	png1, _ := payqr.EncodePNG("https://qr.alipay.com/bax_1", 256)
	png2, _ := payqr.EncodePNG("weixin://wxpay/bizpayurl?pr=wx2", 256)
	var gotPath, gotMedia string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = r.ParseMultipartForm(4 << 20)
		gotMedia = r.FormValue("media")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tg := &Telegram{Config: TelegramConfig{Enabled: true, BotToken: "TOK", ChatID: "123", APIBase: srv.URL}, Client: srv.Client()}
	err := tg.Send(context.Background(), Message{
		Title: "USVPS24 锁单成功",
		Body:  "应付 70.00 CNY",
		URL:   "https://usvps24.com/invoices/1",
		QRs: []QRCode{
			{Kind: domain.PayQRAlipay, Label: "支付宝扫码", PNG: png1},
			{Kind: domain.PayQRWechat, Label: "微信扫码", PNG: png2},
		},
	})
	if err != nil {
		t.Fatalf("Send media group failed: %v", err)
	}
	if !strings.HasSuffix(gotPath, "/sendMediaGroup") {
		t.Fatalf("expected /sendMediaGroup, got %q", gotPath)
	}
	if !strings.Contains(gotMedia, "attach://qr0") || !strings.Contains(gotMedia, "attach://qr1") {
		t.Fatalf("unexpected media json: %q", gotMedia)
	}

	// 整个相册只能有一条 caption，否则 Telegram 聊天界面不显示说明；这一条要按顺序标清每张码。
	var media []map[string]string
	if err := json.Unmarshal([]byte(gotMedia), &media); err != nil || len(media) != 2 {
		t.Fatalf("decode media: %v (%q)", err, gotMedia)
	}
	if _, ok := media[1]["caption"]; ok {
		t.Fatalf("second photo must not carry a caption: %q", media[1]["caption"])
	}
	for _, want := range []string{"USVPS24 锁单成功", "应付 70.00 CNY", "第 1 张：<b>支付宝扫码</b>", "第 2 张：<b>微信扫码</b>", "https://usvps24.com/invoices/1"} {
		if !strings.Contains(media[0]["caption"], want) {
			t.Fatalf("album caption missing %q: %q", want, media[0]["caption"])
		}
	}
}

func TestBuildMIMEWithEmbeddedQRRandBoundaryAndHeaderSanitization(t *testing.T) {
	png, _ := payqr.EncodePNG("https://qr.alipay.com/bax_mail", 256)
	msg := Message{
		Title: "DMIT 锁单成功: LAX.Pro.WEE",
		Body:  "第一行\r\n第二行",
		URL:   "https://www.dmit.io/viewinvoice.php?id=999",
		QRs:   []QRCode{{Kind: domain.PayQRAlipay, Label: "支付宝扫码", Native: true, Note: "扫码直付", PNG: png}},
	}
	raw1 := string(BuildMIME("bot@example.com\r\nBcc: evil@attacker.test", []string{"me@example.com"}, msg))
	raw2 := string(BuildMIME("bot@example.com", []string{"me@example.com"}, msg))
	for _, want := range []string{"multipart/alternative", "multipart/related", "Content-Type: text/html", "Content-ID: <payqr-0@restockd>", "Content-Type: image/png", "Content-Transfer-Encoding: base64"} {
		if !strings.Contains(raw1, want) {
			t.Fatalf("MIME missing %q", want)
		}
	}
	for _, line := range strings.Split(raw1, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line of %d bytes exceeds the SMTP limit", len(line))
		}
	}
	_, part, _ := strings.Cut(raw1, "Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	part, _, _ = strings.Cut(part, "--")
	page, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(part, "\r\n", ""))
	if err != nil || !strings.Contains(string(page), "cid:payqr-0@restockd") || !strings.Contains(string(page), "支付宝扫码") {
		t.Fatalf("html part: %v %s", err, page)
	}
	if strings.Contains(raw1, "\r\nBcc:") {
		t.Fatalf("header CRLF injection was not stripped: %s", raw1[:300])
	}
	if strings.Contains(raw1, "\r\r\n") {
		t.Fatalf("double CR produced in MIME body")
	}
	if raw1 == raw2 {
		t.Fatal("expected random MIME boundaries across calls")
	}

	// 无二维码时保持纯文本兼容
	plain := string(BuildMIME("bot@example.com", []string{"me@example.com"}, Message{Title: "测试", Body: "hello"}))
	if !strings.Contains(plain, "Content-Type: text/plain") || strings.Contains(plain, "multipart/related") {
		t.Fatalf("plain MIME regression: %s", plain)
	}
}

func TestTelegramCaptionKeepsEssentialsWhenLong(t *testing.T) {
	qrs := []QRCode{{Label: "支付宝扫码", Note: "扫码直付"}, {Label: "微信扫码", Note: "扫码直付"}}
	link := "https://checkout.example/pay?token=" + strings.Repeat("a", 1500)
	// 链接地址不算可见文字：正文应完整保留。
	if got := formatTelegramCaption(Message{Title: "锁单成功", Body: "应付 12.34 CNY\n账单 1001", URL: link}, qrs...); !strings.Contains(got, "账单 1001") || !strings.Contains(got, "第 2 张：<b>微信扫码</b>") || !strings.Contains(got, link) {
		t.Fatalf("long link must not drop text: %q", got)
	}
	for _, msg := range []Message{
		{Title: "锁单成功", Body: strings.Repeat("<正文&", 800), URL: link},
		{Title: strings.Repeat("标题", 900), Body: strings.Repeat("正文", 900), URL: link},
	} {
		got := formatTelegramCaption(msg, qrs...)
		if n := telegramVisibleLen(got); n > 1024 || !strings.Contains(got, "第 1 张：<b>支付宝扫码</b>") || !strings.Contains(got, "第 2 张：<b>微信扫码</b>") || !strings.Contains(got, link) {
			t.Fatalf("visible=%d caption=%q", n, got)
		}
	}
}
