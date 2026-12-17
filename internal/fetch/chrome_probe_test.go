package fetch

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tlsclient "github.com/bogdanfinn/tls-client"
)

// slowConnectProxy 每次 CONNECT 都拖延 delay 才应答的 HTTP 代理，返回代理地址。
func slowConnectProxy(t *testing.T, delay time.Duration) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		time.Sleep(delay)
		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func(r *bufio.Reader) { _, _ = io.Copy(upstream, r) }(buffered.Reader)
		_, _ = io.Copy(conn, upstream)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}

// 经 HTTP 代理时 CONNECT 不能算作站点请求：抵达耗时要含隧道与 TLS 建立；连接复用后则不再含。
func TestChromeProbeArrivalViaProxy(t *testing.T) {
	const connectDelay = 300 * time.Millisecond
	for _, http2 := range []bool{false, true} {
		name, wantProto := "HTTP/1.1", 1
		if http2 {
			name, wantProto = "HTTP/2", 2
		}
		t.Run(name, func(t *testing.T) {
			proto := make(chan int, 2)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proto <- r.ProtoMajor
				_, _ = w.Write([]byte("ok"))
			}))
			server.EnableHTTP2 = http2
			server.StartTLS()
			defer server.Close()

			proxyURL := slowConnectProxy(t, connectDelay)
			client := NewChromeClient(5*time.Second, proxyURL)
			// 测试站点用自签证书：预先放入一个跳过校验、其余配置相同的客户端。
			profileName, profile, _ := matchChromeProfile(DefaultUserAgent)
			insecure, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
				tlsclient.WithClientProfile(profile), tlsclient.WithProxyUrl(proxyURL), tlsclient.WithInsecureSkipVerify())
			if err != nil {
				t.Fatal(err)
			}
			client.clients[chromeKey{profile: profileName}] = insecure

			arrival := func() time.Duration {
				t.Helper()
				ctx, probe := WithProbe(context.Background())
				if _, err := client.Do(ctx, nil, &Request{URL: server.URL}); err != nil {
					t.Fatal(err)
				}
				if got := <-proto; got != wantProto {
					t.Fatalf("protocol HTTP/%d, want HTTP/%d", got, wantProto)
				}
				value, ok := probe.Arrival()
				if !ok {
					t.Fatal("probe recorded nothing")
				}
				return value
			}
			if got := arrival(); got < connectDelay {
				t.Fatalf("new connection arrival %s, want at least the CONNECT delay %s", got, connectDelay)
			}
			if got := arrival(); got >= connectDelay {
				t.Fatalf("reused connection arrival %s, want below %s", got, connectDelay)
			}
		})
	}
}

// 连不上 HTTP 代理时与标准库一致报 proxyconnect，出口层据此冷却整个代理，而不是当成单个站点连不上。
func TestChromeProxyDialFailureIsProxyConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + listener.Addr().String()
	listener.Close()
	op := func(proxyURL, target string) string {
		_, err := NewChromeClient(5*time.Second, proxyURL).Do(context.Background(), nil, &Request{URL: target})
		var opErr *net.OpError
		if !errors.As(err, &opErr) {
			t.Fatalf("want *net.OpError, got %T %v", err, err)
		}
		return opErr.Op
	}
	if got := op(dead, "https://127.0.0.1:1/"); got != "proxyconnect" {
		t.Fatalf("dead proxy Op = %q, want proxyconnect", got)
	}
	if got := op("", dead); got != "dial" {
		t.Fatalf("direct dial Op = %q, want dial", got)
	}
}
