package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

// 真实的 netcup Anubis 拦截页（403）应识别为 BlockedError；普通 403 不算。
func TestClassifyAnubisWall(t *testing.T) {
	body, err := os.ReadFile("../../testdata/netcup/anubis_403.html")
	if err != nil {
		t.Fatal(err)
	}
	err = Classify(&Response{StatusCode: http.StatusForbidden, Body: body, URL: "https://www.netcup.com/en/server/vps"})
	var blocked *BlockedError
	if !errors.As(err, &blocked) || blocked.Kind != "anubis" {
		t.Fatalf("got %v, want BlockedError anubis", err)
	}
	if err := Classify(&Response{StatusCode: http.StatusForbidden, Body: []byte("<html><title>Forbidden</title></html>")}); err != nil {
		t.Fatalf("plain 403 classified as %v", err)
	}
	if err := Classify(&Response{StatusCode: http.StatusOK, Body: []byte("docs about Anubis and Proof of Work")}); err != nil {
		t.Fatalf("200 page classified as %v", err)
	}
}

// 真实质询页：解出的答案满足难度，提交地址带质询 id 与原页面。
func TestAnubisPassURL(t *testing.T) {
	body, err := os.ReadFile("../../testdata/netcup/anubis_403.html")
	if err != nil {
		t.Fatal(err)
	}
	pass, ok := AnubisPassURL(&Response{StatusCode: http.StatusForbidden, Body: body, URL: "https://www.netcup.com/en/server/vps"})
	if !ok {
		t.Fatal("challenge not solved")
	}
	parsed, err := url.Parse(pass)
	if err != nil || parsed.Host != "www.netcup.com" || parsed.Path != "/.within.website/x/cmd/anubis/api/pass-challenge" {
		t.Fatalf("pass url %q", pass)
	}
	query := parsed.Query()
	const randomData = "745c594c06f83326fb4308b2f7f93c8aad922fb9f32654eb44f058403c768bc3bc9e9d8a42be9b0bb48d59ebfffc8538d73f71f21288cfe54b9bb4139303eb27"
	sum := sha256.Sum256([]byte(randomData + query.Get("nonce")))
	if hash := hex.EncodeToString(sum[:]); hash != query.Get("response") || !strings.HasPrefix(hash, "000") {
		t.Fatalf("bad proof: nonce=%s response=%s", query.Get("nonce"), query.Get("response"))
	}
	if query.Get("id") != "01a274d6-695e-70e7-bb81-85f4547ed82a" || query.Get("redir") != "https://www.netcup.com/en/server/vps" {
		t.Fatalf("query %v", query)
	}
	if _, ok := AnubisPassURL(&Response{Body: []byte("<html>plain</html>"), URL: "https://x.test/"}); ok {
		t.Fatal("plain page must not yield a pass url")
	}
}

// Cloudflare 替源站回的 5xx 故障页（FlareSolverr 下状态码是 200）按站点 5xx 处理。
func TestClassifyCloudflareOriginError(t *testing.T) {
	err := Classify(&Response{StatusCode: http.StatusOK, URL: "https://portal.cloudnium.net/cart/", Body: []byte("<html><head><title>cloudnium.net | 504: Gateway time-out</title></head><body></body></html>")})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("got %v, want HTTPError 504", err)
	}
	for _, title := range []string{"Plans | 504: GB bandwidth", "Shop | VPS: 4 GB"} {
		if err := Classify(&Response{StatusCode: http.StatusOK, Body: []byte("<title>" + title + "</title>")}); err != nil {
			t.Fatalf("normal title %q misread: %v", title, err)
		}
	}
}
