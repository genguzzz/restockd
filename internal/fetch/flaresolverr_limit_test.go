package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 并发请求不超过 flareConcurrency 个同时打到 FlareSolverr。
func TestFlareSolverrConcurrencyLimit(t *testing.T) {
	var active, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		active.Add(-1)
		fmt.Fprint(w, `{"status":"ok","solution":{"url":"https://example.com/","status":200,"response":"<html></html>","cookies":[],"userAgent":"ua"}}`)
	}))
	defer srv.Close()
	client := NewFlareSolverrClient(srv.URL, 10*time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 3*flareConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session, err := NewSession("https://example.com", nil, "")
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := client.Do(context.Background(), session, &Request{Method: http.MethodGet, URL: "https://example.com/"}, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > flareConcurrency {
		t.Fatalf("peak concurrency %d > %d", got, flareConcurrency)
	}
	if peak.Load() < 2 {
		t.Fatalf("requests were serialized (peak %d), expected parallelism up to %d", peak.Load(), flareConcurrency)
	}
}

// 等待槽位时上下文取消立即返回。
func TestFlareSolverrLimitHonorsContext(t *testing.T) {
	client := NewFlareSolverrClient("http://127.0.0.1:1", time.Second)
	for i := 0; i < flareConcurrency; i++ {
		client.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	session, _ := NewSession("https://example.com", nil, "")
	if _, err := client.Do(ctx, session, &Request{Method: http.MethodGet, URL: "https://example.com/"}, ""); err == nil {
		t.Fatal("expected context error while all slots are busy")
	}
}

func TestFlareSolverrBusyAndTimeoutClip(t *testing.T) {
	c := NewFlareSolverrClient("http://127.0.0.1:1", 120*time.Second)
	for range flareConcurrency {
		c.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), minSolveTime+50*time.Millisecond)
	defer cancel()
	var busy *BrowserBusyError
	if err := c.acquire(ctx); !errors.As(err, &busy) {
		t.Fatalf("want BrowserBusyError, got %v", err)
	}
	if got := c.solveTimeout(ctx); got > minSolveTime {
		t.Fatalf("solve timeout must fit the caller's deadline, got %s", got)
	}
	if got := c.solveTimeout(context.Background()); got != 120*time.Second {
		t.Fatalf("no deadline: want the configured timeout, got %s", got)
	}
}

// 浏览器池排不上队按「没排上」处理，不算质询解不开。
func TestFlareSolverrPoolBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"status":"error","message":"Error: Error solving the challenge. FlareSolverr busy: no browser free within 100 s"}`)
	}))
	defer srv.Close()
	client := NewFlareSolverrClient(srv.URL, 10*time.Second)
	session, _ := NewSession("https://example.com", nil, "")
	_, err := client.Do(context.Background(), session, &Request{Method: http.MethodGet, URL: "https://example.com/"}, "")
	var busy *BrowserBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("want BrowserBusyError, got %v", err)
	}
}
