package provider

import (
	"context"
	"net/http"
	"testing"

	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/solver"
)

// 点击模式把本会话的 Cookie 与 UA 交给求解服务（结算页要购物车会话）；非点击模式不带。
func TestSolveClickCarriesSession(t *testing.T) {
	session, err := fetch.NewSession("https://shop.test", []*http.Cookie{{Name: "WHMCSab", Value: "s1"}}, "UA/1")
	if err != nil {
		t.Fatal(err)
	}
	rec := &countingSolver{}
	env := Env{Solver: rec, Session: session}
	page := "https://shop.test/cart.php?a=checkout"
	if _, err := env.Solve(context.Background(), solver.Challenge{Kind: solver.KindRecaptchaV2, SiteKey: "k", PageURL: page, Click: "#btnCompleteOrder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Solve(context.Background(), solver.Challenge{Kind: solver.KindTurnstile, SiteKey: "k", PageURL: page}); err != nil {
		t.Fatal(err)
	}
	if got := rec.calls[0]; got.SessionCookies != "WHMCSab=s1" || got.UserAgent != "UA/1" {
		t.Fatalf("click challenge = cookies %q ua %q", got.SessionCookies, got.UserAgent)
	}
	if got := rec.calls[1]; got.SessionCookies != "" || got.UserAgent != "" {
		t.Fatalf("plain challenge carried session: %+v", got)
	}
}
