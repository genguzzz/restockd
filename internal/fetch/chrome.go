package fetch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	fhttptrace "github.com/bogdanfinn/fhttp/httptrace"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

const maxCachedChromeClients = 64

var chromeMajorPattern = regexp.MustCompile(`Chrome/(\d+)`)

// ChromeClient 使用 Chrome TLS（uTLS）+ HTTP/2 指纹与标准浏览器请求头顺序发请求的抓取客户端。
// 用于 Cloudflare 保护站点：FlareSolverr 过质询拿到 cf_clearance 与 UA 后，本客户端按 UA 中的 Chrome
// 主版本号选择匹配的 TLS/H2 指纹直接复用 cf_clearance，避免每次请求都冷启动浏览器。
type ChromeClient struct {
	timeout  time.Duration
	proxyURL string

	mu      sync.Mutex
	clients map[chromeKey]tlsclient.HttpClient
}

type chromeKey struct {
	session    *Session
	profile    string
	noRedirect bool
}

// NewChromeClient 创建 Chrome 指纹抓取客户端；proxyURL 为空表示直连。
func NewChromeClient(timeout time.Duration, proxyURL string) *ChromeClient {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &ChromeClient{
		timeout:  timeout,
		proxyURL: proxyURL,
		clients:  map[chromeKey]tlsclient.HttpClient{},
	}
}

// Do 发送模拟 Chrome TLS/H2 指纹与请求头顺序的 HTTP 请求。
func (c *ChromeClient) Do(ctx context.Context, session *Session, req *Request) (*Response, error) {
	ua := DefaultUserAgent
	if session != nil && session.UserAgent() != "" {
		ua = session.UserAgent()
	}
	profileName, profile, major := matchChromeProfile(ua)
	client, err := c.clientFor(session, profileName, profile, req.NoRedirect)
	if err != nil {
		return nil, err
	}
	httpReq, err := buildChromeRequest(chromeTraceFirst(ctx), req, ua, major)
	if err != nil {
		return nil, err
	}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, c.markProxyDial(err)
	}
	defer httpResp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	finalURL := req.URL
	if httpResp.Request != nil && httpResp.Request.URL != nil {
		finalURL = httpResp.Request.URL.String()
	}
	resp := &Response{StatusCode: httpResp.StatusCode, Header: http.Header(httpResp.Header), Body: body, URL: finalURL}
	return resp, Classify(resp)
}

// CloseIdleConnections 关闭所有缓存客户端的空闲连接并清空缓存（出口被移除时调用）。
func (c *ChromeClient) CloseIdleConnections() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, client := range c.clients {
		client.CloseIdleConnections()
		delete(c.clients, key)
	}
}

// chromeTraceFirst 与 traceFirst 相同，但挂的是 fhttp 的 httptrace（tls-client 只认它），
// 使「请求写完」包含建连与 TLS 握手，提前量估算与 HTTPClient 口径一致。
func chromeTraceFirst(ctx context.Context) context.Context {
	probe := claimFirst(ctx)
	if probe == nil {
		return ctx
	}
	return fhttptrace.WithClientTrace(ctx, &fhttptrace.ClientTrace{
		WroteRequest:         func(fhttptrace.WroteRequestInfo) { probe.markWrote() },
		GotFirstResponseByte: probe.markFirstByte,
	})
}

// markProxyDial 把经代理时的拨号失败标记为 proxyconnect，与标准库 Transport 的错误形态一致。
// tls-client 自带代理拨号器，连不上代理只报 "dial"；配置了代理时所有拨号都指向代理本身，
// 不改写的话出口层（egress.proxyFault）会把代理故障误判为目标站点不可达，只按站点冷却。
func (c *ChromeClient) markProxyDial(err error) error {
	var opErr *net.OpError
	if c.proxyURL == "" || !errors.As(err, &opErr) || opErr.Op != "dial" {
		return err
	}
	proxyErr := &net.OpError{Op: "proxyconnect", Net: opErr.Net, Source: opErr.Source, Addr: opErr.Addr, Err: opErr.Err}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return &url.Error{Op: urlErr.Op, URL: urlErr.URL, Err: proxyErr}
	}
	return proxyErr
}

func (c *ChromeClient) clientFor(session *Session, profileName string, profile profiles.ClientProfile, noRedirect bool) (tlsclient.HttpClient, error) {
	key := chromeKey{session: session, profile: profileName, noRedirect: noRedirect}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.clients[key]; ok {
		return existing, nil
	}
	if len(c.clients) >= maxCachedChromeClients {
		for k, old := range c.clients {
			old.CloseIdleConnections()
			delete(c.clients, k)
		}
	}
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(profile),
		tlsclient.WithTimeoutMilliseconds(int(c.timeout.Milliseconds())),
	}
	if session != nil && session.Jar() != nil {
		opts = append(opts, tlsclient.WithCookieJar(&sessionJarAdapter{jar: session.Jar()}))
	}
	if noRedirect {
		opts = append(opts, tlsclient.WithNotFollowRedirects())
	}
	if c.proxyURL != "" {
		opts = append(opts, tlsclient.WithProxyUrl(c.proxyURL))
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("chrome client: %w", err)
	}
	c.clients[key] = client
	return client, nil
}

// matchChromeProfile 按 UA 中的 Chrome 主版本号匹配最接近的 TLS/H2 指纹配置。
func matchChromeProfile(ua string) (name string, profile profiles.ClientProfile, major int) {
	major = 152
	if m := chromeMajorPattern.FindStringSubmatch(ua); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			major = n
		}
	}
	switch {
	case major >= 154:
		return "chrome_154", profiles.Chrome_154, major
	case major >= 152:
		return "chrome_152", profiles.Chrome_152, major
	case major >= 150:
		return "chrome_150", profiles.Chrome_150, major
	case major >= 146:
		return "chrome_146", profiles.Chrome_146, major
	case major >= 144:
		return "chrome_144", profiles.Chrome_144, major
	case major >= 133:
		return "chrome_133", profiles.Chrome_133, major
	case major >= 131:
		return "chrome_131", profiles.Chrome_131, major
	case major >= 124:
		return "chrome_124", profiles.Chrome_124, major
	default:
		return "chrome_120", profiles.Chrome_120, major
	}
}

// greaseChars / greaseVersions Chromium 生成 sec-ch-ua 伪品牌（GREASE）用的字符与版本表，
// 以主版本号为种子确定性选取（components/embedder_support/user_agent_utils.cc）。
var (
	greaseChars    = []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	greaseVersions = []string{"8", "99", "24"}
	brandOrders    = [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
)

// chromeBrands 按 Chromium 的算法生成与浏览器逐字一致的 sec-ch-ua（Cloudflare 会校验它与 cf_clearance 签发时一致）。
// Linux UA 视为 FlareSolverr 的 Chromium（只有 Chromium 一个真实品牌），其余视为用户自己的 Google Chrome。
func chromeBrands(ua string, major int) string {
	grease := fmt.Sprintf(`"Not%sA%sBrand";v="%s"`, greaseChars[major%len(greaseChars)], greaseChars[(major+1)%len(greaseChars)], greaseVersions[major%len(greaseVersions)])
	chromium := fmt.Sprintf(`"Chromium";v="%d"`, major)
	if chromePlatform(ua) == `"Linux"` {
		brands := [2]string{}
		brands[major%2] = grease
		brands[(major+1)%2] = chromium
		return brands[0] + ", " + brands[1]
	}
	order := brandOrders[major%len(brandOrders)]
	brands := [3]string{}
	brands[order[0]] = grease
	brands[order[1]] = chromium
	brands[order[2]] = fmt.Sprintf(`"Google Chrome";v="%d"`, major)
	return strings.Join(brands[:], ", ")
}

func chromePlatform(ua string) string {
	switch {
	case strings.Contains(ua, "Macintosh"), strings.Contains(ua, "Mac OS X"):
		return `"macOS"`
	case strings.Contains(ua, "Windows"):
		return `"Windows"`
	default:
		return `"Linux"`
	}
}

func buildChromeRequest(ctx context.Context, req *Request, ua string, major int) (*fhttp.Request, error) {
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	contentType := ""
	switch {
	case req.Form != nil:
		body = strings.NewReader(req.Form.Encode())
		contentType = "application/x-www-form-urlencoded"
	case req.JSON != nil:
		body = bytes.NewReader(req.JSON)
		contentType = "application/json"
	}
	httpReq, err := fhttp.NewRequestWithContext(ctx, method, req.URL, body)
	if err != nil {
		return nil, err
	}

	isXHR := req.JSON != nil || strings.EqualFold(req.Header.Get("X-Requested-With"), "XMLHttpRequest")
	secSite := "none"
	if isXHR || method == http.MethodPost || sameOriginReferer(req.URL, req.Header.Get("Referer")) {
		secSite = "same-origin"
	}

	hdr := fhttp.Header{
		"sec-ch-ua":          {chromeBrands(ua, major)},
		"sec-ch-ua-mobile":   {"?0"},
		"sec-ch-ua-platform": {chromePlatform(ua)},
		"user-agent":         {ua},
		"accept-encoding":    {"gzip, deflate, br, zstd"},
		// 须与过质询的浏览器一致：FlareSolverr 把环境变量 LANG 原样作为 --accept-lang，
		// 部署时设 LANG=en-US,en（见 deploy/flaresolverr.compose.yml），浏览器即发出同一个值。
		"accept-language": {"en-US,en;q=0.9"},
		"sec-fetch-site":  {secSite},
	}
	var order []string
	if isXHR {
		hdr["accept"] = []string{"application/json, text/javascript, */*; q=0.01"}
		hdr["sec-fetch-mode"] = []string{"cors"}
		hdr["sec-fetch-dest"] = []string{"empty"}
		hdr["priority"] = []string{"u=1, i"}
		order = []string{
			"sec-ch-ua-platform", "user-agent", "accept", "sec-ch-ua", "content-type",
			"x-requested-with", "sec-ch-ua-mobile", "origin",
			"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "referer",
			"accept-encoding", "accept-language", "cookie", "priority",
		}
	} else {
		hdr["upgrade-insecure-requests"] = []string{"1"}
		hdr["accept"] = []string{"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"}
		hdr["sec-fetch-mode"] = []string{"navigate"}
		hdr["sec-fetch-user"] = []string{"?1"}
		hdr["sec-fetch-dest"] = []string{"document"}
		hdr["priority"] = []string{"u=0, i"}
		order = []string{
			"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform",
			"origin", "content-type", "upgrade-insecure-requests", "user-agent", "accept",
			"sec-fetch-site", "sec-fetch-mode", "sec-fetch-user", "sec-fetch-dest", "referer",
			"accept-encoding", "accept-language", "cookie", "priority",
		}
	}
	if contentType != "" {
		hdr["content-type"] = []string{contentType}
	}
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		if parsed, err := url.Parse(req.URL); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			hdr["origin"] = []string{parsed.Scheme + "://" + parsed.Host}
		}
	}
	for key, values := range req.Header {
		lk := strings.ToLower(key)
		hdr[lk] = append([]string(nil), values...)
		if !slices.Contains(order, lk) {
			order = append(order, lk)
		}
	}
	hdr[fhttp.HeaderOrderKey] = order
	hdr[fhttp.PHeaderOrderKey] = []string{":method", ":authority", ":scheme", ":path"}
	httpReq.Header = hdr
	return httpReq, nil
}

func sameOriginReferer(rawURL, referer string) bool {
	if referer == "" {
		return false
	}
	u, err1 := url.Parse(rawURL)
	r, err2 := url.Parse(referer)
	return err1 == nil && err2 == nil && strings.EqualFold(u.Host, r.Host)
}

// sessionJarAdapter 将标准库 http.CookieJar 桥接到 fhttp.CookieJar，实现跨跳转的 Cookie 读写同步。
type sessionJarAdapter struct {
	jar http.CookieJar
}

func (a *sessionJarAdapter) SetCookies(u *url.URL, cookies []*fhttp.Cookie) {
	if len(cookies) == 0 {
		return
	}
	out := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		out = append(out, &http.Cookie{
			Name:       c.Name,
			Value:      c.Value,
			Path:       c.Path,
			Domain:     c.Domain,
			Expires:    c.Expires,
			RawExpires: c.RawExpires,
			MaxAge:     c.MaxAge,
			Secure:     c.Secure,
			HttpOnly:   c.HttpOnly,
			SameSite:   http.SameSite(c.SameSite),
		})
	}
	a.jar.SetCookies(u, out)
}

func (a *sessionJarAdapter) Cookies(u *url.URL) []*fhttp.Cookie {
	src := a.jar.Cookies(u)
	if len(src) == 0 {
		return nil
	}
	out := make([]*fhttp.Cookie, 0, len(src))
	for _, c := range src {
		out = append(out, &fhttp.Cookie{Name: c.Name, Value: c.Value})
	}
	return out
}
