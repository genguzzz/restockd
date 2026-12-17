package fetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 浏览器崩溃：GET 自动重试一次，POST 不重试并返回 BrowserCrashError（只留报错首行）。
func TestFlareSolverrRetriesBrowserCrash(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls%2 == 1 {
			_, _ = w.Write([]byte(`{"status":"error","message":"Error: Error solving the challenge. Message: invalid session id: session deleted as the browser has closed the connection\\nfrom disconnected: Unable to receive message from renderer"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","solution":{"url":"https://x.test/","status":200,"response":"<html><body>ok</body></html>","userAgent":"UA"}}`))
	}))
	defer server.Close()
	client := NewFlareSolverrClient(server.URL, time.Minute)
	session, err := NewSession("https://x.test", nil, "")
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(context.Background(), session, &Request{Method: http.MethodGet, URL: "https://x.test/"}, "")
	if err != nil || resp.StatusCode != http.StatusOK || calls != 2 {
		t.Fatalf("GET should be retried once: resp=%v err=%v calls=%d", resp, err, calls)
	}
	_, err = client.Do(context.Background(), session, &Request{Method: http.MethodPost, URL: "https://x.test/"}, "")
	var crash *BrowserCrashError
	if !errors.As(err, &crash) || calls != 3 {
		t.Fatalf("POST must not be retried: err=%v calls=%d", err, calls)
	}
	if want := "flaresolverr: Error: Error solving the challenge. Message: invalid session id: session deleted as the browser has closed the connection"; err.Error() != want {
		t.Fatalf("message should keep the first line only, got %q", err.Error())
	}
}
