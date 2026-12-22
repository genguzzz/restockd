package egress

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

type failingBrowser struct{ proxies []string }

func (b *failingBrowser) Do(_ context.Context, _ *fetch.Session, _ *fetch.Request, proxyURL string) (*fetch.Response, error) {
	b.proxies = append(b.proxies, proxyURL)
	return nil, errors.New("flaresolverr: Timeout after 120.0 seconds")
}

func challengedRoute(id string) (Route, *stubClient) {
	client := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	return Route{ID: id, Client: client, Proxy: id}, client
}

func TestChallengeTriesOtherExitsBeforeBrowser(t *testing.T) {
	a, aClient := challengedRoute("a")
	b := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	browser := &stubBrowser{}
	client := newClient(a, Route{ID: "b", Client: b, Proxy: "b"})
	client.Browser, client.Clearances = browser, NewClearanceCache()
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	for range 2 {
		if _, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/store"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(browser.proxies) != 0 || aClient.calls != 1 || b.calls != 2 {
		t.Fatalf("an unchallenged exit must win without a browser and be tried first next time: browser=%d a=%d b=%d", len(browser.proxies), aClient.calls, b.calls)
	}
	if proxy, _ := client.ProxyFor("https://shop.test/store"); proxy != "b" {
		t.Fatalf("captcha solving must use the same exit as requests, got %q", proxy)
	}
	// 到期后恢复原顺序。
	client.Clearances.now = func() time.Time { return time.Now().Add(challengedTTL + time.Minute) }
	if proxy, _ := client.ProxyFor("https://shop.test/store"); proxy != "a" {
		t.Fatalf("challenged mark must expire, got %q", proxy)
	}
}

func TestFailedSolveMovesToNextExitThenPauses(t *testing.T) {
	a, _ := challengedRoute("a")
	b, _ := challengedRoute("b")
	browser := &failingBrowser{}
	client := newClient(a, b)
	client.Browser, client.Clearances = browser, NewClearanceCache()
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	var err error
	for range 3 {
		_, err = client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/store"})
	}
	if len(browser.proxies) != 2 || browser.proxies[0] != "a" || browser.proxies[1] != "b" {
		t.Fatalf("each exit gets one solve, then both back off: %v", browser.proxies)
	}
	var paused *SolvePausedError
	if !errors.As(err, &paused) || !fetch.IsChallenge(err) || paused.RetryAfter <= 0 {
		t.Fatalf("paused solve must still report the challenge: %v", err)
	}
}

type busyBrowser struct{ calls int }

func (b *busyBrowser) Do(context.Context, *fetch.Session, *fetch.Request, string) (*fetch.Response, error) {
	b.calls++
	return nil, &fetch.BrowserBusyError{}
}

// 没排上浏览器名额不是过盾失败：不退避，更不能累计成「整体失效」。
func TestBusyBrowserIsNotASolveFailure(t *testing.T) {
	a, _ := challengedRoute("a")
	browser := &busyBrowser{}
	client := newClient(a)
	client.Browser, client.Clearances = browser, NewClearanceCache()
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	for range solveOutageAfter + 1 {
		_, _ = client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/store"})
	}
	if browser.calls != solveOutageAfter+1 {
		t.Fatalf("busy must not pause solving: %d calls", browser.calls)
	}
}

func TestPostSolvesInPlace(t *testing.T) {
	a, _ := challengedRoute("a")
	b := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	browser := &stubBrowser{}
	client := newClient(a, Route{ID: "b", Client: b, Proxy: "b"})
	client.Browser, client.Clearances = browser, NewClearanceCache()
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	if _, err := client.Do(context.Background(), session, &fetch.Request{Method: "POST", URL: "https://shop.test/cart"}); err != nil {
		t.Fatal(err)
	}
	if b.calls != 0 || len(browser.proxies) != 1 || browser.proxies[0] != "a" {
		t.Fatalf("POST must not switch exits on a challenge: b=%d browser=%v", b.calls, browser.proxies)
	}
}

func TestSolveOutageAllowsOneProbeAndRecovers(t *testing.T) {
	cache := NewClearanceCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	for i := range solveOutageAfter {
		host := string(rune('a'+i)) + ".test"
		if cache.beginSolve("r", host) != 0 {
			t.Fatal("different hosts must not block each other before the outage threshold")
		}
		cache.endSolve("r", host, false)
	}
	if cache.beginSolve("r", "new.test") == 0 {
		t.Fatal("outage must pause every host")
	}
	now = now.Add(solveProbeInterval)
	if cache.beginSolve("r", "new.test") != 0 || cache.beginSolve("r", "other.test") == 0 {
		t.Fatal("exactly one probe per interval")
	}
	cache.endSolve("r", "new.test", true)
	if cache.beginSolve("r", "other.test") != 0 || cache.beginSolve("r", "a.test") != 0 {
		t.Fatal("one success must lift every pause")
	}
}
