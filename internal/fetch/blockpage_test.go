package fetch

import (
	"errors"
	"net/http"
	"os"
	"testing"
)

// 云悠 WAF 拦截页（经 FlareSolverr 是 200，直连是 403）应识别为 BlockedError，好让出口层换出口。
func TestClassifyWAFBlockPage(t *testing.T) {
	body, err := os.ReadFile("../../testdata/yunyoo/waf_blocked.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		err = Classify(&Response{StatusCode: status, Body: body, URL: "https://yunyoo.cc/cart"})
		var blocked *BlockedError
		if !errors.As(err, &blocked) || blocked.Kind != "waf" {
			t.Fatalf("status %d: got %v, want BlockedError waf", status, err)
		}
	}
	empty, err := os.ReadFile("../../testdata/lowendrack/empty_page.html")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEmptyPage(&Response{StatusCode: http.StatusOK, Body: empty}) {
		t.Fatal("LowEndRack empty page not detected")
	}
	if err := Classify(&Response{StatusCode: http.StatusOK, Body: []byte("<html><head><title>Shop</title></head><body>ok</body></html>")}); err != nil {
		t.Fatalf("normal page classified as %v", err)
	}
	if err := Classify(&Response{StatusCode: http.StatusNoContent}); err != nil {
		t.Fatalf("empty 204 classified as %v", err)
	}
}
