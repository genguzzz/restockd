package proxypool

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type fakeRunner struct {
	mu      sync.Mutex
	configs []map[string]any
}

func (f *fakeRunner) Status() map[string]any { return map[string]any{"running": true} }
func (f *fakeRunner) Apply(config map[string]any) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configs = append(f.configs, config)
	return ""
}
func (f *fakeRunner) Shutdown() {}

func (f *fakeRunner) inbounds() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := f.configs[len(f.configs)-1]
	if last == nil {
		return 0
	}
	return len(last["inbounds"].([]any))
}

const (
	linkA = "trojan://pw@a.example.com:443?sni=a.example.com#A"
	linkB = "trojan://pw@b.example.com:443?sni=b.example.com#B"
	linkC = "trojan://pw@c.example.com:443?sni=c.example.com#C"
)

func newTestPool(t *testing.T, body *string) (*Pool, *fakeRunner, *State) {
	t.Helper()
	runner := &fakeRunner{}
	saved := &State{}
	pool := New(State{}, Options{
		Runner: runner, PortBase: 30000,
		Persist: func(_ context.Context, s State) error { *saved = s; return nil },
		Fetch: func(_ context.Context, _, _ string) (string, http.Header, error) {
			if *body == "" {
				return "", nil, errors.New("boom")
			}
			h := http.Header{}
			h.Set("Subscription-Userinfo", "upload=1; download=2; total=10; expire=1700000000")
			return *body, h, nil
		},
	})
	return pool, runner, saved
}

func TestSubscriptionRefreshKeepsIdentity(t *testing.T) {
	body := linkA + "\n" + linkB
	pool, runner, saved := newTestPool(t, &body)
	ctx := context.Background()
	sub, err := pool.AddSubscription(ctx, SubscriptionInput{Name: "机场", URL: "https://sub.example.com/api?token=secret"})
	if err != nil || sub.LastError != "" || sub.Traffic == nil || sub.Traffic.Total != 10 {
		t.Fatalf("add: %v %+v", err, sub)
	}
	if len(saved.Nodes) != 2 || runner.inbounds() != 2 {
		t.Fatalf("nodes=%d inbounds=%d", len(saved.Nodes), runner.inbounds())
	}
	first := saved.Nodes[0]
	if !strings.HasPrefix(first.ID, NodePrefix) || first.LocalPort != 30000 || saved.Nodes[1].LocalPort != 30001 {
		t.Fatalf("ids/ports: %+v", saved.Nodes)
	}
	if _, err := pool.UpdateNode(ctx, saved.Nodes[1].ID, NodeInput{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	// A 留下、B 被机场删掉、C 新增：A 的 ID 和端口不变，C 复用空出来的端口。
	body = linkA + "\n" + linkC
	if _, err := pool.Refresh(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(saved.Nodes) != 2 || saved.Nodes[0].ID != first.ID || saved.Nodes[0].LocalPort != 30000 || saved.Nodes[1].LocalPort != 30001 {
		t.Fatalf("after refresh: %+v", saved.Nodes)
	}
	exits, groups := pool.Exits()
	if len(exits) != 2 || exits[0].URL != "socks5://127.0.0.1:30000" || len(groups) != 1 || groups[0].ID != GroupID(sub.ID) || len(groups[0].Nodes) != 2 {
		t.Fatalf("exits=%+v groups=%+v", exits, groups)
	}
	// 下载失败：保留节点，只记错误。
	body = ""
	if got, err := pool.Refresh(ctx, sub.ID); err == nil || got.LastError == "" || len(saved.Nodes) != 2 {
		t.Fatalf("failed refresh: %v %+v", err, got)
	}
	// 停用订阅：组和节点都不可用，sing-box 没有入站。
	if _, err := pool.UpdateSubscription(ctx, sub.ID, SubscriptionInput{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	exits, groups = pool.Exits()
	if exits[0].Enabled || len(groups[0].Nodes) != 0 || runner.inbounds() != 0 {
		t.Fatalf("disabled sub: %+v %+v", exits, groups)
	}
	removed, err := pool.DeleteSubscription(ctx, sub.ID)
	if err != nil || len(removed) != 3 || len(saved.Nodes) != 0 {
		t.Fatalf("delete: %v %v %+v", err, removed, saved.Nodes)
	}
}

func TestImportDedupesAcrossSources(t *testing.T) {
	body := linkA
	pool, _, saved := newTestPool(t, &body)
	ctx := context.Background()
	if _, err := pool.AddSubscription(ctx, SubscriptionInput{URL: "https://sub.example.com/x"}); err != nil {
		t.Fatal(err)
	}
	result, err := pool.ImportText(ctx, linkA+"\n"+linkB+"\nssr://bogus")
	if err != nil || result.Added != 1 || len(saved.Nodes) != 2 || len(result.Errors) == 0 {
		t.Fatalf("import: %v %+v nodes=%d", err, result, len(saved.Nodes))
	}
	if _, err := pool.ImportText(ctx, "hello"); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if _, err := pool.AddSubscription(ctx, SubscriptionInput{URL: "ftp://x"}); err == nil {
		t.Fatal("non-http subscription must be rejected")
	}
}

func TestMaskURL(t *testing.T) {
	if got := MaskURL("https://u:p@sub.example.com/api/v1?token=abc"); got != "https://sub.example.com/…" {
		t.Fatal(got)
	}
}
