package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// 探针只记第一个请求：抵达耗时 = 开始到写完请求 + 首字节往返的一半。
func TestProbeArrival(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			time.Sleep(200 * time.Millisecond) // 首个请求往返 ≈ 200ms → 单程 ≈ 100ms
		} else {
			time.Sleep(time.Second)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()
	client, _ := NewHTTPClient(5*time.Second, "")
	session, _ := NewSession(server.URL, nil, "")

	ctx, probe := WithProbe(context.Background())
	if _, ok := probe.Arrival(); ok {
		t.Fatal("no request yet")
	}
	time.Sleep(50 * time.Millisecond) // 本地准备耗时也算进去
	for range 2 {
		if _, err := client.Do(ctx, session, &Request{URL: server.URL}); err != nil {
			t.Fatal(err)
		}
	}
	arrival, ok := probe.Arrival()
	if !ok || arrival < 150*time.Millisecond || arrival > 300*time.Millisecond {
		t.Fatalf("arrival %s ok=%t, want ≈ 50ms + 100ms and the second request ignored", arrival, ok)
	}
	// 没有探针的请求照常工作。
	if _, err := client.Do(context.Background(), session, &Request{URL: server.URL}); err != nil {
		t.Fatal(err)
	}
}
