package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestMatchChromeProfile(t *testing.T) {
	cases := []struct {
		ua       string
		wantName string
		wantMaj  int
		wantPlat string
	}{
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/152.0.0.0 Safari/537.36", "chrome_152", 152, `"Linux"`},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36", "chrome_131", 131, `"macOS"`},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36", "chrome_154", 154, `"Windows"`},
		{"CustomAgent/1.0", "chrome_152", 152, `"Linux"`},
	}
	for _, tc := range cases {
		name, _, major := matchChromeProfile(tc.ua)
		if name != tc.wantName || major != tc.wantMaj {
			t.Errorf("matchChromeProfile(%q) = (%q, %d), want (%q, %d)", tc.ua, name, major, tc.wantName, tc.wantMaj)
		}
		if got := chromePlatform(tc.ua); got != tc.wantPlat {
			t.Errorf("chromePlatform(%q) = %q, want %q", tc.ua, got, tc.wantPlat)
		}
	}
}

func TestChromeClientRoundTripAndCookies(t *testing.T) {
	var seenSecChUA, seenCookie, seenOrigin, seenPriority, seenLang string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/get":
			seenSecChUA = r.Header.Get("Sec-Ch-Ua")
			seenPriority = r.Header.Get("Priority")
			seenLang = r.Header.Get("Accept-Language")
			seenCookie = r.Header.Get("Cookie")
			http.SetCookie(w, &http.Cookie{Name: "srv_sid", Value: "xyz", Path: "/"})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok-get"))
		case "/post":
			seenOrigin = r.Header.Get("Origin")
			_ = r.ParseForm()
			if r.FormValue("k") != "a b" {
				http.Error(w, "bad form: "+r.FormValue("k"), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok-post"))
		}
	}))
	defer srv.Close()

	session, err := NewSession(srv.URL, []*http.Cookie{{Name: "cf_clearance", Value: "tok123"}}, "Mozilla/5.0 (X11; Linux x86_64) Chrome/152.0.0.0 Safari/537.36")
	if err != nil {
		t.Fatal(err)
	}
	client := NewChromeClient(10*time.Second, "")

	ctx, probe := WithProbe(context.Background())
	resp, err := client.Do(ctx, session, &Request{Method: http.MethodGet, URL: srv.URL + "/get"})
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	if string(resp.Body) != "ok-get" {
		t.Fatalf("body = %q, want ok-get", resp.Body)
	}
	if seenSecChUA != `"Not?A_Brand";v="24", "Chromium";v="152"` || seenPriority != "u=0, i" || seenLang != "en-US,en;q=0.9" {
		t.Fatalf("headers must mirror FlareSolverr Chromium: sec-ch-ua=%q priority=%q accept-language=%q", seenSecChUA, seenPriority, seenLang)
	}
	if !strings.Contains(seenCookie, "cf_clearance=tok123") {
		t.Fatalf("Cookie = %q, want cf_clearance=tok123", seenCookie)
	}
	if session.Cookie("srv_sid") != "xyz" {
		t.Fatalf("session srv_sid = %q, want xyz", session.Cookie("srv_sid"))
	}
	if _, ok := probe.Arrival(); !ok {
		t.Fatalf("expected probe arrival to be recorded")
	}

	form := url.Values{"k": {"a b"}}
	resp2, err := client.Do(context.Background(), session, &Request{Method: http.MethodPost, URL: srv.URL + "/post", Form: form})
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	if string(resp2.Body) != "ok-post" {
		t.Fatalf("post body = %q", resp2.Body)
	}
	if seenOrigin != srv.URL {
		t.Fatalf("Origin = %q, want %q", seenOrigin, srv.URL)
	}
}

// 期望值取自真实浏览器：152 为 FlareSolverr（Linux Chromium）实测，131 / 120 为 Google Chrome 实际发出的值。
func TestChromeBrandsMatchBrowser(t *testing.T) {
	cases := []struct {
		ua    string
		major int
		want  string
	}{
		{"Mozilla/5.0 (X11; Linux x86_64) Chrome/152.0.0.0", 152, `"Not?A_Brand";v="24", "Chromium";v="152"`},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0", 131, `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0.0.0", 120, `"Not_A Brand";v="8", "Chromium";v="120", "Google Chrome";v="120"`},
	}
	for _, tc := range cases {
		if got := chromeBrands(tc.ua, tc.major); got != tc.want {
			t.Errorf("chromeBrands(%d) = %s, want %s", tc.major, got, tc.want)
		}
	}
}
