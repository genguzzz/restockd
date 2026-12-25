package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// FlareSolverrClient 通过 FlareSolverr（真实浏览器）发请求，用于 Cloudflare 托管质询站点。
//
// 每次请求把会话 Cookie 带给浏览器，并把浏览器拿到的 Cookie（含 cf_clearance）与 UA 写回会话，
// 之后普通 HTTP 客户端即可复用 cf_clearance。cf_clearance 绑定出口 IP，因此浏览器必须走与原请求
// 相同的代理（见 egress.Client.Browser）。
type FlareSolverrClient struct {
	endpoint   string
	httpClient *http.Client
	maxTimeout time.Duration
	// slots 限制并发：每个请求在共享的 FlareSolverr 容器里开一个 Chrome 标签页，
	// 多个 Cloudflare 站点的 cf_clearance 同时过期时曾把标签页挤崩。
	slots chan struct{}
	// relay 让容器里的 FlareSolverr 能用宿主 127.0.0.1 上的代理（见 loopbackRelay）
	relay *loopbackRelay
}

// flareConcurrency 本进程同时交给 FlareSolverr 的请求数上限。
const flareConcurrency = 8

// flareBusyMark FlareSolverr 前面的浏览器池排不上队时的报错：请求没有发出。
const flareBusyMark = "FlareSolverr busy"

// minSolveTime 排队轮到时至少要剩这么多时间才值得开浏览器；不够就按没排上处理。
const minSolveTime = 30 * time.Second

// NewFlareSolverrClient endpoint 形如 http://127.0.0.1:8191。
func NewFlareSolverrClient(endpoint string, maxTimeout time.Duration) *FlareSolverrClient {
	return &FlareSolverrClient{
		endpoint:   strings.TrimRight(endpoint, "/") + "/v1",
		httpClient: &http.Client{Timeout: maxTimeout + 15*time.Second},
		maxTimeout: maxTimeout,
		slots:      make(chan struct{}, flareConcurrency),
		relay:      newLoopbackRelay(endpoint),
	}
}

type flareCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
	Expiry   float64 `json:"expiry,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
}

type flareRequest struct {
	Cmd        string        `json:"cmd"`
	URL        string        `json:"url"`
	MaxTimeout int64         `json:"maxTimeout"`
	Cookies    []flareCookie `json:"cookies,omitempty"`
	PostData   string        `json:"postData,omitempty"`
	Proxy      *flareProxy   `json:"proxy,omitempty"`
}

// flareProxy 浏览器不接受 URL 里的账号密码，需拆成单独字段。
type flareProxy struct {
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func toFlareProxy(proxyURL string) (*flareProxy, error) {
	if proxyURL == "" {
		return nil, nil
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil, errInvalidProxyURL
	}
	proxy := &flareProxy{}
	if parsed.User != nil {
		proxy.Username = parsed.User.Username()
		proxy.Password, _ = parsed.User.Password()
		parsed.User = nil
	}
	proxy.URL = parsed.String()
	return proxy, nil
}

type flareResponse struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Solution struct {
		URL       string            `json:"url"`
		Status    int               `json:"status"`
		Headers   map[string]string `json:"headers"`
		Response  string            `json:"response"`
		Cookies   []flareCookie     `json:"cookies"`
		UserAgent string            `json:"userAgent"`
	} `json:"solution"`
}

// Do 经 proxyURL（空为直连）用浏览器发请求。浏览器只能发 GET 与表单 POST，且不带自定义请求头：
// JSON 请求返回错误，调用方应先用 GET 过质询、再用普通客户端重发（见 egress.Client）。
// 连不上 FlareSolverr 等错误不包装原始网络错误，避免被出口层误判为出口故障。
func (c *FlareSolverrClient) Do(ctx context.Context, session *Session, req *Request, proxyURL string) (*Response, error) {
	resp, err := c.do(ctx, session, req, proxyURL)
	// 浏览器崩溃时请求没有结果：GET 重试一次（新开的浏览器）；POST 可能已提交，不重试。
	var crash *BrowserCrashError
	if errors.As(err, &crash) && req.Method != http.MethodPost && ctx.Err() == nil {
		return c.do(ctx, session, req, proxyURL)
	}
	return resp, err
}

// BrowserCrashError FlareSolverr 里的浏览器崩溃或断开（容器内存紧张时偶发），与站点无关。
type BrowserCrashError struct{ Message string }

func (e *BrowserCrashError) Error() string { return "flaresolverr: " + e.Message }

// BrowserBusyError 浏览器名额一直被占，调用方的时限内没排上。请求没有发出，不说明质询解不开。
type BrowserBusyError struct{ Waited time.Duration }

func (e *BrowserBusyError) Error() string {
	return fmt.Sprintf("flaresolverr: busy, no browser slot within %s", e.Waited.Round(time.Second))
}

// acquire 占一个浏览器名额；有空位立即拿到，否则最多等到 ctx 截止前 minSolveTime。
func (c *FlareSolverrClient) acquire(ctx context.Context) error {
	select {
	case c.slots <- struct{}{}:
		return nil
	default:
	}
	started := time.Now()
	var expired <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		timer := time.NewTimer(time.Until(deadline) - minSolveTime)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case c.slots <- struct{}{}:
		return nil
	case <-expired:
		return &BrowserBusyError{Waited: time.Since(started)}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// solveTimeout 交给 FlareSolverr 的时限：不超过调用方剩余时间，否则这边放弃后浏览器还在空跑、占着资源。
func (c *FlareSolverrClient) solveTimeout(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return max(time.Second, min(c.maxTimeout, time.Until(deadline)-2*time.Second))
	}
	return c.maxTimeout
}

// isBrowserCrash 判断 FlareSolverr 的报错是否来自浏览器进程崩溃 / 断开。
func isBrowserCrash(message string) bool {
	for _, mark := range []string{"invalid session id", "tab crashed", "Unable to receive message from renderer", "chrome not reachable", "disconnected: not connected to DevTools"} {
		if strings.Contains(message, mark) {
			return true
		}
	}
	return false
}

func (c *FlareSolverrClient) do(ctx context.Context, session *Session, req *Request, proxyURL string) (*Response, error) {
	if req.JSON != nil {
		return nil, fmt.Errorf("flaresolverr: json body not supported")
	}
	payload := flareRequest{Cmd: "request.get", URL: req.URL}
	if req.Method == http.MethodPost {
		payload.Cmd = "request.post"
		// FlareSolverr 构造表单提交时不把 '+' 还原为空格，须用 %20（如 SSH 公钥含空格）。
		payload.PostData = strings.ReplaceAll(req.Form.Encode(), "+", "%20")
	}
	proxy, err := toFlareProxy(c.relay.rewrite(proxyURL))
	if err != nil {
		return nil, err
	}
	payload.Proxy = proxy
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-c.slots }()
	payload.MaxTimeout = c.solveTimeout(ctx).Milliseconds()
	for _, cookie := range session.Cookies() {
		payload.Cookies = append(payload.Cookies, flareCookie{Name: cookie.Name, Value: cookie.Value})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	sent := time.Now()
	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: %v", err)
	}
	defer httpResp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: read: %v", err)
	}
	var parsed flareResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("flaresolverr: decode: %w", err)
	}
	if parsed.Status != "ok" && strings.Contains(parsed.Message, flareBusyMark) {
		return nil, &BrowserBusyError{Waited: time.Since(sent)}
	}
	if parsed.Status != "ok" && isBrowserCrash(parsed.Message) {
		return nil, &BrowserCrashError{Message: firstLine(parsed.Message)}
	}
	if parsed.Status != "ok" {
		return nil, fmt.Errorf("flaresolverr: %s", parsed.Message)
	}
	session.SetUserAgent(parsed.Solution.UserAgent)
	session.SetCookies(toHTTPCookies(parsed.Solution.Cookies))
	header := http.Header{}
	for key, value := range parsed.Solution.Headers {
		header.Set(key, value)
	}
	status := parsed.Solution.Status
	if status == 0 {
		status = http.StatusOK
	}
	resp := &Response{StatusCode: status, Header: header, Body: []byte(parsed.Solution.Response), URL: parsed.Solution.URL}
	return resp, Classify(resp)
}

func toHTTPCookies(cookies []flareCookie) []*http.Cookie {
	out := make([]*http.Cookie, 0, len(cookies))
	for _, cookie := range cookies {
		item := &http.Cookie{Name: cookie.Name, Value: cookie.Value, Path: cookie.Path, HttpOnly: cookie.HTTPOnly, Secure: cookie.Secure}
		exp := cookie.Expires
		if exp <= 0 {
			exp = cookie.Expiry
		}
		if exp > 0 {
			item.Expires = time.Unix(int64(exp), 0)
		}
		out = append(out, item)
	}
	return out
}

var chromePreBodyPattern = regexp.MustCompile(`(?is)^\s*<html[^>]*>\s*<head[^>]*>.*?</head>\s*<body[^>]*>\s*<pre[^>]*>(.*?)</pre>(?:\s*<div[^>]*class="json-formatter-container"[^>]*>.*?</div>)?\s*</body>\s*</html>\s*$`)

// UnwrapChromePre 识别并剥离 Chrome 打开 JSON / 纯文本接口时自动包裹的
// <html><head>...</head><body><pre>...</pre></body></html> 视图壳。
func UnwrapChromePre(body []byte) ([]byte, bool) {
	if len(body) == 0 || !bytes.Contains(body[:min(len(body), 512)], []byte("<pre")) {
		return nil, false
	}
	m := chromePreBodyPattern.FindSubmatch(body)
	if len(m) != 2 {
		return nil, false
	}
	return []byte(html.UnescapeString(string(m[1]))), true
}

// firstLine 取报错的第一行（FlareSolverr 把 Selenium 堆栈拼在后面，字面量 \n 分隔）。
func firstLine(message string) string {
	if i := strings.Index(message, `\n`); i >= 0 {
		message = message[:i]
	}
	if i := strings.IndexByte(message, '\n'); i >= 0 {
		message = message[:i]
	}
	return strings.TrimSpace(message)
}
