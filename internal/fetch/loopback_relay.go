package fetch

import (
	"io"
	"net"
	"net/url"
	"sync"
)

// loopbackRelay 让 Docker 里的 FlareSolverr 能用宿主 127.0.0.1 上的代理。
//
// 代理池节点（proxypool）和 xray local_proxies 的入站只监听 127.0.0.1，而 FlareSolverr 容器里的 127.0.0.1
// 是容器自己，经这类出口过质询会一直超时（ShanDun 经牛马云节点每次卡满 120 秒）。FlareSolverr 地址是本机
// 某个非回环地址（如 Docker 网桥 172.18.0.1）时，给每个回环代理在这个地址上开一个 TCP 转发，并把代理地址
// 改写过去。只监听 FlareSolverr 用的那个地址，不对外开放；FlareSolverr 在回环地址或别的机器上时不改写。
type loopbackRelay struct {
	host   string // 转发监听地址；空表示不需要转发
	mu     sync.Mutex
	relays map[string]string // 127.0.0.1:port → host:port
}

// newLoopbackRelay 按 FlareSolverr 地址（形如 http://172.18.0.1:8191）决定是否需要转发。
func newLoopbackRelay(endpoint string) *loopbackRelay {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return &loopbackRelay{}
	}
	ip := net.ParseIP(parsed.Hostname())
	if ip == nil || ip.IsLoopback() || !isLocalIP(ip) {
		return &loopbackRelay{}
	}
	return &loopbackRelay{host: ip.String(), relays: map[string]string{}}
}

func isLocalIP(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// rewrite 回环代理换成转发地址；其它代理（含空 = 直连）原样返回。开转发失败时返回原地址，交给 FlareSolverr 报错。
func (r *loopbackRelay) rewrite(proxyURL string) string {
	if r.host == "" || proxyURL == "" {
		return proxyURL
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return proxyURL
	}
	ip := net.ParseIP(parsed.Hostname())
	if parsed.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return proxyURL
	}
	target := net.JoinHostPort("127.0.0.1", parsed.Port())
	relayed, err := r.relayFor(target)
	if err != nil {
		return proxyURL
	}
	parsed.Host = relayed
	return parsed.String()
}

func (r *loopbackRelay) relayFor(target string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if addr, ok := r.relays[target]; ok {
		return addr, nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(r.host, "0"))
	if err != nil {
		return "", err
	}
	go serveRelay(listener, target)
	addr := listener.Addr().String()
	r.relays[target] = addr
	return addr, nil
}

// serveRelay 把每个连接原样转发到 target，直到进程退出。
func serveRelay(listener net.Listener, target string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			upstream, err := net.Dial("tcp", target)
			if err != nil {
				return
			}
			defer upstream.Close()
			done := make(chan struct{}, 2)
			pipe := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				if tcp, ok := dst.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
				done <- struct{}{}
			}
			go pipe(upstream, conn)
			go pipe(conn, upstream)
			<-done
			<-done
		}()
	}
}
