// Package api 提供 docs/api.md 描述的 JSON 接口、SSE 推送与内嵌前端静态资源。
package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/sso"
	"github.com/genguzzz/restockd/internal/store"
	"github.com/genguzzz/restockd/internal/updater"
)

const (
	sessionCookie = "restockd_session"
	sessionTTL    = 30 * 24 * time.Hour
	maxBodyBytes  = 1 << 20
)

// Server HTTP 处理器。
type Server struct {
	engine   *engine.Engine
	store    *store.Store
	log      *slog.Logger
	password string
	secret   []byte
	export   string
	static   fs.FS
	limiter  *loginLimiter
	public   *publicGate
	// users rate-limits ordinary-user endpoints (login polling, follow / unfollow).
	users   *publicGate
	updates *updater.Manager
	mux     *http.ServeMux
	sso     *sso.Handler
	// streamsDone 关闭后所有 SSE 连接收尾，见 CloseStreams。
	streamsDone chan struct{}
	closeOnce   sync.Once
}

// Options 构造参数。
type Options struct {
	Engine   *engine.Engine
	Store    *store.Store
	Log      *slog.Logger
	Password string
	// Static 前端构建产物（dist 目录）；为 nil 时只提供 API。
	Static fs.FS
	// Updates 版本检查与在线升级；为 nil 时只报告当前版本。
	Updates *updater.Manager
	// ExportToken 非空时开放 GET /api/export/credentials（Bearer 鉴权），供 mailhub 只读同步账号凭据。
	ExportToken string
	// SSO 可选的统一登录（OpenID Connect）；为空时不启用。
	SSO sso.Config
}

// New 构造服务并注册路由。会话签名密钥持久化在 settings 表，重启后登录态不失效。
func New(ctx context.Context, options Options) (*Server, error) {
	if options.Password == "" {
		return nil, errors.New("admin password is required")
	}
	secret, err := loadSecret(ctx, options.Store)
	if err != nil {
		return nil, err
	}
	server := &Server{engine: options.Engine, store: options.Store, log: options.Log, password: options.Password, secret: secret, export: options.ExportToken, static: options.Static, limiter: newLoginLimiter(), public: newPublicGate(), users: newPublicGate(), updates: options.Updates, mux: http.NewServeMux(), streamsDone: make(chan struct{})}
	if server.sso, err = sso.New(options.SSO, sso.Options{SignIn: server.signIn, Login: "/login"}); err != nil {
		return nil, err
	}
	server.routes()
	return server, nil
}

// CloseStreams 让所有 SSE 连接收尾；供 http.Server.RegisterOnShutdown 调用。
// Shutdown 会等在途请求处理完，而 SSE 只在客户端断开时才结束，不通知就只能等到关停超时。
func (s *Server) CloseStreams() {
	s.closeOnce.Do(func() { close(s.streamsDone) })
}

func loadSecret(ctx context.Context, st *store.Store) ([]byte, error) {
	var encoded string
	err := st.GetSetting(ctx, "auth_secret", &encoded)
	if err == nil {
		return hex.DecodeString(encoded)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return secret, st.PutSetting(ctx, "auth_secret", hex.EncodeToString(secret))
}

// ServeHTTP 实现 http.Handler。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	// No framing: the admin UI must not be embeddable (clickjacking on order / settings buttons).
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	if crossOriginWrite(r) {
		writeError(w, http.StatusForbidden, "cross-origin request refused")
		return
	}
	s.mux.ServeHTTP(w, r)
}

// crossOriginWrite reports a state-changing request sent by another site's page. SameSite=Lax cookies are
// still sent from sibling subdomains (same site), so writes also require the browser's Origin /
// Sec-Fetch-Site to match this host. Requests without those headers (curl, scripts) are not browsers
// riding the admin cookie and are allowed.
func crossOriginWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	return err != nil || !strings.EqualFold(parsed.Host, r.Host)
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /api/login", s.handleLogin)
	s.mux.Handle(sso.Path, s.sso)
	s.mux.Handle(sso.Path+"/", s.sso)
	s.mux.HandleFunc("POST /api/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/me", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": updater.Version})
	}))
	s.mux.HandleFunc("GET /api/providers", s.auth(s.handleProviders))
	s.mux.HandleFunc("GET /api/sites", s.auth(s.handleListSites))
	s.mux.HandleFunc("POST /api/sites", s.auth(s.handleSaveSite))
	s.mux.HandleFunc("PUT /api/sites/{id}", s.auth(s.handleSaveSite))
	s.mux.HandleFunc("DELETE /api/sites/{id}", s.auth(s.handleDeleteSite))
	s.mux.HandleFunc("POST /api/sites/{id}/poll", s.auth(s.handlePollSite))
	s.mux.HandleFunc("GET /api/sites/{id}/products", s.auth(s.handleListProducts))
	s.mux.HandleFunc("POST /api/sites/{id}/products/{product_id}/poll", s.auth(s.handlePollProduct))
	s.mux.HandleFunc("GET /api/sites/{id}/products/{product_id}/stock-history", s.auth(s.handleStockHistory))
	s.mux.HandleFunc("POST /api/sites/{id}/products/{product_id}/order", s.auth(s.handleOrderProduct))
	s.mux.HandleFunc("POST /api/sites/{id}/products/{product_id}/hide", s.auth(s.handleHideProduct(true)))
	s.mux.HandleFunc("POST /api/sites/{id}/products/{product_id}/unhide", s.auth(s.handleHideProduct(false)))
	s.mux.HandleFunc("GET /api/products", s.auth(s.handleListProducts))
	s.mux.HandleFunc("GET /api/stock-windows", s.auth(s.handleQueryStockWindows))
	// No login: sanitized restock statistics and availability (see public.go).
	s.mux.HandleFunc("GET /api/public/stock-windows", s.handlePublicStockWindows)
	s.mux.HandleFunc("GET /api/public/sla", s.handlePublicSLA)
	s.mux.HandleFunc("GET /api/sla", s.auth(s.handleSLA))
	s.mux.HandleFunc("GET /api/export/credentials", s.handleExportCredentials)
	s.mux.HandleFunc("DELETE /api/export/accounts/{id}", s.handleExportDeleteAccount)
	s.mux.HandleFunc("GET /api/accounts", s.auth(s.handleListAccounts))
	s.mux.HandleFunc("POST /api/accounts", s.auth(s.handleSaveAccount))
	s.mux.HandleFunc("PUT /api/accounts/{id}", s.auth(s.handleSaveAccount))
	s.mux.HandleFunc("DELETE /api/accounts/{id}", s.auth(s.handleDeleteAccount))
	s.mux.HandleFunc("POST /api/accounts/{id}/cookies", s.auth(s.handleSetCookies))
	s.mux.HandleFunc("POST /api/accounts/{id}/check", s.auth(s.handleCheckAccount))
	s.mux.HandleFunc("POST /api/accounts/{id}/login", s.auth(s.handleLoginAccount))
	s.mux.HandleFunc("POST /api/accounts/{id}/verify-phone", s.auth(s.handleVerifyPhone))
	s.mux.HandleFunc("GET /api/watches", s.auth(s.handleListWatches))
	s.mux.HandleFunc("POST /api/watches", s.auth(s.handleSaveWatch))
	s.mux.HandleFunc("PUT /api/watches/{id}", s.auth(s.handleSaveWatch))
	s.mux.HandleFunc("DELETE /api/watches/{id}", s.auth(s.handleDeleteWatch))
	s.mux.HandleFunc("POST /api/watches/{id}/quote", s.auth(s.handleQuote))
	s.mux.HandleFunc("POST /api/watches/{id}/order", s.auth(s.handleOrder))
	s.mux.HandleFunc("GET /api/orders", s.auth(s.handleListOrders))
	s.mux.HandleFunc("POST /api/orders/{id}/cancel", s.auth(s.handleCancelOrder))
	s.mux.HandleFunc("POST /api/orders/{id}/pay-qr", s.auth(s.handleRefreshOrderPayQR))
	s.mux.HandleFunc("GET /api/orders/{id}/pay-qr.png", s.auth(s.handleOrderPayQRPNG))
	s.mux.HandleFunc("GET /api/events", s.auth(s.handleListEvents))
	s.mux.HandleFunc("GET /api/stream", s.auth(s.handleStream))
	s.mux.HandleFunc("GET /api/challenges", s.auth(s.handleListChallenges))
	s.mux.HandleFunc("POST /api/challenges/{id}/solve", s.auth(s.handleSolveChallenge))
	s.mux.HandleFunc("POST /api/challenges/{id}/cancel", s.auth(s.handleCancelChallenge))
	s.mux.HandleFunc("GET /api/settings", s.auth(s.handleGetSettings))
	s.mux.HandleFunc("PUT /api/settings", s.auth(s.handlePutSettings))
	s.mux.HandleFunc("POST /api/settings/test-notify", s.auth(s.handleTestNotify))
	s.mux.HandleFunc("POST /api/egress/{id}/test", s.auth(s.handleTestEgress))
	s.proxyPoolRoutes()
	s.mux.HandleFunc("GET /api/stats", s.auth(s.handleStats))
	s.mux.HandleFunc("GET /api/update", s.auth(s.handleUpdate))
	s.mux.HandleFunc("POST /api/update/check", s.auth(s.handleUpdateCheck))
	s.mux.HandleFunc("POST /api/update/apply", s.auth(s.handleUpdateApply))
	s.userRoutes()
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "not found") })
	s.mux.HandleFunc("/", s.handleStatic)
}

// ---- auth ----

func (s *Server) sign(expires int64) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(strconv.FormatInt(expires, 10)))
	return strconv.FormatInt(expires, 10) + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) validSession(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	expiresText, _, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return false
	}
	expires, err := strconv.ParseInt(expiresText, 10, 64)
	if err != nil || time.Now().Unix() > expires {
		return false
	}
	return hmac.Equal([]byte(cookie.Value), []byte(s.sign(expires)))
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validSession(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		s.engine.TouchViewer() // 有人在用管理界面：无关注站点提速并立即刷新
		next(w, r)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.limiter.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts, try later")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Password), []byte(s.password)) != 1 {
		s.limiter.fail(ip)
		writeError(w, http.StatusUnauthorized, "wrong password")
		return
	}
	s.limiter.reset(ip)
	_ = s.signIn(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// signIn 写入管理员会话 Cookie。
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) error {
	expires := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s.sign(expires.Unix()), Path: "/", Expires: expires, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	return nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// clientIP is the caller's address for rate limiting. Behind the local reverse proxy (loopback peer) it is
// the proxy's X-Real-IP; otherwise the header is ignored so direct callers cannot spoof it. Without this,
// every request behind nginx shares 127.0.0.1 and one visitor's failed logins would lock everyone out.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if real := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); real != nil {
			return real.String()
		}
	}
	return host
}

// loginLimiter 每 IP 15 分钟内最多 8 次失败。
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	swept    time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{failures: map[string][]time.Time{}}
}

const (
	loginWindow      = 15 * time.Minute
	loginMaxFailures = 8
)

func (l *loginLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(ip)) < loginMaxFailures
}

// prune 去掉该 IP 已过期的失败记录，一条不剩时删除整项；调用方持锁。
func (l *loginLimiter) prune(ip string) []time.Time {
	recent := l.failures[ip][:0]
	for _, at := range l.failures[ip] {
		if time.Since(at) < loginWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) == 0 {
		delete(l.failures, ip)
		return nil
	}
	l.failures[ip] = recent
	return recent
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// 失败后不再来的 IP 不会触发自己的清理：每个窗口顺带清一遍全部。
	if time.Since(l.swept) >= loginWindow {
		for other := range l.failures {
			l.prune(other)
		}
		l.swept = time.Now()
	}
	l.failures[ip] = append(l.failures[ip], time.Now())
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.failures, ip)
	l.mu.Unlock()
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	return true
}

// writeErr 按错误类别映射状态码：不存在 404，参数 / 前提不满足 400，锁单进行中 / 重复下单 409，站点侧失败 502，其余 500。
func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, engine.ErrInvalid), errors.Is(err, engine.ErrNoCredentials), errors.Is(err, engine.ErrNoAuthenticator),
		errors.Is(err, engine.ErrNoAccount), errors.Is(err, engine.ErrPoolEmpty), errors.Is(err, engine.ErrNoOrderer), errors.Is(err, provider.ErrNotSupported):
		status = http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, engine.ErrOrderInFlight), errors.Is(err, engine.ErrDuplicateOrder):
		status = http.StatusConflict
	case errors.Is(err, engine.ErrUpstream):
		status = http.StatusBadGateway
	}
	writeError(w, status, err.Error())
}

func queryInt(r *http.Request, key string, fallback int) int {
	value, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil {
		return fallback
	}
	return value
}
