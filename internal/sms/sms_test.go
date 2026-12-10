package sms

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWaitCode(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("to") == "+14062080550" {
			_, _ = w.Write([]byte(`{"code":"482913","from":"SixtyNet"}`))
			return
		}
		http.Error(w, `{"error":"timed out"}`, http.StatusNotFound)
	}))
	defer ts.Close()
	client := &Client{URL: ts.URL, Token: "tok", Timeout: time.Second}
	if code, err := client.WaitCode(context.Background(), "+14062080550", time.Now()); err != nil || code != "482913" {
		t.Fatalf("got %q %v", code, err)
	}
	if _, err := client.WaitCode(context.Background(), "+10000000000", time.Now()); !errors.Is(err, ErrNoCode) {
		t.Fatalf("want ErrNoCode, got %v", err)
	}
}
