package whmcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var _ provider.PayQRResolver = (*Provider)(nil)

// ErrInvoiceNotUnpaid 账单已支付、已取消或已退款，无需再付款。
var ErrInvoiceNotUnpaid = errors.New("invoice is not unpaid")

// ResolvePayQRs 实现 provider.PayQRResolver：从 WHMCS 账单页识别或切换到扫码支付方式并提取支付二维码。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	return ResolveInvoicePayQRs(ctx, env, p.baseURL, req, "")
}

// ResolveInvoicePayQRs 通用 WHMCS 账单二维码提取器（供 whmcs / vmiss / dmit 共用）。
// langQuery 可传如 "language=english" 以固定界面语言。
func ResolveInvoicePayQRs(ctx context.Context, env provider.Env, baseURL string, req provider.PayQRRequest, langQuery string) (provider.PayQRResolution, error) {
	// 下单时指定了支付方式就沿用，只有都没指定时才自动切到扫码支付方式。
	req.Gateway = cmp.Or(strings.TrimSpace(req.Gateway), strings.TrimSpace(req.OrderGateway))
	invoiceID := strings.TrimSpace(req.Result.InvoiceID)
	if invoiceID == "" && req.Result.PayURL != "" {
		if m := invoicePattern.FindStringSubmatch(req.Result.PayURL); m != nil {
			invoiceID = m[1]
		}
	}
	if invoiceID == "" {
		return provider.PayQRResolution{QRs: payqr.FallbackFromPayURL(req.Result.PayURL, baseURL, req.Gateway)}, nil
	}

	invoicePath := "/viewinvoice.php?id=" + invoiceID
	if langQuery != "" {
		invoicePath += "&" + langQuery
	}
	loaded, err := fetchInvoiceAuth(ctx, env, &fetch.Request{Method: http.MethodGet, URL: baseURL + invoicePath})
	if err != nil {
		return provider.PayQRResolution{}, err
	}
	if status := invoiceStatus(loaded.doc); status == "paid" || status == "cancelled" || status == "refunded" {
		return provider.PayQRResolution{}, fmt.Errorf("%w: 账单 %s 状态为 %s，无需支付", ErrInvoiceNotUnpaid, invoiceID, status)
	}

	gwForm, currentGW, offered := findGatewaySwitchForm(loaded.doc)
	targets := pickQRGateways(req.Gateway, currentGW, offered)
	if len(targets) == 0 {
		targets = []string{cmp.Or(req.Gateway, currentGW)}
	}

	var collected []domain.PayQR
	activePage := loaded
	activeGW := currentGW

	for i, target := range targets {
		pageForGW := activePage
		if target != "" && !strings.EqualFold(target, activeGW) {
			if gwForm == nil {
				// 仅在已经处理过前一个网关（或账单页原本明确为其他网关）且无法切换时才中止，
				// 避免单网关站点无下拉框（activeGW==""）时直接跳过当前页提取。
				if i > 0 || activeGW != "" {
					break
				}
			} else {
				switched, switchErr := switchInvoiceGateway(ctx, env, baseURL, activePage, gwForm, target)
				if switchErr != nil {
					env.Logger().Warn("whmcs switch invoice gateway failed", "invoice", invoiceID, "gateway", target, "err", switchErr)
					continue
				}
				pageForGW = switched
				activePage = switched
				activeGW = target
				gwForm, _, _ = findGatewaySwitchForm(switched.doc)
			}
		}
		qrs, qErr := extractFromInvoicePage(ctx, env, baseURL, pageForGW, target)
		if errors.Is(qErr, provider.ErrSessionExpired) {
			return provider.PayQRResolution{}, provider.ErrSessionExpired
		}
		collected = append(collected, qrs...)
		// 自动模式下拿到原生扫码串即停，避免连续修改账单默认网关引发冲突
		if req.Gateway == "" && hasNativeQR(collected) {
			break
		}
	}

	// 自动模式下未拿到任何扫码串且未试过原默认网关（如 stripe_next），再尝试跟进原默认网关提取免登收银台直链
	if len(collected) == 0 && req.Gateway == "" && currentGW != "" && !containsFold(targets, currentGW) {
		pageForGW := activePage
		if !strings.EqualFold(currentGW, activeGW) && gwForm != nil {
			if switched, switchErr := switchInvoiceGateway(ctx, env, baseURL, activePage, gwForm, currentGW); switchErr == nil {
				pageForGW = switched
			}
		}
		if qrs, qErr := extractFromInvoicePage(ctx, env, baseURL, pageForGW, currentGW); qErr == nil {
			collected = append(collected, qrs...)
		}
	}

	normalized := payqr.Normalize(collected)
	if len(normalized) == 0 {
		return provider.PayQRResolution{
			QRs:       payqr.FallbackFromPayURL(cmp.Or(req.Result.PayURL, baseURL+"/viewinvoice.php?id="+invoiceID), baseURL, cmp.Or(req.Gateway, currentGW)),
			InvoiceID: invoiceID,
		}, nil
	}
	return provider.PayQRResolution{QRs: normalized, InvoiceID: invoiceID}, nil
}

func fetchInvoiceAuth(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	loaded, err := fetchPage(ctx, env, req)
	if err != nil {
		return nil, err
	}
	if chooser := accountChooser(loaded); chooser != nil {
		var helper Provider
		if err := helper.chooseAccount(ctx, env, loaded, chooser); err != nil {
			return nil, err
		}
		if loaded, err = fetchPage(ctx, env, req); err != nil {
			return nil, err
		}
	}
	if strings.Contains(loaded.resp.URL, "email_verification") {
		return nil, fmt.Errorf("%w: account email is not verified", provider.ErrSessionExpired)
	}
	if isLoginPage(loaded.doc, loaded.resp.URL) {
		return nil, provider.ErrSessionExpired
	}
	return loaded, nil
}

func invoiceStatus(doc *goquery.Document) string {
	for _, sel := range []string{
		".invoice-status .unpaid", ".invoice-status .paid", ".invoice-status .cancelled", ".invoice-status .refunded",
		".invoice-status .badge", ".invoice-status .label",
		"span.unpaid", "span.paid", "span.cancelled", "span.refunded",
	} {
		if node := doc.Find(sel).First(); node.Length() > 0 {
			text := strings.ToLower(htmlutil.CleanText(node.Text()))
			switch {
			case strings.Contains(text, "unpaid") || strings.Contains(text, "未付"):
				return "unpaid"
			case strings.Contains(text, "paid") || strings.Contains(text, "已付"):
				return "paid"
			case strings.Contains(text, "cancel") || strings.Contains(text, "取消"):
				return "cancelled"
			case strings.Contains(text, "refund") || strings.Contains(text, "退款"):
				return "refunded"
			}
		}
	}
	return ""
}

func findGatewaySwitchForm(doc *goquery.Document) (form *goquery.Selection, current string, offered []string) {
	sel := doc.Find(`form select[name="gateway"]`).First()
	if sel.Length() == 0 {
		return nil, "", nil
	}
	form = sel.Closest("form")
	seen := map[string]bool{}
	sel.Find("option").Each(func(_ int, opt *goquery.Selection) {
		val := strings.TrimSpace(opt.AttrOr("value", ""))
		if val == "" {
			return
		}
		if _, selected := opt.Attr("selected"); selected {
			current = val
		}
		if !seen[val] {
			seen[val] = true
			offered = append(offered, val)
		}
	})
	if current == "" && len(offered) > 0 {
		current = offered[0]
	}
	return form, current, offered
}

func switchInvoiceGateway(ctx context.Context, env provider.Env, baseURL string, current *page, form *goquery.Selection, gateway string) (*page, error) {
	values := htmlutil.FormValues(form)
	values.Set("gateway", gateway)
	if values.Get("token") == "" {
		if tok := htmlutil.CSRFToken(current.doc, current.resp.Body); tok != "" {
			values.Set("token", tok)
		}
	}
	action := htmlutil.Resolve(cmp.Or(current.resp.URL, baseURL), cmp.Or(form.AttrOr("action", ""), current.resp.URL))
	method := strings.ToUpper(strings.TrimSpace(form.AttrOr("method", http.MethodPost)))
	req := &fetch.Request{Method: method, URL: action}
	if method == http.MethodGet {
		parsed, err := url.Parse(action)
		if err != nil {
			return nil, err
		}
		q := parsed.Query()
		for k, vs := range values {
			if len(vs) > 0 {
				q.Set(k, vs[0])
			}
		}
		parsed.RawQuery = q.Encode()
		req.URL = parsed.String()
	} else {
		req.Form = values
	}
	return fetchInvoiceAuth(ctx, env, req)
}

// pickQRGateways 按「显式指定 → 支付宝系 → 微信系 → 聚合系 → 当前默认」选出候选网关。
func pickQRGateways(preferred, current string, offered []string) []string {
	if preferred = strings.TrimSpace(preferred); preferred != "" {
		if matched := matchGateway(preferred, offered); matched != "" {
			return []string{matched}
		}
		return []string{preferred}
	}
	var alipayGW, wechatGW, aggGW string
	for _, gw := range offered {
		lower := strings.ToLower(gw)
		switch {
		case isCardOrOfflineGateway(lower):
			continue
		case alipayGW == "" && (strings.Contains(lower, "alipay") || strings.Contains(lower, "antom")):
			alipayGW = gw
		case wechatGW == "" && (strings.Contains(lower, "wechat") || strings.Contains(lower, "wxpay") || strings.Contains(lower, "weixin")):
			wechatGW = gw
		case aggGW == "" && (strings.Contains(lower, "qianjimiao") || strings.Contains(lower, "epay") || strings.Contains(lower, "hupijiao") || strings.Contains(lower, "xunhupay") || strings.Contains(lower, "yipay")):
			aggGW = gw
		}
	}
	var out []string
	if alipayGW != "" {
		out = append(out, alipayGW)
	}
	if wechatGW != "" && !strings.EqualFold(wechatGW, alipayGW) {
		out = append(out, wechatGW)
	}
	if len(out) == 0 && aggGW != "" {
		out = append(out, aggGW)
	}
	if len(out) == 0 && current != "" && !isOfflineGateway(strings.ToLower(current)) {
		out = append(out, current)
	}
	return out
}

func matchGateway(preferred string, offered []string) string {
	for _, gw := range offered {
		if strings.EqualFold(gw, preferred) {
			return gw
		}
	}
	lowerPref := strings.ToLower(preferred)
	for _, gw := range offered {
		if strings.Contains(strings.ToLower(gw), lowerPref) {
			return gw
		}
	}
	return ""
}

func isOfflineGateway(lower string) bool {
	return strings.Contains(lower, "banktransfer") || strings.Contains(lower, "mailin")
}

func isCardOrOfflineGateway(lower string) bool {
	return isOfflineGateway(lower) || strings.Contains(lower, "creditcard") || lower == "stripe" || lower == "stripe_next" || strings.Contains(lower, "paypal")
}

func containsFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

// extractFromInvoicePage 先在账单页内直接提取内嵌二维码，再跟进支付按钮/表单到外部收银台提取。
func extractFromInvoicePage(ctx context.Context, env provider.Env, baseURL string, inv *page, gateway string) ([]domain.PayQR, error) {
	// 1. 直接扫描账单页本身（覆盖 AlipayF2F / MotionPay 等直接在 viewinvoice.php 内嵌二维码的模块）
	direct := payqr.ExtractFromResponse(inv.resp.URL, inv.resp.Body, baseURL, gateway)
	if hasNativeQR(direct) {
		return direct, nil
	}

	// 2. 优先在明确的支付按钮容器内查找；若主题无该容器，严格限制只匹配 /modules/gateways/ 入口，绝不误抓页眉页脚外链
	container := inv.doc.Find(".payment-btn-container, #payment-btn-container, .invoice-payment-container").First()
	strictScope := container.Length() == 0
	if strictScope {
		container = inv.doc.Selection
	}

	if payForm := findPaymentActionForm(container, inv.resp.URL, strictScope); payForm != nil {
		qrs, err := followPaymentForm(ctx, env, baseURL, inv.resp.URL, payForm, gateway, 0)
		if err != nil {
			return nil, err
		}
		if len(qrs) > 0 {
			return qrs, nil
		}
	}
	if payLink := findPaymentActionLink(container, inv.resp.URL, baseURL, strictScope); payLink != "" {
		qrs, err := followPaymentURL(ctx, env, baseURL, payLink, gateway, 0)
		if err != nil {
			return nil, err
		}
		if len(qrs) > 0 {
			return qrs, nil
		}
	}
	return direct, nil
}

func findPaymentActionForm(scope *goquery.Selection, pageURL string, strict bool) *goquery.Selection {
	var found *goquery.Selection
	scope.Find("form").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if form.Find(`select[name="gateway"]`).Length() > 0 {
			return true
		}
		if hasSensitiveOrCardInputs(form) {
			return true
		}
		action := strings.TrimSpace(form.AttrOr("action", ""))
		if action == "" {
			return true
		}
		resolved := htmlutil.Resolve(pageURL, action)
		lower := strings.ToLower(resolved)
		if strings.Contains(lower, "viewinvoice.php") || strings.Contains(lower, "login") || strings.Contains(lower, "logout") || strings.Contains(lower, "addfunds") || strings.Contains(lower, "search") {
			return true
		}
		if strict && !strings.Contains(lower, "/modules/gateways/") {
			return true
		}
		found = form
		return false
	})
	return found
}

func hasSensitiveOrCardInputs(form *goquery.Selection) bool {
	blocked := false
	form.Find("input[name], select[name]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		name := strings.ToLower(strings.TrimSpace(node.AttrOr("name", "")))
		for _, kw := range []string{"applycredit", "creditamount", "ccnumber", "cardnum", "cardno", "cardnumber", "pan", "cvv", "cvc", "password"} {
			if name == kw || strings.Contains(name, kw) {
				blocked = true
				return false
			}
		}
		return true
	})
	return blocked
}

func findPaymentActionLink(scope *goquery.Selection, pageURL, baseURL string, strict bool) string {
	var found string
	scope.Find("a[href]").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		href := strings.TrimSpace(a.AttrOr("href", ""))
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
			return true
		}
		resolved := htmlutil.Resolve(pageURL, href)
		lower := strings.ToLower(resolved)
		if strings.Contains(lower, "viewinvoice.php") || strings.Contains(lower, "dl.php") || strings.Contains(lower, "clientarea.php") || strings.Contains(lower, "logout") {
			return true
		}
		if strict {
			if strings.Contains(lower, "/modules/gateways/") {
				found = resolved
				return false
			}
			return true
		}
		isGatewayScript := strings.Contains(lower, "/modules/gateways/") || strings.Contains(lower, "pay") || strings.Contains(lower, "checkout")
		isExternal := !payqr.SameOrigin(resolved, baseURL)
		if isGatewayScript || isExternal {
			found = resolved
			return false
		}
		return true
	})
	return found
}

const maxCashierHops = 5

func followPaymentForm(ctx context.Context, env provider.Env, baseURL, pageURL string, form *goquery.Selection, gateway string, depth int) ([]domain.PayQR, error) {
	if depth >= maxCashierHops {
		return nil, nil
	}
	action := htmlutil.Resolve(pageURL, form.AttrOr("action", ""))
	if action == "" {
		return nil, nil
	}
	if direct := payqr.FallbackFromPayURL(action, baseURL, gateway); hasNativeQR(direct) || isDirectCashierHost(action) {
		return direct, nil
	}
	safeURL, err := payqr.ValidateFetchURL(action, baseURL)
	if err != nil {
		return nil, nil
	}
	values := htmlutil.FormValues(form)
	method := strings.ToUpper(strings.TrimSpace(form.AttrOr("method", http.MethodPost)))
	req := &fetch.Request{Method: method, URL: safeURL, NoRedirect: true}
	if method == http.MethodGet {
		parsed, err := url.Parse(safeURL)
		if err != nil {
			return nil, nil
		}
		q := parsed.Query()
		for k, vs := range values {
			if len(vs) > 0 {
				q.Set(k, vs[0])
			}
		}
		parsed.RawQuery = q.Encode()
		req.URL = parsed.String()
	} else {
		req.Form = values
	}
	return executeCashierRequest(ctx, env, baseURL, req, gateway, depth)
}

func followPaymentURL(ctx context.Context, env provider.Env, baseURL, targetURL, gateway string, depth int) ([]domain.PayQR, error) {
	if depth >= maxCashierHops || targetURL == "" {
		return nil, nil
	}
	if direct := payqr.FallbackFromPayURL(targetURL, baseURL, gateway); hasNativeQR(direct) || isDirectCashierHost(targetURL) {
		return direct, nil
	}
	safeURL, err := payqr.ValidateFetchURL(targetURL, baseURL)
	if err != nil {
		return nil, nil
	}
	return executeCashierRequest(ctx, env, baseURL, &fetch.Request{Method: http.MethodGet, URL: safeURL, NoRedirect: true}, gateway, depth)
}

// executeCashierRequest 手动步进处理重定向（NoRedirect: true）：
//   - 遇 3xx Location 为 alipays:// / weixin:// / qr.alipay.com 立刻返回原生码；
//   - 每跳强制校验 SSRF（拦截内网/环回/元数据 IP）；
//   - 跨域跳转时立即切换全新空 Cookie 会话，绝不向第三方泄漏商家 Cookie 或反向污染账号会话。
func executeCashierRequest(ctx context.Context, env provider.Env, baseURL string, initial *fetch.Request, gateway string, depth int) ([]domain.PayQR, error) {
	req := initial
	for hop := depth; hop < maxCashierHops; hop++ {
		if _, err := payqr.ValidateFetchURL(req.URL, baseURL); err != nil {
			return nil, nil
		}
		sess := env.Session
		isExternal := !payqr.SameOrigin(req.URL, baseURL)
		if isExternal {
			var err error
			sess, err = isolatedSession(req.URL, env.Session)
			if err != nil {
				return payqr.FallbackFromPayURL(req.URL, baseURL, gateway), nil
			}
		}
		req.NoRedirect = true
		resp, err := env.Client.Do(ctx, sess, req)
		if err != nil {
			if isExternal {
				return payqr.FallbackFromPayURL(req.URL, baseURL, gateway), nil
			}
			return nil, nil
		}

		// 手动处理 3xx 重定向
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				break
			}
			resolved := htmlutil.Resolve(req.URL, loc)
			// 直接跳到原生扫码协议或 qr.alipay.com：立即提取返回，不发请求
			if direct := payqr.FallbackFromPayURL(resolved, baseURL, gateway); hasNativeQR(direct) {
				return direct, nil
			}
			// 跳回同域登录页：明确报告会话失效
			if payqr.SameOrigin(resolved, baseURL) && (strings.Contains(strings.ToLower(resolved), "/login") || strings.Contains(strings.ToLower(resolved), "login.php")) {
				return nil, provider.ErrSessionExpired
			}
			// 跳到 Stripe / PayPal 等强反爬收银台：直接返回直链二维码
			if isDirectCashierHost(resolved) {
				return payqr.FallbackFromPayURL(resolved, baseURL, gateway), nil
			}
			safeNext, valErr := payqr.ValidateFetchURL(resolved, baseURL)
			if valErr != nil {
				return nil, nil
			}
			req = &fetch.Request{Method: http.MethodGet, URL: safeNext, NoRedirect: true}
			continue
		}

		if resp.StatusCode >= http.StatusBadRequest {
			if isExternal {
				return payqr.FallbackFromPayURL(cmp.Or(resp.URL, req.URL), baseURL, gateway), nil
			}
			return nil, nil
		}

		finalURL := cmp.Or(resp.URL, req.URL)
		if payqr.SameOrigin(finalURL, baseURL) {
			if doc, parseErr := htmlutil.Parse(resp.Body); parseErr == nil && isLoginPage(doc, finalURL) {
				return nil, provider.ErrSessionExpired
			}
		}
		qrs := payqr.ExtractFromResponse(finalURL, resp.Body, baseURL, gateway)
		if hasNativeQR(qrs) {
			return qrs, nil
		}
		// 跨域中转页：跟进自动提交表单或 JS 二次出码跳转（如聚合收银台穿透至 weixin:// 原生码）
		if hop+1 < maxCashierHops {
			if !payqr.SameOrigin(finalURL, baseURL) {
				if jump := payqr.ExtractCashierNextURL(resp.Body, finalURL, baseURL); jump != "" {
					nextQRs, nextErr := followPaymentURL(ctx, env, baseURL, jump, gateway, hop+1)
					if nextErr != nil {
						return nil, nextErr
					}
					if len(nextQRs) > 0 {
						return nextQRs, nil
					}
				}
			}
			if doc, parseErr := htmlutil.Parse(resp.Body); parseErr == nil {
				if nextForm := findAutoSubmitForm(doc, finalURL, resp.Body); nextForm != nil {
					nextQRs, nextErr := followPaymentForm(ctx, env, baseURL, finalURL, nextForm, gateway, hop+1)
					if nextErr != nil {
						return nil, nextErr
					}
					if len(nextQRs) > 0 {
						return nextQRs, nil
					}
				}
			}
		}
		return qrs, nil
	}
	if !payqr.SameOrigin(req.URL, baseURL) {
		return payqr.FallbackFromPayURL(req.URL, baseURL, gateway), nil
	}
	return nil, nil
}

// findAutoSubmitForm 仅匹配明确的网关自动提交跳转表单（纯 hidden 输入框或页面含 .submit() 脚本），避免误提普通表单。
func findAutoSubmitForm(doc *goquery.Document, pageURL string, rawBody []byte) *goquery.Selection {
	hasAutoScript := strings.Contains(strings.ToLower(string(rawBody)), ".submit()")
	var found *goquery.Selection
	doc.Find("form[action]").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if hasSensitiveOrCardInputs(form) {
			return true
		}
		action := strings.TrimSpace(form.AttrOr("action", ""))
		if action == "" {
			return true
		}
		resolved := htmlutil.Resolve(pageURL, action)
		if resolved == pageURL {
			return true
		}
		hasVisibleTextInput := form.Find(`input[type="text"], input[type="email"], input[type="tel"], input[type="number"], textarea`).Length() > 0
		if hasVisibleTextInput {
			return true
		}
		hasHidden := form.Find(`input[type="hidden"]`).Length() > 0
		if !hasHidden && !hasAutoScript {
			return true
		}
		found = form
		return false
	})
	return found
}

func isolatedSession(targetURL string, base *fetch.Session) (*fetch.Session, error) {
	ua := ""
	if base != nil {
		ua = base.UserAgent()
	}
	return fetch.NewSession(targetURL, nil, ua)
}

// isDirectCashierHost Stripe Checkout / PayPal 等强反爬 SPA 收银台不做服务端二次抓取，直接将直链生成二维码。
func isDirectCashierHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "checkout.stripe.com" || strings.HasSuffix(h, ".stripe.com") || h == "paypal.com" || strings.HasSuffix(h, ".paypal.com")
}

func hasNativeQR(qrs []domain.PayQR) bool {
	for _, qr := range qrs {
		if qr.Native {
			return true
		}
	}
	return false
}
