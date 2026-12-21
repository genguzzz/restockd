package fetch

import (
	"bufio"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestLoopbackRelayOnlyForLocalNonLoopbackEndpoint(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:8191", "http://flaresolverr:8191", "http://203.0.113.9:8191"} {
		if relay := newLoopbackRelay(endpoint); relay.rewrite("socks5://127.0.0.1:1080") != "socks5://127.0.0.1:1080" {
			t.Fatalf("%s must not rewrite proxies", endpoint)
		}
	}
}

func TestLoopbackRelayForwards(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			return
		}
		line, _ := bufio.NewReader(conn).ReadString('\n')
		_, _ = conn.Write([]byte("echo " + line))
		conn.Close()
	}()

	// 测试里没有 Docker 网桥：直接指定监听地址
	relay := &loopbackRelay{host: "127.0.0.1", relays: map[string]string{}}
	_, port, _ := net.SplitHostPort(echo.Addr().String())
	rewritten := relay.rewrite("socks5://user:pass@127.0.0.1:" + port)
	parsed, err := url.Parse(rewritten)
	if err != nil || parsed.Port() == port || parsed.User.Username() != "user" {
		t.Fatalf("unexpected rewrite %q", rewritten)
	}
	if again := relay.rewrite("socks5://127.0.0.1:" + port); !strings.HasSuffix(again, parsed.Host) {
		t.Fatalf("relay must be reused: %q vs %q", again, rewritten)
	}
	if other := relay.rewrite("socks5://172.18.0.1:10890"); other != "socks5://172.18.0.1:10890" {
		t.Fatalf("non-loopback proxy changed: %q", other)
	}

	conn, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("hi\n"))
	reply, _ := bufio.NewReader(conn).ReadString('\n')
	if reply != "echo hi\n" {
		t.Fatalf("reply %q", reply)
	}
}
