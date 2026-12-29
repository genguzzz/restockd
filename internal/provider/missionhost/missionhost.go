// Package missionhost 适配 Mission Host（missionhost.org，TecGuru 旗下）：Next.js 自研商店，田纳西家宽 IP 的 Proxmox VPS。
//
//   - 目录：GET /plans（Unmanaged）与 /plans?type=managed 页面里服务端渲染的 schema.org ItemList（JSON-LD），
//     每个套餐的名称、规格描述、月价与 offers.availability（InStock / SoldOut）；套餐号在 offers.url 的 plan 参数里。
//     /api/plans 有更细的规格但不带库存，所以不用。
//   - 登录：无密码，邮箱验证码。POST /api/auth/request-login {email, purpose:"checkout"} 发码（经 env.Mail 收），
//     POST /api/auth/verify-code {email, code} 返回 {session_token}。前端把 token 存 localStorage，
//     请求时放在 X-Session-Token 头；这里借 Cookie 罐持久化（合成 Cookie，见 tokenCookie）。GET /api/portal/me 校验。
//   - 锁单：POST /api/checkout（带 token）{plan_id, os, username, ssh_key, ...} 返回 {checkout_url}（Stripe 收银台），
//     不付款不扣钱。售罄时站点不看登录态直接回 503（「New VPS servers go to people on the waitlist first」），
//     401 为会话失效。站点没有算价接口，试下单只校验会话、参数与目录库存，不提交结账。
//
// 补货先发给候补名单（waitlist），邀请邮件里的 invite token 可经下单选项 invite 带上。
package missionhost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "missionhost"

// tokenCookie 会话里的合成 Cookie 名：站点前端把 session_token 存在 localStorage（tecguru_session_token）。
const tokenCookie = "missionhost_session_token"

// osImages 下单页可选系统（page chunk 里的常量），第一个是站点默认。
var osImages = []string{"Ubuntu 26.04 LTS", "Ubuntu 24.04 LTS"}

// usernamePattern / reservedUsernames 与下单页的登录用户名校验一致。
var (
	usernamePattern   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	reservedUsernames = []string{"root", "daemon", "bin", "sys", "sync", "games", "man", "lp", "mail", "news", "uucp", "proxy", "www-data", "backup", "list", "irc", "gnats", "nobody", "systemd-network", "systemd-resolve", "messagebus", "syslog", "sshd", "admin", "administrator"}
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Mission Host",
		Description:     "missionhost.org（Next.js 自研商店）：/plans 页 JSON-LD 监控库存，邮箱验证码登录（mailhub 收码），结账生成 Stripe 付款页",
		Caps:            provider.Capabilities{Catalog: true, Order: true, SessionCheck: true, Login: true, StatelessOrders: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: "types", Label: "套餐类型", Type: provider.FieldList, Default: "unmanaged,managed", Placeholder: "unmanaged,managed", Help: "unmanaged（自管）/ managed（代管，同配置更贵）"},
			{Key: "location", Label: "机房", Type: provider.FieldText, Default: "Tennessee, US", Help: "站点页面不写机房，按商家说明填（田纳西家宽 IP）"},
			{Key: "username", Label: "登录用户名", Type: provider.FieldText, Default: "ubuntu", Help: "VPS 的 SSH 用户名：小写字母开头，不能是 root 等系统名"},
			{Key: "ssh_key", Label: "默认 SSH 公钥", Type: provider.FieldText, Help: "下单必填（512MB 套餐没有 Claude connector 免密方式）；账号或关注规则的 SSH 公钥优先"},
		},
	}
}

// Provider Mission Host 实现。
type Provider struct {
	baseURL  string
	types    []string
	location string
	username string
	sshKey   string
}

var (
	_ provider.Orderer        = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Authenticator  = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	p := &Provider{
		baseURL:  cmp.Or(strings.TrimRight(site.BaseURL, "/"), "https://missionhost.org"),
		location: cmp.Or(strings.TrimSpace(site.Config["location"]), "Tennessee, US"),
		username: cmp.Or(strings.TrimSpace(site.Config["username"]), "ubuntu"),
		sshKey:   strings.TrimSpace(site.Config["ssh_key"]),
	}
	for _, kind := range provider.SplitList(cmp.Or(site.Config["types"], "unmanaged,managed")) {
		kind = strings.ToLower(kind)
		if kind != "unmanaged" && kind != "managed" {
			return nil, fmt.Errorf("missionhost: unknown plan type %q (unmanaged, managed)", kind)
		}
		if !slices.Contains(p.types, kind) {
			p.types = append(p.types, kind)
		}
	}
	return p, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- catalog ----

type ldOffer struct {
	Price         string `json:"price"`
	PriceCurrency string `json:"priceCurrency"`
	Availability  string `json:"availability"`
	URL           string `json:"url"`
}

type ldProduct struct {
	Type        string  `json:"@type"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Offers      ldOffer `json:"offers"`
}

type ldNode struct {
	Type            string   `json:"@type"`
	Name            string   `json:"name"`
	Graph           []ldNode `json:"@graph"`
	ItemListElement []struct {
		Item ldProduct `json:"item"`
	} `json:"itemListElement"`
}

var ldScript = regexp.MustCompile(`(?s)<script[^>]*type="application/ld\+json"[^>]*>(.*?)</script>`)

// parsePlans 从 /plans 页取 JSON-LD 里 ItemList 的商品（可能在顶层或 @graph 里）。
func parsePlans(body []byte) ([]ldProduct, error) {
	var out []ldProduct
	var visit func(node ldNode)
	visit = func(node ldNode) {
		if node.Type == "ItemList" {
			for _, element := range node.ItemListElement {
				if element.Item.Type == "Product" {
					out = append(out, element.Item)
				}
			}
		}
		for _, child := range node.Graph {
			visit(child)
		}
	}
	for _, match := range ldScript.FindAllSubmatch(body, -1) {
		var node ldNode
		if err := json.Unmarshal(match[1], &node); err != nil {
			continue
		}
		visit(node)
	}
	if len(out) == 0 {
		return nil, errors.New("no plan list (JSON-LD ItemList) in page")
	}
	return out, nil
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	out := domain.Catalog{Gateways: []string{"stripe"}}
	for _, kind := range p.types {
		path := "/plans"
		if kind == "managed" {
			path += "?type=managed"
		}
		resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path})
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("catalog %s: %w", kind, err)
		}
		if resp.StatusCode != http.StatusOK {
			return domain.Catalog{}, fmt.Errorf("catalog %s: http %d", kind, resp.StatusCode)
		}
		plans, err := parsePlans(resp.Body)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("catalog %s: %w", kind, err)
		}
		for _, plan := range plans {
			product, ok := p.product(plan, kind)
			if ok {
				out.Products = append(out.Products, product)
			}
		}
	}
	return out, nil
}

var (
	cpuPattern      = regexp.MustCompile(`(?i)(\d+)\s*vCPU`)
	ramPattern      = regexp.MustCompile(`(?i)([\d.]+)\s*(MiB|MB|GiB|GB)\s*RAM`)
	transferPattern = regexp.MustCompile(`(?i)([\d,.]+)\s*(GiB|GB|TiB|TB)\s*transfer`)
	diskPattern     = regexp.MustCompile(`(?i)([\d.]+)\s*(GiB|GB|TiB|TB)\s*(?:SSD|NVMe|disk)`)
)

func (p *Provider) product(plan ldProduct, kind string) (domain.Product, bool) {
	id := planID(plan.Offers.URL)
	if id == "" {
		return domain.Product{}, false
	}
	desc := plan.Description
	product := domain.Product{
		ID:       id,
		Group:    titleCase(kind),
		Category: []string{titleCase(kind) + " VPS"},
		Region:   cmp.Or(htmlutil.NormalizeRegion(p.location), p.location),
		Line:     "家宽 (Residential)",
		Name:     plan.Name,
		URL:      p.baseURL + "/order?plan_id=" + id,
		Specs: domain.Specs{
			RAMMB:     sizeMB(ramPattern.FindStringSubmatch(desc)),
			DiskGB:    sizeMB(diskPattern.FindStringSubmatch(desc)) / 1024,
			TrafficGB: sizeMB(transferPattern.FindStringSubmatch(desc)) / 1024,
			Location:  p.location,
			IPType:    "Residential IPv4",
			Extra:     map[string]string{"managed": strconv.FormatBool(kind == "managed")},
		},
		Stock:       stock(plan.Offers.Availability),
		OSTemplates: osChoices(),
	}
	if m := cpuPattern.FindStringSubmatch(desc); m != nil {
		product.Specs.CPU = m[1]
	}
	if amount, err := strconv.ParseFloat(plan.Offers.Price, 64); err == nil {
		product.Prices = []domain.Price{{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: int64(math.Round(amount * 100)), Currency: cmp.Or(plan.Offers.PriceCurrency, "USD")}}}
	}
	return product, true
}

// planID offers.url 形如 https://missionhost.org/order?plan=1（下单页实际用 plan_id）。
func planID(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	id := cmp.Or(parsed.Query().Get("plan_id"), parsed.Query().Get("plan"))
	if _, err := strconv.Atoi(id); err != nil {
		return ""
	}
	return id
}

// sizeMB 把「512 MiB」「1,000 GiB」「1 TiB」换成 MB；没匹配为 0。
func sizeMB(match []string) int {
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(strings.ReplaceAll(match[1], ",", ""), 64)
	if err != nil {
		return 0
	}
	switch strings.ToUpper(match[2][:1]) {
	case "G":
		value *= 1024
	case "T":
		value *= 1024 * 1024
	}
	return int(math.Round(value))
}

// stock schema.org availability：InStock / LimitedAvailability 可买，PreOrder 预售，SoldOut / OutOfStock 无货。
func stock(availability string) domain.Stock {
	state := availability[strings.LastIndex(availability, "/")+1:]
	zero := 0
	switch state {
	case "InStock", "LimitedAvailability", "OnlineOnly":
		return domain.Stock{Status: domain.StockIn, Reason: state}
	case "PreOrder", "PreSale", "BackOrder":
		return domain.Stock{Status: domain.StockPreorder, Reason: state}
	case "SoldOut", "OutOfStock":
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: state}
	case "Discontinued":
		return domain.Stock{Status: domain.StockClosed, Reason: state}
	default:
		return domain.Stock{Status: domain.StockUnknown, Reason: cmp.Or(state, "no availability")}
	}
}

func osChoices() []domain.Choice {
	out := make([]domain.Choice, 0, len(osImages))
	for _, image := range osImages {
		out = append(out, domain.Choice{Value: image, Label: image})
	}
	return out
}

func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ---- session ----

func sessionToken(session *fetch.Session) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(tokenCookie))
}

func saveSessionToken(session *fetch.Session, token string) {
	if session == nil || token == "" {
		return
	}
	session.SetCookies([]*http.Cookie{{Name: tokenCookie, Value: token, Path: "/", Expires: time.Now().Add(365 * 24 * time.Hour)}})
}

// CheckSession 实现 provider.SessionChecker：GET /api/portal/me。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	if sessionToken(env.Session) == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	var who map[string]any
	if err := p.call(ctx, env, http.MethodGet, "/api/portal/me", nil, &who); err != nil {
		return provider.SessionInfo{}, err
	}
	identity := ""
	for _, key := range []string{"email", "name", "id"} {
		if value, ok := who[key]; ok && value != nil && fmt.Sprint(value) != "" {
			identity = fmt.Sprint(value)
			break
		}
	}
	if identity == "" && env.Account != nil {
		identity = env.Account.Credentials.Username
	}
	return provider.SessionInfo{Identity: identity}, nil
}

// Login 实现 provider.Authenticator：邮箱验证码登录。站点没有密码，账号托管的密码只为满足引擎的「有凭据」判断，不会发送。
// 发码请求的 purpose 用 checkout（与下单页一致，发 6 位验证码；门户登录发的是魔法链接）。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	email := strings.TrimSpace(creds.Username)
	if !strings.Contains(email, "@") {
		return provider.SessionInfo{}, fmt.Errorf("%w: username must be the account email", provider.ErrLoginFailed)
	}
	if env.Mail == nil {
		return provider.SessionInfo{}, errors.New("login: email code needed but mailhub (settings.mail) is not configured")
	}
	sent := time.Now()
	if err := p.call(ctx, env, http.MethodPost, "/api/auth/request-login", map[string]string{"email": email, "purpose": "checkout"}, nil); err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: request code: %w", err)
	}
	code, err := env.Mail.WaitCode(ctx, email, sent)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: wait for email code: %w", err)
	}
	var verified struct {
		SessionToken string `json:"session_token"`
	}
	if err := p.call(ctx, env, http.MethodPost, "/api/auth/verify-code", map[string]string{"email": email, "code": code}, &verified); err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: verify code: %w", err)
	}
	if verified.SessionToken == "" {
		return provider.SessionInfo{}, errors.New("login: verify-code returned no session_token")
	}
	saveSessionToken(env.Session, verified.SessionToken)
	info, err := p.CheckSession(ctx, env)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	return info, nil
}

// ---- ordering ----

// checkoutPayload 与下单页提交给 /api/checkout 的字段一致。
type checkoutPayload struct {
	PlanID             int    `json:"plan_id"`
	Invite             string `json:"invite,omitempty"`
	SSHKey             string `json:"ssh_key,omitempty"`
	OS                 string `json:"os"`
	Hostname           string `json:"hostname,omitempty"`
	Username           string `json:"username"`
	AddBackups         bool   `json:"add_backups"`
	AddClaudeConnector bool   `json:"add_claude_connector"`
	SaveSSHKey         bool   `json:"save_ssh_key"`
}

// payload 组装结账参数。选项：username（登录用户名）、backups=1（自动备份，加价）、invite（候补邀请 token）。
// 系统不在可选列表里（如账号默认 Debian 13）时用站点默认系统，note 说明。
func (p *Provider) payload(spec domain.OrderSpec) (checkoutPayload, string, error) {
	id, err := strconv.Atoi(spec.ProductID)
	if err != nil || id <= 0 {
		return checkoutPayload{}, "", fmt.Errorf("%w: plan id %q is not a number", provider.ErrOrderRejected, spec.ProductID)
	}
	if cycle := cmp.Or(spec.Cycle, domain.CycleMonthly); cycle != domain.CycleMonthly {
		return checkoutPayload{}, "", fmt.Errorf("%w: only monthly billing is offered, not %s", provider.ErrOrderRejected, cycle)
	}
	if spec.Coupon != "" {
		return checkoutPayload{}, "", fmt.Errorf("%w: %s: the site has no coupon field at checkout", provider.ErrCouponInvalid, spec.Coupon)
	}
	note := ""
	os := strings.TrimSpace(spec.OS)
	if os == "" || !slices.Contains(osImages, os) {
		if os != "" {
			note = fmt.Sprintf("os %q not offered, using %s", os, osImages[0])
		}
		os = osImages[0]
	}
	username := strings.ToLower(strings.TrimSpace(cmp.Or(spec.Options["username"], p.username)))
	if !usernamePattern.MatchString(username) || slices.Contains(reservedUsernames, username) {
		return checkoutPayload{}, "", fmt.Errorf("%w: login username %q is invalid or reserved", provider.ErrOrderRejected, username)
	}
	key := strings.TrimSpace(cmp.Or(spec.SSHKey, p.sshKey))
	if !validSSHKeys(key) {
		return checkoutPayload{}, "", fmt.Errorf("%w: an SSH public key is required (account default or site config ssh_key)", provider.ErrOrderRejected)
	}
	backups := spec.Options["backups"] == "1" || strings.EqualFold(spec.Options["backups"], "true")
	return checkoutPayload{
		PlanID: id, Invite: strings.TrimSpace(spec.Options["invite"]), SSHKey: key, OS: os,
		Hostname: strings.TrimSpace(spec.Hostname), Username: username, AddBackups: backups,
	}, note, nil
}

var sshKeyType = regexp.MustCompile(`^(ssh-(rsa|ed25519)|ecdsa-sha2-nistp(256|384|521))$`)

// validSSHKeys 每一行都是「类型 base64」格式的公钥（站点允许多行）；私钥直接拒绝。
func validSSHKeys(value string) bool {
	if value == "" || strings.Contains(value, "PRIVATE KEY") {
		return false
	}
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !sshKeyType.MatchString(fields[0]) || !strings.HasPrefix(fields[1], "AAAA") {
			return false
		}
	}
	return true
}

// findProduct 在目录里找套餐（拿价格与库存）。
func (p *Provider) findProduct(ctx context.Context, env provider.Env, id string) (domain.Product, error) {
	catalog, err := p.Catalog(ctx, env)
	if err != nil {
		return domain.Product{}, err
	}
	for _, product := range catalog.Products {
		if product.ID == id {
			return product, nil
		}
	}
	return domain.Product{}, fmt.Errorf("%w: unknown plan %s", provider.ErrOrderRejected, id)
}

func monthly(product domain.Product) domain.Money {
	price, _ := product.PriceFor(domain.CycleMonthly)
	return price.Amount
}

// Quote 实现 provider.Orderer：站点没有算价接口，按目录月价（不含备份加价）。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	if _, _, err := p.payload(spec); err != nil {
		return domain.Quote{}, err
	}
	product, err := p.findProduct(ctx, env, spec.ProductID)
	if err != nil {
		return domain.Quote{}, err
	}
	total := monthly(product)
	return domain.Quote{Subtotal: total, Total: total}, nil
}

// PlaceOrder 实现 provider.Orderer。
//   - 试下单：校验参数与会话，读目录确认库存，不提交结账（结账会直接生成 Stripe 收银台）。
//   - 锁单：直接 POST /api/checkout（售罄由站点 503 告知，不先读目录，省一次往返），成功后返回收银台链接。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	payload, note, err := p.payload(spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if spec.DryRun {
		info, err := p.CheckSession(ctx, env)
		if err != nil {
			return domain.OrderResult{}, err
		}
		product, err := p.findProduct(ctx, env, spec.ProductID)
		if err != nil {
			return domain.OrderResult{}, err
		}
		if !product.Stock.Status.Orderable() {
			return domain.OrderResult{Total: monthly(product)}, fmt.Errorf("%w: plan %s is %s", provider.ErrOutOfStock, product.ID, product.Stock.Reason)
		}
		message := fmt.Sprintf("dry run: checkout not submitted; plan=%d os=%s username=%s backups=%t session=%s", payload.PlanID, payload.OS, payload.Username, payload.AddBackups, info.Identity)
		return domain.OrderResult{Total: monthly(product), Message: joinNotes(message, note)}, nil
	}
	if sessionToken(env.Session) == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	var resp struct {
		CheckoutURL string `json:"checkout_url"`
		OrderID     any    `json:"order_id"`
	}
	err = p.call(ctx, env, http.MethodPost, "/api/checkout", payload, &resp)
	env.Logger().Info("missionhost checkout", "plan", payload.PlanID, "os", payload.OS, "username", payload.Username, "invite", payload.Invite != "", "err", err)
	var apiErr *apiError
	switch {
	case errors.As(err, &apiErr) && apiErr.status == http.StatusServiceUnavailable:
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, apiErr.message)
	case errors.As(err, &apiErr) && apiErr.status >= 400 && apiErr.status < 500 && apiErr.status != http.StatusTooManyRequests:
		return domain.OrderResult{}, fmt.Errorf("%w: checkout: %w", provider.ErrOrderRejected, err)
	case err != nil:
		return domain.OrderResult{}, fmt.Errorf("checkout: %w", err)
	}
	payURL := strings.TrimSpace(resp.CheckoutURL)
	if payURL == "" {
		return domain.OrderResult{}, fmt.Errorf("%w: checkout returned no checkout_url", provider.ErrOrderRejected)
	}
	payURL = htmlutil.Resolve(p.baseURL+"/", payURL)
	result := domain.OrderResult{OrderID: orderID(resp.OrderID, payURL), PayURL: payURL,
		Message: joinNotes("Stripe checkout created; pay on the Stripe page", note)}
	// 价格只用于展示：结账已成功，读目录失败不影响结果。
	if product, err := p.findProduct(ctx, env, spec.ProductID); err == nil {
		result.Total = monthly(product)
	}
	return result, nil
}

var stripeSession = regexp.MustCompile(`cs_(?:live|test)_[A-Za-z0-9]+`)

// orderID 站点没有订单号时用 Stripe 收银台会话号（cs_live_…）标识这笔锁单。
func orderID(raw any, payURL string) string {
	if raw != nil && fmt.Sprint(raw) != "" {
		if number, ok := raw.(float64); ok {
			return strconv.FormatInt(int64(number), 10)
		}
		return fmt.Sprint(raw)
	}
	return stripeSession.FindString(payURL)
}

func joinNotes(parts ...string) string {
	out := parts[:0:0]
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "; ")
}

// ---- transport ----

// apiError 站点接口的错误响应 {"detail": "..."}（FastAPI 风格，detail 也可能是校验错误数组）。
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return fmt.Sprintf("http %d: %s", e.status, e.message) }

// call 发 JSON 请求（带会话 token），401 视为会话失效（登录接口除外）；out 非空时解码响应。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body any, out any) error {
	header := http.Header{"Accept": {"application/json"}, "Origin": {p.baseURL}, "Referer": {p.baseURL + "/order"}}
	if token := sessionToken(env.Session); token != "" && !strings.HasPrefix(path, "/api/auth/") {
		header.Set("X-Session-Token", token)
	}
	req := &fetch.Request{Method: method, URL: p.baseURL + path, Header: header}
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = encoded
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized && !strings.HasPrefix(path, "/api/auth/") {
		return provider.ErrSessionExpired
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var payload struct {
			Detail any `json:"detail"`
		}
		_ = json.Unmarshal(resp.Body, &payload)
		message := ""
		switch detail := payload.Detail.(type) {
		case string:
			message = detail
		case nil:
		default:
			encoded, _ := json.Marshal(detail)
			message = string(encoded)
		}
		if message == "" {
			message = strings.TrimSpace(string(resp.Body[:min(len(resp.Body), 200)]))
		}
		return &apiError{status: resp.StatusCode, message: message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}
