package proxypool

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func viaProxy(t *testing.T, port int, target string) (string, error) {
	t.Helper()
	pu, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	resp, err := c.Get(target)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

// The embedded runner serves one loopback mixed inbound per node and reloads on Apply.
func TestEmbeddedRunnerLifecycle(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer target.Close()
	r := NewSingBoxRunner()
	defer r.Shutdown()

	p1 := freePort(t)
	node := func(id string, port int) map[string]any {
		return map[string]any{"id": id, "local_port": port, "outbound": map[string]any{"type": "direct"}}
	}
	if err := r.Apply(BuildSingboxConfig([]map[string]any{node("n1", p1)})); err != "" {
		t.Fatal(err)
	}
	st := r.Status()
	if st["running"] != true || st["available"] != true || st["error"] != "" || st["version"] == "" {
		t.Fatal(st)
	}
	if body, err := viaProxy(t, p1, target.URL); err != nil || body != "hello" {
		t.Fatal(body, err)
	}

	// Reload with a second node: both ports serve.
	p2 := freePort(t)
	if err := r.Apply(BuildSingboxConfig([]map[string]any{node("n1", p1), node("n2", p2)})); err != "" {
		t.Fatal(err)
	}
	for _, p := range []int{p1, p2} {
		if body, err := viaProxy(t, p, target.URL); err != nil || body != "hello" {
			t.Fatal(p, body, err)
		}
	}

	// A config sing-box rejects keeps the running instance and reports the error.
	bad := BuildSingboxConfig([]map[string]any{{"id": "x", "local_port": p1, "outbound": map[string]any{"type": "nope"}}})
	if err := r.Apply(bad); err == "" || r.Status()["running"] != true {
		t.Fatalf("bad config accepted: %q", err)
	}
	if !strings.Contains(fmt.Sprint(r.Status()["error"]), "nope") {
		t.Fatal(r.Status())
	}

	if err := r.Apply(nil); err != "" || r.Status()["running"] != false || r.Status()["pid"] != nil {
		t.Fatal(r.Status())
	}
	if _, err := viaProxy(t, p1, target.URL); err == nil {
		t.Fatal("still serving after stop")
	}
}

// A start that fails (port busy) is retried with backoff until it succeeds; a new Apply
// cancels a pending retry.
func TestEmbeddedRunnerRetriesFailedStart(t *testing.T) {
	old := restartBackoff
	restartBackoff = 50 * time.Millisecond
	defer func() { restartBackoff = old }()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer target.Close()
	r := NewSingBoxRunner()
	defer r.Shutdown()

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busy.Addr().(*net.TCPAddr).Port
	cfg := BuildSingboxConfig([]map[string]any{{"id": "n1", "local_port": port, "outbound": map[string]any{"type": "direct"}}})
	if msg := r.Apply(cfg); !strings.Contains(msg, "failed to start") || r.Status()["running"] != false {
		t.Fatalf("apply on a busy port: %q %v", msg, r.Status())
	}
	busy.Close()
	deadline := time.Now().Add(5 * time.Second)
	for r.Status()["running"] != true {
		if time.Now().After(deadline) {
			t.Fatalf("not restarted: %v", r.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if body, err := viaProxy(t, port, target.URL); err != nil || body != "hello" {
		t.Fatal(body, err)
	}
	if r.Status()["error"] != "" {
		t.Fatal(r.Status())
	}
}

// After MaxRestartsInWindow failed retries the runner stops retrying and says so.
func TestEmbeddedRunnerRetryBudget(t *testing.T) {
	old := restartBackoff
	restartBackoff = time.Millisecond
	defer func() { restartBackoff = old }()
	r := NewSingBoxRunner()
	defer r.Shutdown()
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	r.Apply(BuildSingboxConfig([]map[string]any{{"id": "n1", "local_port": port, "outbound": map[string]any{"type": "direct"}}}))
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(fmt.Sprint(r.Status()["error"]), "automatic restart paused") {
		if time.Now().After(deadline) {
			t.Fatalf("retries not paused: %v", r.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
