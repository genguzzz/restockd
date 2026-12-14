package fetch

import (
	"errors"
	"net/http"
	"os"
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
