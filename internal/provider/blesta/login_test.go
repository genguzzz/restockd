package blesta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

type stubSolver struct {
	mu         sync.Mutex
	solvedBy   string
	tokens     []string
	cookies    []*http.Cookie
	challenges []solver.Challenge
	err        error
}

func (s *stubSolver) Name() string               { return "stub" }
func (s *stubSolver) Supports(solver.Kind) bool  { return true }
func (s *stubSolver) Solve(_ context.Context, ch solver.Challenge) (solver.Solution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.challenges = append(s.challenges, ch)
	if s.err != nil {
		return solver.Solution{}, s.err
	}
	tok := ""
	if len(s.tokens) > 0 {
		tok = s.tokens[0]
		s.tokens = s.tokens[1:]
	}
	return solver.Solution{Token: tok, Cookies: s.cookies, SolvedBy: s.solvedBy}, nil
}

func TestLoginWithRecaptcha(t *testing.T) {
	var mu sync.Mutex
	logged := false
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/client/":
			if !logged {
				http.Redirect(w, r, "/client/login/", http.StatusFound)
				return
			}
			fmt.Fprint(w, `<html><head><title>Client #1908 | LowEndRack</title></head><body>`+logoutForm+`</body></html>`)
		case r.URL.Path == "/client/login/" && r.Method == http.MethodGet:
			fmt.Fprint(w, `<html><body><form method="post" action="/client/login/">
<input type="hidden" name="_csrf_token" value="tok123">
<input type="text" name="username"><input type="password" name="password">
<input type="checkbox" name="remember_me" value="true">
<div class="g-recaptcha" data-sitekey="site-key-1"></div>
</form></body></html>`)
		case r.URL.Path == "/client/login/" && r.Method == http.MethodPost:
			r.ParseForm()
			attempts++
			if r.PostForm.Get("_csrf_token") != "tok123" {
				t.Errorf("missing csrf token")
			}
			if r.PostForm.Get("g-recaptcha-response") == "bad-token" {
				fmt.Fprint(w, `<html><body><div class="alert alert-danger">× The captcha entered was invalid.</div>
<form method="post" action="/client/login/"><input name="username"><input type="password" name="password"></form></body></html>`)
				return
			}
			if r.PostForm.Get("username") != "lerack01@nodeseek.org" || r.PostForm.Get("password") != "secret123" {
				fmt.Fprint(w, `<html><body><div class="alert alert-danger">× That username and password combination is not recognized.</div>
<form method="post" action="/client/login/"><input name="username"><input type="password" name="password"></form></body></html>`)
				return
			}
			logged = true
			http.SetCookie(w, &http.Cookie{Name: "blesta_sid", Value: "sid-ok", Path: "/"})
			http.Redirect(w, r, "/client/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := domain.Site{ID: "lowendrack", Kind: Kind, Name: "LowEndRack", BaseURL: srv.URL}
	p, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, err := fetch.NewHTTPClient(5*time.Second, "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("retries rejected captcha then succeeds", func(t *testing.T) {
		logged, attempts = false, 0
		sess, _ := fetch.NewSession(srv.URL, nil, "")
		solv := &stubSolver{solvedBy: "external", tokens: []string{"bad-token", "good-token"}}
		info, err := p.(*Provider).Login(context.Background(), provider.Env{Site: site, Client: client, Session: sess, Solver: solv}, domain.Credentials{Username: "lerack01@nodeseek.org", Password: "secret123"})
		if err != nil {
			t.Fatalf("Login failed: %v", err)
		}
		if info.Identity != "Client #1908" {
			t.Fatalf("unexpected identity: %q", info.Identity)
		}
		if attempts != 2 || len(solv.challenges) != 2 {
			t.Fatalf("expected 2 attempts, got %d / %d", attempts, len(solv.challenges))
		}
		if solv.challenges[0].Kind != solver.KindRecaptchaV2 || solv.challenges[0].SiteKey != "site-key-1" || solv.challenges[0].Invisible {
			t.Fatalf("unexpected challenge: %+v", solv.challenges[0])
		}
	})

	t.Run("wrong password returns ErrLoginFailed", func(t *testing.T) {
		logged, attempts = false, 0
		sess, _ := fetch.NewSession(srv.URL, nil, "")
		solv := &stubSolver{solvedBy: "external", tokens: []string{"good-token"}}
		_, err := p.(*Provider).Login(context.Background(), provider.Env{Site: site, Client: client, Session: sess, Solver: solv}, domain.Credentials{Username: "lerack01@nodeseek.org", Password: "wrong"})
		if !errors.Is(err, provider.ErrLoginFailed) {
			t.Fatalf("expected ErrLoginFailed, got %v", err)
		}
	})

	t.Run("manual cookies bypass form submit", func(t *testing.T) {
		solv := &stubSolver{solvedBy: "manual", cookies: []*http.Cookie{{Name: "blesta_sid", Value: "manual-sid", Path: "/"}}}
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, _ := r.Cookie("blesta_sid")
			if r.URL.Path == "/client/" && c != nil && c.Value == "manual-sid" {
				fmt.Fprint(w, `<html><head><title>Client #1908 | LowEndRack</title></head><body>`+logoutForm+`</body></html>`)
				return
			}
			fmt.Fprint(w, `<html><body><form method="post" action="/client/login/"><input name="username"><input type="password" name="password"><div class="g-recaptcha" data-sitekey="k"></div></form></body></html>`)
		}))
		defer srv2.Close()
		site2 := domain.Site{ID: "lowendrack", Kind: Kind, Name: "LowEndRack", BaseURL: srv2.URL}
		p2, _ := New(site2)
		sess2, _ := fetch.NewSession(srv2.URL, nil, "")
		info, err := p2.(*Provider).Login(context.Background(), provider.Env{Site: site2, Client: client, Session: sess2, Solver: solv}, domain.Credentials{Username: "u", Password: "p"})
		if err != nil || info.Identity != "Client #1908" {
			t.Fatalf("expected cookie-only manual solve to succeed, got info=%+v err=%v", info, err)
		}
	})
}
