package api

import (
	"fmt"
	"testing"
	"time"
)

func TestLoginLimiterDropsExpiredIPs(t *testing.T) {
	l := newLoginLimiter()
	expired := time.Now().Add(-2 * loginWindow)
	for i := range 100 {
		l.failures[fmt.Sprintf("ip%d", i)] = []time.Time{expired}
	}
	// 没失败过的 IP 不留记录。
	if !l.allow("clean") || len(l.failures) != 100 {
		t.Fatalf("allow must not add entries, have %d", len(l.failures))
	}
	for range loginMaxFailures {
		if !l.allow("bad") {
			t.Fatal("blocked too early")
		}
		l.fail("bad")
	}
	if len(l.failures) != 1 {
		t.Fatalf("expired IPs must be dropped, have %d", len(l.failures))
	}
	if l.allow("bad") {
		t.Fatal("must be blocked after too many failures")
	}
	// 窗口内的清理不影响仍在计数的 IP。
	l.swept = expired
	l.fail("other")
	if l.allow("bad") || len(l.failures) != 2 {
		t.Fatalf("sweep must keep recent failures, have %d", len(l.failures))
	}
}
