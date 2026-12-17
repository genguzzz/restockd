package usvps24

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
)

var _ provider.PayQRResolver = (*Provider)(nil)

type invoiceListItem struct {
	ID         int64  `json:"id"`
	Number     string `json:"number"`
	Status     string `json:"status"`
	TotalCents int64  `json:"total_cents"`
	Currency   string `json:"currency"`
	CreatedAt  string `json:"created_at"`
}

type invoiceShowProps struct {
	Errors  map[string]any `json:"errors"`
	Invoice struct {
		ID         int64  `json:"id"`
		Number     string `json:"number"`
		Status     string `json:"status"`
		TotalCents int64  `json:"total_cents"`
		Currency   string `json:"currency"`
	} `json:"invoice"`
	Gateways []string `json:"gateways"`
	Flash    struct {
		Success string `json:"success"`
		Error   string `json:"error"`
	} `json:"flash"`
}

// invoiceLookupSlack 反查账单时，创建时间允许超出下单起止时间的余量（站点时钟误差）。
const invoiceLookupSlack = 3 * time.Minute

// lookupInvoiceID 结算后直接跳到外部收银台时拿不到账单号，从 /invoices 列表补齐。
// 配错账单会让用户付错或取消错，所以条件从严：金额与币种一致、在下单期间创建、没被其他订单占用，且只有一张；
// 缺任何一项依据都返回空。不按状态筛选：两张同价账单付掉一张后，剩下那张不能被当成唯一匹配。
func (p *Provider) lookupInvoiceID(ctx context.Context, env provider.Env, req provider.PayQRRequest) string {
	total := req.Result.Total
	if total.Cents <= 0 || req.PlacedFrom.IsZero() || req.PlacedTo.IsZero() {
		return ""
	}
	page, err := p.getPage(ctx, env, "/invoices")
	if err != nil || page.Component == "Auth/Login" {
		return ""
	}
	var rawProps struct {
		Invoices json.RawMessage `json:"invoices"`
	}
	if err := json.Unmarshal(page.Props, &rawProps); err != nil || len(rawProps.Invoices) == 0 {
		return ""
	}
	from, to := req.PlacedFrom.Add(-invoiceLookupSlack), req.PlacedTo.Add(invoiceLookupSlack)
	found := ""
	for _, item := range decodeInvoiceList(rawProps.Invoices) {
		id := strconv.FormatInt(item.ID, 10)
		if item.ID <= 0 || id == found || item.TotalCents != total.Cents {
			continue
		}
		if total.Currency != "" && item.Currency != "" && !strings.EqualFold(item.Currency, total.Currency) {
			continue
		}
		if !createdWithin(item.CreatedAt, from, to) || slices.Contains(req.KnownInvoiceIDs, id) {
			continue
		}
		if found != "" {
			return "" // 不止一张，分不清是哪张
		}
		found = id
	}
	return found
}

// siteZone 站点返回不带时区的时间时，除 UTC 外再按北京时间判断一次。
var siteZone = time.FixedZone("CST", 8*3600)

func createdWithin(raw string, from, to time.Time) bool {
	raw = strings.TrimSpace(raw)
	within := func(t time.Time) bool { return !t.Before(from) && !t.After(to) }
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return within(t)
	}
	for _, layout := range []string{time.DateTime, "2006-01-02T15:04:05"} {
		for _, zone := range []*time.Location{time.UTC, siteZone} {
			if t, err := time.ParseInLocation(layout, raw, zone); err == nil && within(t) {
				return true
			}
		}
	}
	return false
}

func decodeInvoiceList(raw json.RawMessage) []invoiceListItem {
	var list []invoiceListItem
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	var paged struct {
		Data []invoiceListItem `json:"data"`
	}
	if json.Unmarshal(raw, &paged) == nil {
		return paged.Data
	}
	return nil
}

// ResolvePayQRs 实现 provider.PayQRResolver：通过 USVPS24 账单页 /invoices/{id} 发起
// qianjimiao.alipay / qianjimiao.wechat 等扫码收银台请求并提取原生支付二维码，并回传补齐的 InvoiceID。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (res provider.PayQRResolution, err error) {
	invoiceID := strings.TrimSpace(req.Result.InvoiceID)
	if invoiceID == "" && req.Result.PayURL != "" {
		if m := invoiceURLPattern.FindStringSubmatch(req.Result.PayURL); m != nil {
			invoiceID = m[1]
		}
	}
	if invoiceID == "" {
		invoiceID = p.lookupInvoiceID(ctx, env, req)
	}
	defer func() { res.InvoiceID = invoiceID }() // 提码失败也回填账单号，之后才能取消订单

	userGateway := strings.TrimSpace(req.Gateway)
	gateway := cmp.Or(userGateway, strings.TrimSpace(req.OrderGateway))
	// 已有的码过期后不能再复用下单时的链接，要从账单页重新发起支付。
	expired := slices.ContainsFunc(req.Result.PayQRs, func(qr domain.PayQR) bool {
		return !qr.ExpiresAt.IsZero() && qr.ExpiresAt.Before(time.Now())
	})
	reusable := userGateway == "" && !expired && isReusableExternalCashier(req.Result.PayURL, p.baseURL)

	// 先看账单状态：已付清或已取消的账单不再给二维码。
	path := "/invoices/" + invoiceID
	var page *pageData
	var props invoiceShowProps
	if invoiceID != "" {
		page, err = p.loadInvoice(ctx, env, path, &props)
		if err != nil && (!reusable || errors.Is(err, provider.ErrSessionExpired) || errors.Is(err, provider.ErrInvoicePaid) || errors.Is(err, provider.ErrInvoiceClosed)) {
			return res, err
		}
	}

	// 若未指定切换新网关且下单时已拿到非 Stripe 的外部托管收银台 URL（如钱迹猫），直接拉该页提码，避免重复 POST /pay 触发 paymentPending 冲突
	if reusable {
		if qrs, err := p.extractCashierURL(ctx, env, req.Result.PayURL, "qianjimiao", launchOne); err == nil && len(qrs) > 0 {
			return provider.PayQRResolution{QRs: qrs}, nil
		}
	}

	if page == nil {
		return provider.PayQRResolution{QRs: payqr.FallbackFromPayURL(req.Result.PayURL, p.baseURL, userGateway)}, nil
	}
	if userGateway == "" && !expired && gateway != "" && payqr.SanitizeHTTPURL(req.Result.PayURL) != "" && !payqr.SameOrigin(req.Result.PayURL, p.baseURL) {
		// 下单时指定了支付方式且已拿到它的收银台链接：沿用，不改账单的支付方式。
		return provider.PayQRResolution{QRs: payqr.FallbackFromPayURL(req.Result.PayURL, p.baseURL, gateway)}, nil
	}

	target := pickUSVPS24QRGateway(gateway, props.Gateways)
	if target == "" {
		return provider.PayQRResolution{
			QRs: payqr.FallbackFromPayURL(cmp.Or(req.Result.PayURL, p.baseURL+path), p.baseURL, gateway),
		}, nil
	}

	resp, err := p.postInvoicePay(ctx, env, path, target, page.Version)
	if err != nil {
		return provider.PayQRResolution{}, err
	}
	if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode != http.StatusConflict {
		return provider.PayQRResolution{}, fmt.Errorf("invoice pay http %d", resp.StatusCode)
	}

	// Inertia 外跳到外部收银台（钱迹猫 / Stripe）或同源收银台页 /payment/qianjimiao/checkout/{id}
	if location := strings.TrimSpace(resp.Header.Get("X-Inertia-Location")); location != "" {
		resolved := resolveAgainst(p.baseURL, location)
		if payqr.SameOrigin(resolved, p.baseURL) && strings.Contains(strings.ToLower(resolved), "/login") {
			return provider.PayQRResolution{}, provider.ErrSessionExpired
		}
		mode := launchOne
		if gateway == "" {
			mode = launchAll
		}
		qrs, extErr := p.extractCashierURL(ctx, env, resolved, target, mode)
		if extErr != nil {
			return provider.PayQRResolution{}, extErr
		}
		return provider.PayQRResolution{QRs: qrs}, nil
	}

	if qrs := payqr.ExtractFromResponse(resp.URL, resp.Body, p.baseURL, target); len(qrs) > 0 {
		return provider.PayQRResolution{QRs: qrs}, nil
	}

	// 检查 Inertia 错误提示或登录重定向
	if p2, parseErr := ParsePage(resp.Body); parseErr == nil {
		if p2.Component == "Auth/Login" {
			return provider.PayQRResolution{}, provider.ErrSessionExpired
		}
		var errProps struct {
			Errors map[string]any `json:"errors"`
			Flash  struct {
				Error string `json:"error"`
			} `json:"flash"`
		}
		_ = json.Unmarshal(p2.Props, &errProps)
		if msg := cmp.Or(first(laravelErrors(errProps.Errors)), errProps.Flash.Error); msg != "" {
			return provider.PayQRResolution{}, fmt.Errorf("usvps24 pay (%s): %s", target, msg)
		}
	}

	return provider.PayQRResolution{
		QRs: payqr.FallbackFromPayURL(cmp.Or(req.Result.PayURL, p.baseURL+path), p.baseURL, target),
	}, nil
}

// loadInvoice 读取账单页；账单已付清或已取消时返回对应错误。
func (p *Provider) loadInvoice(ctx context.Context, env provider.Env, path string, props *invoiceShowProps) (*pageData, error) {
	page, err := p.getPage(ctx, env, path)
	if err != nil {
		return nil, err
	}
	if page.Component == "Auth/Login" {
		return nil, provider.ErrSessionExpired
	}
	if err := json.Unmarshal(page.Props, props); err != nil {
		return nil, fmt.Errorf("decode invoice: %w", err)
	}
	switch status := strings.ToLower(props.Invoice.Status); status {
	case "", "unpaid":
		return page, nil
	case "paid":
		return nil, fmt.Errorf("%w: 账单 %s 已付清", provider.ErrInvoicePaid, strings.TrimPrefix(path, "/invoices/"))
	case "cancelled", "canceled", "refunded", "expired", "void", "voided":
		return nil, fmt.Errorf("%w: 账单 %s 状态为 %s", provider.ErrInvoiceClosed, strings.TrimPrefix(path, "/invoices/"), status)
	default:
		env.Logger().Warn("usvps24 unknown invoice status, treating as payable", "path", path, "status", status)
		return page, nil
	}
}

func (p *Provider) postInvoicePay(ctx context.Context, env provider.Env, invoicePath, gateway, version string) (*fetch.Response, error) {
	body, err := json.Marshal(map[string]any{
		"gateway":           gateway,
		"accept_cross_only": false,
	})
	if err != nil {
		return nil, err
	}
	header := http.Header{
		"X-Requested-With":  {"XMLHttpRequest"},
		"Accept":            {"text/html, application/xhtml+xml"},
		"X-Inertia":         {"true"},
		"X-Inertia-Version": {version},
		"Referer":           {p.baseURL + invoicePath},
	}
	if token := xsrfToken(env.Session); token != "" {
		header.Set("X-XSRF-TOKEN", token)
	}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method:     http.MethodPost,
		URL:        p.baseURL + invoicePath + "/pay",
		JSON:       body,
		Header:     header,
		NoRedirect: true,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419 {
		return nil, provider.ErrSessionExpired
	}
	return resp, nil
}

type launchForm struct {
	Action  string
	Channel string
	Gateway string
	Values  url.Values
}

// launchMode 遇到同源钱迹猫收银台页时怎么提交 launch 表单。
type launchMode int

const (
	launchOne  launchMode = iota // 只提交 gateway 对应的通道
	launchAll                    // 支付宝、微信各提交一次
	launchNone                   // 不再提交：已经提交过，又被退回收银台页
)

// errLaunchRejected 提交支付通道后被站点退回收银台页（通道维护、重复提交等）。不能再提交，否则会反复创建支付单。
var errLaunchRejected = errors.New("收银台没有受理这个支付通道")

func (p *Provider) extractCashierURL(ctx context.Context, env provider.Env, targetURL, gateway string, mode launchMode) ([]domain.PayQR, error) {
	if targetURL == "" {
		return nil, nil
	}
	// 直接为原生扫码协议或 qr.alipay.com：无需发起 HTTP 请求
	if direct := payqr.FallbackFromPayURL(targetURL, p.baseURL, gateway); len(direct) > 0 && direct[0].Native {
		return direct, nil
	}
	if isStripeHost(targetURL) {
		return payqr.FallbackFromPayURL(targetURL, p.baseURL, gateway), nil
	}
	current := targetURL
	ua := ""
	if env.Session != nil {
		ua = env.Session.UserAgent()
	}
	// 一旦发生跨域跳转，锁定为纯空 Cookie 会话，绝不再复用商家认证会话
	crossedOrigin := false
	for hop := 0; hop < 8; hop++ {
		safeURL, valErr := payqr.ValidateFetchURL(current, p.baseURL)
		if valErr != nil {
			return nil, nil
		}
		sameOrigin := !crossedOrigin && payqr.SameOrigin(safeURL, p.baseURL)
		if sameOrigin && strings.Contains(strings.ToLower(safeURL), "/login") {
			return nil, provider.ErrSessionExpired
		}
		var reqSess *fetch.Session
		if sameOrigin && env.Session != nil {
			reqSess = env.Session
		} else {
			crossedOrigin = true
			var sessErr error
			reqSess, sessErr = fetch.NewSession(safeURL, nil, ua)
			if sessErr != nil {
				return payqr.FallbackFromPayURL(safeURL, p.baseURL, gateway), nil
			}
		}
		resp, err := env.Client.Do(ctx, reqSess, &fetch.Request{Method: http.MethodGet, URL: safeURL, NoRedirect: true, ThirdParty: !sameOrigin})
		if err != nil {
			return payqr.FallbackFromPayURL(safeURL, p.baseURL, gateway), nil
		}
		if sameOrigin && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419) {
			return nil, provider.ErrSessionExpired
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				break
			}
			next := resolveAgainst(safeURL, loc)
			if direct := payqr.FallbackFromPayURL(next, p.baseURL, gateway); len(direct) > 0 && direct[0].Native {
				return direct, nil
			}
			if isStripeHost(next) {
				return payqr.FallbackFromPayURL(next, p.baseURL, gateway), nil
			}
			current = next
			continue
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return payqr.FallbackFromPayURL(safeURL, p.baseURL, gateway), nil
		}
		// 同源钱迹猫收银台页：解析 launch 表单并提交到对应支付通道（自动模式双码提取：支付宝 + 微信）
		if sameOrigin {
			if forms := parseQianjimiaoLaunchForms(resp.Body, safeURL, p.baseURL); len(forms) > 0 {
				if mode == launchNone {
					return nil, errLaunchRejected
				}
				chosen := selectLaunchForms(forms, gateway, mode == launchAll)
				var combined []domain.PayQR
				var lastErr error
				for _, form := range chosen {
					var (
						qrs       []domain.PayQR
						launchErr error
					)
					if form.Gateway == "qianjimiao.wechat" {
						qrs, launchErr = p.submitWechatLaunchWithRetry(ctx, env, safeURL, form)
					} else {
						qrs, launchErr = p.submitLaunchForm(ctx, env, safeURL, form)
					}
					if launchErr != nil {
						if errors.Is(launchErr, provider.ErrSessionExpired) {
							return nil, launchErr
						}
						lastErr = launchErr
						continue
					}
					combined = append(combined, qrs...)
				}
				if normalized := payqr.Normalize(combined); len(normalized) > 0 {
					return normalized, nil
				}
				// 单渠道显式请求（如手点微信）全通道失败时，直接返回明确原因，不回退坏码或账单页
				if mode != launchAll && lastErr != nil {
					return nil, lastErr
				}
			}
		}
		// 跨域收银台响应：优先直接提取原生/直码；若为聚合收银台 JS/meta 中转页则继续跟进
		finalURL := cmp.Or(resp.URL, safeURL)
		if qrs := payqr.ExtractFromResponse(finalURL, resp.Body, p.baseURL, gateway); len(qrs) > 0 {
			if hasNativeQR(qrs) {
				return qrs, nil
			}
			if !sameOrigin {
				if jump := payqr.ExtractCashierNextURL(resp.Body, finalURL, p.baseURL); jump != "" && jump != safeURL {
					current = jump
					continue
				}
			}
			return qrs, nil
		}
		if !sameOrigin {
			if jump := payqr.ExtractCashierNextURL(resp.Body, finalURL, p.baseURL); jump != "" && jump != safeURL {
				current = jump
				continue
			}
		}
		return payqr.FallbackFromPayURL(finalURL, p.baseURL, gateway), nil
	}
	return payqr.FallbackFromPayURL(current, p.baseURL, gateway), nil
}

func (p *Provider) submitLaunchForm(ctx context.Context, env provider.Env, referer string, form launchForm) ([]domain.PayQR, error) {
	safeAction, err := payqr.ValidateFetchURL(form.Action, p.baseURL)
	if err != nil || !payqr.SameOrigin(safeAction, p.baseURL) {
		return nil, nil
	}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method:     http.MethodPost,
		URL:        safeAction,
		Form:       form.Values,
		Header:     http.Header{"Referer": {referer}},
		NoRedirect: true,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419 {
		return nil, provider.ErrSessionExpired
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return nil, nil
		}
		next := resolveAgainst(safeAction, loc)
		if payqr.SameOrigin(next, p.baseURL) && strings.Contains(strings.ToLower(next), "/login") {
			return nil, provider.ErrSessionExpired
		}
		return p.extractCashierURL(ctx, env, next, form.Gateway, launchNone)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, nil
	}
	if jump := payqr.ExtractCashierNextURL(resp.Body, cmp.Or(resp.URL, safeAction), p.baseURL); jump != "" {
		return p.extractCashierURL(ctx, env, jump, form.Gateway, launchNone)
	}
	return payqr.ExtractFromResponse(cmp.Or(resp.URL, safeAction), resp.Body, p.baseURL, form.Gateway), nil
}

const (
	wechatMobileUA         = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.48(0x18003030) NetType/WIFI Language/zh_CN"
	maxWechatLaunchRetries = 3
)

// submitWechatLaunchWithRetry 提交钱迹猫微信表单，并校验拿到的微信码是否真实可达：
// 若上游随机分到已故障的 HTTP 中转通道（如跳转目标 DNS 指向 127.0.0.1 / 不可达 / 5xx），
// 自动重试重新抽道，优先获取腾讯官方原生 weixin:// 扫码串或可达通道。
func (p *Provider) submitWechatLaunchWithRetry(ctx context.Context, env provider.Env, referer string, form launchForm) ([]domain.PayQR, error) {
	var lastReason string
	for attempt := 1; attempt <= maxWechatLaunchRetries; attempt++ {
		qrs, err := p.submitLaunchForm(ctx, env, referer, form)
		if err != nil {
			if errors.Is(err, provider.ErrSessionExpired) || errors.Is(err, errLaunchRejected) {
				return nil, err
			}
			lastReason = err.Error()
			continue
		}
		var usable []domain.PayQR
		var badReason string
		for _, qr := range qrs {
			if isWeixinScheme(qr.Content) {
				usable = append(usable, qr)
				continue
			}
			if qr.Kind == domain.PayQRWechat || qr.Kind == domain.PayQRCashier {
				upgraded, ok, reason := p.probeWechatHTTPQR(ctx, env, qr)
				if ok {
					usable = append(usable, upgraded)
				} else if badReason == "" {
					badReason = reason
				}
				continue
			}
			usable = append(usable, qr)
		}
		if len(usable) > 0 {
			return usable, nil
		}
		lastReason = cmp.Or(badReason, "未提取到可用微信二维码")
		env.Logger().Warn("usvps24 wechat upstream channel unreachable, retrying launch",
			"attempt", attempt,
			"max_attempts", maxWechatLaunchRetries,
			"reason", lastReason,
		)
	}
	return nil, fmt.Errorf("微信支付上游通道暂不可用（%s），请改用支付宝或稍后重试", cmp.Or(lastReason, "通道不可达"))
}

// probeWechatHTTPQR 用微信客户端 UA（零 Cookie 隔离）探测第三方 HTTP 微信直码是否真实可达，
// 并顺带穿透 302 / 响应页直接升级提取腾讯原生 weixin:// 扫码串。
func (p *Provider) probeWechatHTTPQR(ctx context.Context, env provider.Env, qr domain.PayQR) (domain.PayQR, bool, string) {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	current := qr.Content
	for hop := 0; hop < 3; hop++ {
		safeURL, valErr := payqr.ValidateFetchURL(current, p.baseURL)
		if valErr != nil {
			return domain.PayQR{}, false, fmt.Sprintf("目标地址被拦截（%s）", hostOf(current))
		}
		extSess, sessErr := fetch.NewSession(safeURL, nil, wechatMobileUA)
		if sessErr != nil {
			return qr, true, ""
		}
		resp, err := env.Client.Do(probeCtx, extSess, &fetch.Request{
			Method:     http.MethodGet,
			URL:        safeURL,
			NoRedirect: true,
			NoFallback: true,
		})
		if err != nil {
			return domain.PayQR{}, false, fmt.Sprintf("上游通道 %s 不可达", hostOf(safeURL))
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return qr, true, ""
			}
			next := resolveAgainst(safeURL, loc)
			if isWeixinScheme(next) {
				if native := payqr.FallbackFromPayURL(next, p.baseURL, qr.Gateway); len(native) > 0 {
					return native[0], true, ""
				}
			}
			if next == safeURL {
				return qr, true, ""
			}
			current = next
			continue
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return domain.PayQR{}, false, fmt.Sprintf("上游通道 %s 返回 HTTP %d", hostOf(safeURL), resp.StatusCode)
		}
		// 200 OK：若页面内藏有腾讯原生 weixin:// 码则直接升级
		extracted := payqr.ExtractFromResponse(cmp.Or(resp.URL, safeURL), resp.Body, p.baseURL, qr.Gateway)
		for _, item := range extracted {
			if isWeixinScheme(item.Content) {
				return item, true, ""
			}
		}
		return qr, true, ""
	}
	return qr, true, ""
}

func isWeixinScheme(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "weixin://wxpay") || strings.HasPrefix(lower, "weixin://wap/pay")
}

func hostOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return rawURL
}

func parseQianjimiaoLaunchForms(body []byte, pageURL, baseURL string) []launchForm {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var forms []launchForm
	doc.Find("form").Each(func(_ int, sel *goquery.Selection) {
		if !strings.EqualFold(strings.TrimSpace(sel.AttrOr("method", "")), "post") {
			return
		}
		action := strings.TrimSpace(sel.AttrOr("action", ""))
		if action == "" {
			return
		}
		resolved := resolveAgainst(pageURL, action)
		if !payqr.SameOrigin(resolved, baseURL) || !strings.Contains(strings.ToLower(resolved), "/payment/qianjimiao/launch/") {
			return
		}
		vals := url.Values{}
		sel.Find("input[name]").Each(func(_ int, inp *goquery.Selection) {
			name := strings.TrimSpace(inp.AttrOr("name", ""))
			if name == "" {
				return
			}
			vals.Set(name, inp.AttrOr("value", ""))
		})
		ch := strings.TrimSpace(cmp.Or(vals.Get("channel"), sel.AttrOr("data-qjm-channel", "")))
		gw := classifyQJMChannel(ch, sel.AttrOr("data-qjm-host", ""))
		forms = append(forms, launchForm{
			Action:  resolved,
			Channel: ch,
			Gateway: gw,
			Values:  vals,
		})
	})
	return forms
}

func classifyQJMChannel(channel, hostHint string) string {
	s := strings.ToLower(channel + " " + hostHint)
	switch {
	case strings.Contains(s, "微信") || strings.Contains(s, "wechat") || strings.Contains(s, "wpay"):
		return "qianjimiao.wechat"
	case strings.Contains(s, "支付宝") || strings.Contains(s, "alipay") || strings.Contains(s, "zpay"):
		return "qianjimiao.alipay"
	default:
		return "qianjimiao"
	}
}

func selectLaunchForms(forms []launchForm, gateway string, wantAll bool) []launchForm {
	if wantAll {
		// 支付宝优先，微信其次，每类只提交一次
		var alipay, wechat, other []launchForm
		for _, f := range forms {
			switch f.Gateway {
			case "qianjimiao.alipay":
				if len(alipay) == 0 {
					alipay = append(alipay, f)
				}
			case "qianjimiao.wechat":
				if len(wechat) == 0 {
					wechat = append(wechat, f)
				}
			default:
				other = append(other, f)
			}
		}
		out := append(alipay, wechat...)
		if len(out) == 0 {
			out = other
		}
		return out
	}
	lower := strings.ToLower(gateway)
	want := ""
	switch {
	case strings.Contains(lower, "wechat") || strings.Contains(lower, "wx"):
		want = "qianjimiao.wechat"
	case strings.Contains(lower, "alipay"):
		want = "qianjimiao.alipay"
	}
	if want != "" {
		for _, f := range forms {
			if f.Gateway == want {
				return []launchForm{f}
			}
		}
	}
	return forms[:1]
}

func hasNativeQR(qrs []domain.PayQR) bool {
	for _, qr := range qrs {
		if qr.Native {
			return true
		}
	}
	return false
}

func isStripeHost(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(parsed.Hostname())
	return h == "checkout.stripe.com" || strings.HasSuffix(h, ".stripe.com")
}

func isReusableExternalCashier(rawURL, baseURL string) bool {
	if payqr.SanitizeHTTPURL(rawURL) == "" {
		return false
	}
	if payqr.SameOrigin(rawURL, baseURL) || isStripeHost(rawURL) {
		return false
	}
	return true
}

// pickUSVPS24QRGateway 选择单个目标支付方式，避免对同一账单连续发起多次 /pay 触发站点 paymentPending 冲突。
func pickUSVPS24QRGateway(preferred string, offered []string) string {
	preferred = strings.TrimSpace(preferred)
	if preferred != "" {
		lower := strings.ToLower(preferred)
		// 用户下单若选了默认 stripe 信用卡/未指定扫码渠道，自动模式仍走扫码优先；仅明确指定扫码网关或账单列表中的网关时使用
		for _, gw := range offered {
			if strings.EqualFold(gw, preferred) {
				return gw
			}
		}
		switch {
		case strings.Contains(lower, "wechat") || strings.Contains(lower, "wx"):
			if m := firstMatch(offered, "qianjimiao.wechat", "wechat"); m != "" {
				return m
			}
		case strings.Contains(lower, "alipay"):
			if m := firstMatch(offered, "qianjimiao.alipay", "stripe.alipay", "alipay"); m != "" {
				return m
			}
		case strings.Contains(lower, "qianjimiao"):
			if m := firstMatch(offered, "qianjimiao.alipay", "qianjimiao.wechat", "qianjimiao"); m != "" {
				return m
			}
		}
		return preferred
	}
	return firstMatch(offered, "qianjimiao.alipay", "qianjimiao", "qianjimiao.wechat", "stripe.alipay")
}

func firstMatch(offered []string, candidates ...string) string {
	for _, want := range candidates {
		for _, gw := range offered {
			if strings.EqualFold(gw, want) {
				return gw
			}
		}
	}
	for _, want := range candidates {
		lw := strings.ToLower(want)
		for _, gw := range offered {
			if strings.Contains(strings.ToLower(gw), lw) {
				return gw
			}
		}
	}
	return ""
}

func resolveAgainst(baseURL, raw string) string {
	target, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return raw
	}
	return base.ResolveReference(target).String()
}
