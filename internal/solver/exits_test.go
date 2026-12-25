package solver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// exitScript 按代理地址决定成败的求解器，记录每次用的出口。
type exitScript struct {
	fail  map[string]error
	calls []string
}

func (s *exitScript) Name() string       { return "external" }
func (s *exitScript) Supports(Kind) bool { return true }
func (s *exitScript) Solve(_ context.Context, c Challenge) (Solution, error) {
	s.calls = append(s.calls, c.ExitID)
	if err := s.fail[c.Proxy]; err != nil {
		return Solution{}, err
	}
	return Solution{Token: "via " + c.ExitID}, nil
}

type countingManual struct{ calls int }

func (m *countingManual) Name() string       { return "manual" }
func (m *countingManual) Supports(Kind) bool { return true }
func (m *countingManual) Solve(context.Context, Challenge) (Solution, error) {
	m.calls++
	return Solution{Token: "manual"}, nil
}

var errRejected = errors.New("turnstile error code 600010")

func newExitSolver(inner Solver, memory *ExitMemory) *ExitSolver {
	return &ExitSolver{Inner: inner, Memory: memory, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Exits: func() []Exit { return []Exit{{"site", "p-site"}, {"cox", "p-cox"}, {"kddi", "p-kddi"}} }}
}

func turnstile() Challenge {
	return Challenge{Kind: KindTurnstile, SiteID: "s1", ExitID: "site", Proxy: "p-site"}
}

func TestExitSolverFallbackMemoryAndExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	memory := NewExitMemory()
	memory.Now = func() time.Time { return now }
	inner := &exitScript{fail: map[string]error{"p-site": errRejected, "p-cox": errRejected}}
	s := newExitSolver(inner, memory)
	solve := func(c Challenge, want ...string) {
		t.Helper()
		inner.calls = nil
		solution, err := s.Solve(context.Background(), c)
		if err != nil || solution.Token != "via "+want[len(want)-1] {
			t.Fatalf("solution=%+v err=%v", solution, err)
		}
		if !slices.Equal(inner.calls, want) {
			t.Fatalf("exits tried = %v, want %v", inner.calls, want)
		}
	}
	solve(turnstile(), "site", "cox", "kddi")
	solve(turnstile(), "kddi")
	other := turnstile()
	other.SiteID = "s2" // 记忆按站点区分
	solve(other, "site", "cox", "kddi")
	now = now.Add(DefaultExitCooldown + time.Second)
	inner.fail = nil
	solve(turnstile(), "site")
}

func TestExitSolverManualOnceAfterAllFail(t *testing.T) {
	inner := &exitScript{fail: map[string]error{"p-site": errRejected, "p-cox": errRejected, "p-kddi": errRejected}}
	manual := &countingManual{}
	chain := Chain{newExitSolver(inner, NewExitMemory()), manual}
	for round := 1; round <= 2; round++ { // 第二轮所有出口都在记忆里：仍全部重试，而不是直接转人工
		inner.calls = nil
		solution, err := chain.Solve(context.Background(), turnstile())
		if err != nil || solution.Token != "manual" || manual.calls != round || len(inner.calls) != 3 {
			t.Fatalf("round %d: solution=%+v err=%v manual=%d exits=%v", round, solution, err, manual.calls, inner.calls)
		}
	}
}

func TestExitSolverKeepsSessionBoundChallengesOnSiteExit(t *testing.T) {
	for name, edit := range map[string]func(*Challenge){
		"click":  func(c *Challenge) { c.Click = "#login" },
		"cookie": func(c *Challenge) { c.SessionCookies = "a=1" },
		"image":  func(c *Challenge) { c.Kind = KindImage },
	} {
		inner := &exitScript{fail: map[string]error{"p-site": errRejected}}
		memory := NewExitMemory()
		c := turnstile()
		edit(&c)
		if _, err := newExitSolver(inner, memory).Solve(context.Background(), c); err == nil {
			t.Fatalf("%s: expected failure", name)
		}
		if !slices.Equal(inner.calls, []string{"site"}) || memory.IsFailed("s1", "site") {
			t.Fatalf("%s: calls=%v failed=%v", name, inner.calls, memory.IsFailed("s1", "site"))
		}
	}
}

func TestExitSolverDoesNotBlameExitForOtherFailures(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	memory := NewExitMemory()
	s := newExitSolver(&ExternalSolver{Endpoint: down.URL}, memory)
	if _, err := s.Solve(context.Background(), turnstile()); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "exit cox") {
		t.Fatalf("unreachable service: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	s.Inner = &ExternalSolver{Endpoint: server.URL}
	if _, err := s.Solve(ctx, turnstile()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if memory.IsFailed("s1", "site") {
		t.Fatal("exit must not be remembered as failed")
	}
}

// 经真实 HTTP 约定（失败为 200 + error）回退，且错误里不带代理凭据。
func TestExitSolverOverHTTP(t *testing.T) {
	const siteProxy = "socks5://user:secret@10.0.0.1:1080"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Proxy string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "600010 via " + req.Proxy})
	}))
	defer server.Close()
	inner := &ExternalSolver{Endpoint: server.URL}
	s := newExitSolver(inner, NewExitMemory())
	c := turnstile()
	c.Proxy = siteProxy
	_, err := s.Solve(context.Background(), c)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "exit kddi") {
		t.Fatalf("err = %v", err)
	}
}
