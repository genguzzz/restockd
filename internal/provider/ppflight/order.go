package ppflight

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var _ provider.Orderer = (*Provider)(nil)

// 下单流程（与站点前端一致）：
//
//  1. GET /buy：从套餐卡片的 /?pid=N 拿到套餐数字 ID，并取 meta csrf-token。
//  2. POST /buy/entry {plan_id, intent:"preview", locale} → {version, steps:[{key:"order_notice_accepted"}]}（商品须知）。
//  3. POST /buy/entry {plan_id, intent:"accept", locale, version, <step key>:true} → 配置页地址 /?pid=N&entry=<uuid>。
//  4. GET 配置页：form#checkout-form（POST /buy/checkout），含 idempotency_key、OS、周期、付款方式、条款勾选。
//  5. 有优惠码时 POST /buy/promotion-quote 校验，返回 {quote:{final_amount_minor, discount_amount_minor}}。
//  6. POST /buy/checkout（干跑止于此前）：Stripe（支付宝 / 银行卡）或 USDT 都是先生成未付账单再跳转支付页。
//
// 余额支付（use_wallet）需要余额足额，默认不用；付款方式默认页面选中项（Stripe）。

const (
	buyPath        = "/buy?locale=en_US"
	entryPath      = "/buy/entry"
	promoQuotePath = "/buy/promotion-quote?locale=en_US"
	orderLocale    = "en_US"
)

var (
	pidPattern = regexp.MustCompile(`[?&]pid=(\d+)`)
	// invoicePattern 账单页：旧账单是数字 ID，2026-12 起是 UUID（/dashboard/invoices/f3b9a590-…）。
	invoicePattern = regexp.MustCompile(`/invoices?/([0-9A-Za-z][0-9A-Za-z-]*)`)
	// invoiceLinkPattern 页面里的账单链接（排队页跳转 / 链接）。
	invoiceLinkPattern = regexp.MustCompile(`/dashboard/invoices/([0-9a-fA-F]{8}-[0-9a-fA-F-]{27}|\d+)`)
	uuidPattern        = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

	errUnrecognizedResult = errors.New("unrecognized checkout result")
)

// 下单排队（高峰时结算 303 到 /purchase-queue/<token>，结果在 /status 接口里）的跟进节奏：
// 状态接口能明确给出成功 / 售罄 / 拒绝，所以可以多等一会；到点还在排队才按已下单处理，不能重下。
var (
	queuePollInterval = 2 * time.Second
	queueWait         = 3 * time.Minute
)

// checkout 准备好的结算表单。
type checkout struct {
	planID  int
	action  string
	referer string
	values  url.Values
	quote   domain.Quote
	gateway string
}

// Quote 实现 provider.Orderer：走到配置页并校验优惠码，不提交。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	co, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return co.quote, nil
}

// PlaceOrder 实现 provider.Orderer。DryRun 止于 POST /buy/checkout 之前。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	co, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if spec.Coupon != "" && !co.quote.CouponValid {
		return domain.OrderResult{}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, co.quote.Message)
	}
	timings.Lap("prepare")
	summary := fmt.Sprintf("plan=%d cycle=%s os=%s gateway=%s", co.planID, co.values.Get("billing_cycle"), co.values.Get("os"), co.gateway)
	if spec.DryRun {
		return domain.OrderResult{Total: co.quote.Total, Message: "dry run: checkout form ready, " + summary + "; " + timings.String()}, nil
	}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method:     http.MethodPost,
		URL:        co.action,
		Form:       co.values,
		Header:     http.Header{"Referer": {co.referer}, "Origin": {p.baseURL}},
		NoRedirect: true,
	})
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("checkout: %w", err)
	}
	timings.Lap("submit")
	result, err := p.checkoutResult(ctx, env, resp, co.quote)
	env.Logger().Info("ppflight checkout", "product", spec.ProductID, "plan", co.planID, "cycle", co.values.Get("billing_cycle"),
		"coupon", spec.Coupon, "gateway", co.gateway, "total", co.quote.Total.String(), "http", resp.StatusCode,
		"location", resp.Header.Get("Location"), "invoice", result.InvoiceID, "err", err)
	result.Message = timings.Append(cmp.Or(result.Message, summary))
	return result, err
}

// prepare 执行步骤 1–5。
func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*checkout, error) {
	planID, csrf, err := p.findPlan(ctx, env, spec.ProductID)
	if err != nil {
		return nil, err
	}
	configureURL, err := p.acceptEntry(ctx, env, planID, csrf)
	if err != nil {
		return nil, err
	}
	resp, err := p.get(ctx, env, configureURL)
	if err != nil {
		return nil, fmt.Errorf("configure page: %w", err)
	}
	if isLoginURL(resp.URL) {
		return nil, provider.ErrSessionExpired
	}
	co, err := buildCheckout(resp.Body, resp.URL, spec)
	if err != nil {
		return nil, err
	}
	co.planID = planID
	if spec.Coupon != "" {
		if err := p.promotionQuote(ctx, env, co, spec.Coupon); err != nil {
			return nil, err
		}
	}
	return co, nil
}

// findPlan 读套餐页，按目录商品 ID 找到可下单卡片的 pid。
func (p *Provider) findPlan(ctx context.Context, env provider.Env, productID string) (int, string, error) {
	resp, err := p.get(ctx, env, buyPath)
	if err != nil {
		return 0, "", fmt.Errorf("buy page: %w", err)
	}
	products, err := p.ParsePage(resp.Body, resp.URL)
	if err != nil {
		return 0, "", fmt.Errorf("buy page: %w", err)
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return 0, "", err
	}
	csrf := doc.Find(`meta[name="csrf-token"]`).AttrOr("content", "")
	for _, product := range products {
		if product.ID != productID {
			continue
		}
		if product.Stock.Status != domain.StockIn {
			return 0, "", fmt.Errorf("%w: %s", provider.ErrOutOfStock, cmp.Or(product.Stock.Reason, string(product.Stock.Status)))
		}
		match := pidPattern.FindStringSubmatch(product.URL)
		if match == nil {
			return 0, "", fmt.Errorf("plan %s: no pid in %s", productID, product.URL)
		}
		pid, _ := strconv.Atoi(match[1])
		return pid, csrf, nil
	}
	return 0, "", fmt.Errorf("%w: product %s not on %s", provider.ErrOrderRejected, productID, buyPath)
}

type entryStep struct {
	Key string `json:"key"`
}

type entryResponse struct {
	Version string      `json:"version"`
	Steps   []entryStep `json:"steps"`
	Message string      `json:"message"`
}

// acceptEntry 预览并同意商品须知，返回配置页地址。
func (p *Provider) acceptEntry(ctx context.Context, env provider.Env, planID int, csrf string) (string, error) {
	referer := fmt.Sprintf("%s/buy?purchase=%d&locale=%s", p.baseURL, planID, orderLocale)
	body, err := p.postEntry(ctx, env, csrf, referer, map[string]any{"plan_id": planID, "intent": "preview", "locale": orderLocale})
	if err != nil {
		return "", err
	}
	if target := entryTarget(body, planID); target != "" {
		return target, nil // 没有须知要确认时直接给出配置页
	}
	var preview entryResponse
	if err := json.Unmarshal(body, &preview); err != nil {
		return "", fmt.Errorf("entry preview: %w (%s)", err, snippet(body))
	}
	payload := map[string]any{"plan_id": planID, "intent": "accept", "locale": orderLocale, "version": preview.Version}
	for _, step := range preview.Steps {
		if step.Key != "" {
			payload[step.Key] = true
		}
	}
	body, err = p.postEntry(ctx, env, csrf, referer, payload)
	if err != nil {
		return "", err
	}
	if target := entryTarget(body, planID); target != "" {
		return target, nil
	}
	return "", fmt.Errorf("entry accept: no configure url in %s", snippet(body))
}

func (p *Provider) postEntry(ctx context.Context, env provider.Env, csrf, referer string, payload map[string]any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	header := http.Header{"Accept": {"application/json"}, "Referer": {referer}, "Origin": {p.baseURL}, "X-Requested-With": {"XMLHttpRequest"}}
	if csrf != "" {
		header.Set("X-CSRF-TOKEN", csrf)
	}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: p.baseURL + entryPath, JSON: raw, Header: header})
	if err != nil {
		return nil, fmt.Errorf("buy entry: %w", err)
	}
	if isLoginURL(resp.URL) {
		return nil, provider.ErrSessionExpired
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419:
		return nil, provider.ErrSessionExpired
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusUnprocessableEntity:
		message := jsonMessage(resp.Body)
		if strings.Contains(strings.ToLower(message), "sold out") || strings.Contains(strings.ToLower(message), "stock") || strings.Contains(message, "售罄") {
			return nil, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return nil, fmt.Errorf("%w: buy entry http %d: %s", provider.ErrOrderRejected, resp.StatusCode, cmp.Or(message, snippet(resp.Body)))
	case resp.StatusCode >= http.StatusBadRequest:
		return nil, fmt.Errorf("buy entry http %d: %s", resp.StatusCode, snippet(resp.Body))
	}
	return resp.Body, nil
}

// entryTarget 从 /buy/entry 的响应里找配置页地址：显式的 redirect / url 字段，或 entry UUID。
func entryTarget(body []byte, planID int) string {
	var data map[string]any
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	for _, key := range []string{"redirect", "redirect_url", "redirectUrl", "url", "location", "next", "configure_url"} {
		if value, ok := data[key].(string); ok && value != "" && (strings.Contains(value, "entry=") || strings.Contains(value, "pid=")) {
			return value
		}
	}
	for _, key := range []string{"entry", "entry_id", "entryId", "uuid", "id"} {
		if value, ok := data[key].(string); ok && uuidPattern.MatchString(value) {
			return fmt.Sprintf("/?pid=%d&entry=%s&locale=%s", planID, value, orderLocale)
		}
	}
	if nested, ok := data["entry"].(map[string]any); ok {
		for _, key := range []string{"uuid", "id"} {
			if value, ok := nested[key].(string); ok && uuidPattern.MatchString(value) {
				return fmt.Sprintf("/?pid=%d&entry=%s&locale=%s", planID, value, orderLocale)
			}
		}
	}
	return ""
}

// buildCheckout 解析配置页结算表单并按 spec 填写。
func buildCheckout(body []byte, pageURL string, spec domain.OrderSpec) (*checkout, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	form := doc.Find("form#checkout-form").First()
	if form.Length() == 0 {
		return nil, fmt.Errorf("checkout form not found on %s (title %q, %s)", pageURL, htmlutil.Title(body), pageMessage(body))
	}
	values := htmlutil.FormValues(form)
	currency := strings.ToUpper(cmp.Or(form.AttrOr("data-currency", ""), defaultCurrency))
	prices := parsePrices(form.AttrOr("data-prices", ""), currency)
	if len(prices) == 0 {
		return nil, fmt.Errorf("checkout form has no prices")
	}
	cycle := string(cmp.Or(spec.Cycle, prices[0].Cycle))
	var price *domain.Price
	for i := range prices {
		if string(prices[i].Cycle) == cycle {
			price = &prices[i]
		}
	}
	if price == nil || form.Find(`input[name="billing_cycle"][value="`+cycle+`"]`).Length() == 0 {
		return nil, fmt.Errorf("%w: billing cycle %s not offered", provider.ErrOrderRejected, cycle)
	}
	values.Set("billing_cycle", cycle)

	if spec.OS != "" {
		osValue, ok := pickOS(form.Find(`select[name="os"] option`), spec.OS)
		if !ok {
			return nil, fmt.Errorf("%w: os %q not offered", provider.ErrOrderRejected, spec.OS)
		}
		values.Set("os", osValue)
	}
	if values.Get("os") == "" {
		return nil, fmt.Errorf("checkout form has no os")
	}
	if spec.Hostname != "" {
		values.Set("server_label", spec.Hostname)
	}
	gateway, err := pickGateway(form, spec.Gateway)
	if err != nil {
		return nil, err
	}
	values.Set("payment_gateway_id", gateway)
	values.Set("promo_code", spec.Coupon)
	values.Del("use_wallet")
	// 条款勾选：与用户在页面上勾选一致（法律文件、AUP、隐私、所在国家可购买）。
	form.Find(`input[type="checkbox"][required]`).Each(func(_ int, box *goquery.Selection) {
		if name := box.AttrOr("name", ""); name != "" {
			values.Set(name, box.AttrOr("value", "1"))
		}
	})

	amount := price.Amount
	if spec.Qty > 1 {
		return nil, fmt.Errorf("%w: ppflight orders one server per checkout", provider.ErrOrderRejected)
	}
	co := &checkout{
		action:  htmlutil.Resolve(pageURL, cmp.Or(form.AttrOr("action", ""), "/buy/checkout")),
		referer: pageURL,
		values:  values,
		quote:   domain.Quote{Subtotal: amount, Discount: domain.Money{Currency: amount.Currency}, Total: amount},
		gateway: gatewayLabel(form, gateway),
	}
	return co, nil
}

// pickOS 按 value 精确匹配，其次按显示名包含（"debian 12" → debian-12-amd64，忽略大小写与分隔符）。
func pickOS(options *goquery.Selection, want string) (string, bool) {
	normalize := func(s string) string {
		return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == '-' || r == '_' || r == ' ' || r == '.' }), "")
	}
	target := normalize(want)
	value, found := "", false
	options.EachWithBreak(func(_ int, option *goquery.Selection) bool {
		v := option.AttrOr("value", "")
		if strings.EqualFold(v, want) {
			value, found = v, true
			return false
		}
		return true
	})
	if found {
		return value, true
	}
	options.EachWithBreak(func(_ int, option *goquery.Selection) bool {
		v := option.AttrOr("value", "")
		if strings.Contains(normalize(v), target) || strings.Contains(normalize(option.Text()), target) {
			value, found = v, true
			return false
		}
		return true
	})
	return value, found
}

// pickGateway 未指定时用页面默认选中项；可按 ID（1）、驱动名（stripe / digital_asset）或 usdt / crypto 指定。
func pickGateway(form *goquery.Selection, want string) (string, error) {
	radios := form.Find(`input[type="radio"][name="payment_gateway_id"]`).Not("[disabled]")
	if radios.Length() == 0 {
		return "", fmt.Errorf("checkout form has no payment gateway")
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		checked := radios.Filter("[checked]").First()
		if checked.Length() == 0 {
			checked = radios.First()
		}
		return checked.AttrOr("value", ""), nil
	}
	aliases := map[string]string{"usdt": "digital_asset", "usdc": "digital_asset", "crypto": "digital_asset", "alipay": "stripe", "card": "stripe"}
	driver := cmp.Or(aliases[want], want)
	value := ""
	radios.EachWithBreak(func(_ int, radio *goquery.Selection) bool {
		if radio.AttrOr("value", "") == want || strings.EqualFold(radio.AttrOr("data-payment-driver", ""), driver) {
			value = radio.AttrOr("value", "")
			return false
		}
		return true
	})
	if value == "" {
		return "", fmt.Errorf("%w: payment gateway %q not offered", provider.ErrOrderRejected, want)
	}
	return value, nil
}

func gatewayLabel(form *goquery.Selection, value string) string {
	radio := form.Find(`input[type="radio"][name="payment_gateway_id"][value="` + value + `"]`).First()
	return value + ":" + radio.AttrOr("data-payment-driver", "")
}

type promotionQuoteResponse struct {
	Quote *struct {
		FinalAmountMinor    json.Number `json:"final_amount_minor"`
		DiscountAmountMinor json.Number `json:"discount_amount_minor"`
		Duration            string      `json:"duration"`
	} `json:"quote"`
	ReasonCode string `json:"reason_code"`
	Message    string `json:"message"`
}

// promotionQuote 与页面「应用」按钮一致：POST /buy/promotion-quote（表单），422 为优惠码无效。
func (p *Provider) promotionQuote(ctx context.Context, env provider.Env, co *checkout, code string) error {
	form := url.Values{}
	for _, key := range []string{"_token", "plan_id", "billing_cycle", "os"} {
		form.Set(key, co.values.Get(key))
	}
	form.Set("promo_code", code)
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodPost,
		URL:    p.baseURL + promoQuotePath,
		Form:   form,
		Header: http.Header{"Accept": {"application/json"}, "X-Requested-With": {"XMLHttpRequest"}, "Referer": {co.referer}, "Origin": {p.baseURL}},
	})
	if err != nil {
		return fmt.Errorf("promotion quote: %w", err)
	}
	var data promotionQuoteResponse
	_ = json.Unmarshal(resp.Body, &data)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419 || isLoginURL(resp.URL):
		return provider.ErrSessionExpired
	case resp.StatusCode == http.StatusUnprocessableEntity || resp.StatusCode == http.StatusBadRequest || (resp.StatusCode == http.StatusOK && data.Quote == nil && (data.Message != "" || data.ReasonCode != "")):
		co.quote.CouponValid = false
		co.quote.Message = cmp.Or(data.Message, data.ReasonCode, "promotion code rejected")
		return nil
	case resp.StatusCode != http.StatusOK || data.Quote == nil:
		return fmt.Errorf("promotion quote http %d: %s", resp.StatusCode, snippet(resp.Body))
	}
	final, err1 := data.Quote.FinalAmountMinor.Int64()
	discount, err2 := data.Quote.DiscountAmountMinor.Int64()
	if err1 != nil || err2 != nil {
		return fmt.Errorf("promotion quote: bad amounts in %s", snippet(resp.Body))
	}
	currency := co.quote.Subtotal.Currency
	co.quote.Discount = domain.Money{Cents: discount, Currency: currency}
	co.quote.Total = domain.Money{Cents: final, Currency: currency}
	co.quote.CouponValid = true
	co.quote.Message = "promotion applied (" + cmp.Or(data.Quote.Duration, "first period") + ")"
	return nil
}

// checkoutResult 解析 POST /buy/checkout：
//   - 302 到外站（Stripe 托管支付页等）或本站账单 / 支付页：订单已生成，账单未付。
//   - 302 回配置页 / 套餐页：校验失败，错误在会话闪存里，跟一次读出提示。
//   - 302 到登录页：会话失效。
func (p *Provider) checkoutResult(ctx context.Context, env provider.Env, resp *fetch.Response, quote domain.Quote) (domain.OrderResult, error) {
	result := domain.OrderResult{Total: quote.Total}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419:
		return result, fmt.Errorf("%w: checkout auth/csrf expired (http %d)", provider.ErrSessionExpired, resp.StatusCode)
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusUnprocessableEntity:
		message := cmp.Or(jsonMessage(resp.Body), pageMessage(resp.Body), snippet(resp.Body))
		lower := strings.ToLower(message)
		if strings.Contains(lower, "sold out") || strings.Contains(lower, "out of stock") || strings.Contains(message, "售罄") {
			return result, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return result, fmt.Errorf("%w: checkout http %d: %s", provider.ErrOrderRejected, resp.StatusCode, message)
	case resp.StatusCode >= http.StatusBadRequest:
		return result, fmt.Errorf("checkout http %d: %s", resp.StatusCode, cmp.Or(jsonMessage(resp.Body), pageMessage(resp.Body), snippet(resp.Body)))
	case resp.StatusCode < 300 || resp.StatusCode >= 400:
		return result, fmt.Errorf("%w: checkout http %d: %s", errUnrecognizedResult, resp.StatusCode, snippet(resp.Body))
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return result, fmt.Errorf("%w: redirect without location", errUnrecognizedResult)
	}
	target := htmlutil.Resolve(p.baseURL+"/buy/checkout", location)
	parsed, err := url.Parse(target)
	if err != nil {
		return result, fmt.Errorf("%w: bad location %q", errUnrecognizedResult, location)
	}
	base, _ := url.Parse(p.baseURL)
	if sameHost := strings.EqualFold(strings.TrimPrefix(parsed.Host, "www."), strings.TrimPrefix(base.Host, "www.")); !sameHost {
		result.PayURL, result.Message = target, "order placed, redirected to external payment page"
		return result, nil
	}
	path := parsed.Path
	switch {
	case strings.HasPrefix(path, "/purchase-queue/"):
		return p.followQueue(ctx, env, target, result)
	case isLoginURL(target):
		return result, fmt.Errorf("%w: checkout redirected to login", provider.ErrSessionExpired)
	case path == "/" || strings.HasPrefix(path, "/buy"):
		message := ""
		if page, err := p.get(ctx, env, target); err == nil {
			message = pageMessage(page.Body)
		}
		lower := strings.ToLower(message)
		if strings.Contains(lower, "sold out") || strings.Contains(lower, "out of stock") || strings.Contains(message, "售罄") {
			return result, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return result, fmt.Errorf("%w: checkout returned to %s: %s", provider.ErrOrderRejected, path, cmp.Or(message, "no message"))
	}
	if match := invoicePattern.FindStringSubmatch(path); match != nil {
		result.InvoiceID = match[1]
		result.PayURL, result.Message = target, "order placed, invoice unpaid"
		return result, nil
	}
	lowerPath := strings.ToLower(path)
	if strings.Contains(lowerPath, "pay") || strings.Contains(lowerPath, "checkout") || strings.Contains(lowerPath, "invoice") || strings.Contains(lowerPath, "order") {
		result.PayURL, result.Message = target, "order placed, invoice unpaid"
		return result, nil
	}
	return result, fmt.Errorf("%w: checkout redirected to unexpected internal page %s", provider.ErrOrderRejected, path)
}

// queueStatus 排队页前端轮询的 /purchase-queue/<token>/status 返回（见站点 assets/checkout-queue.js）。
type queueStatus struct {
	State    string `json:"state"` // waiting / processing / complete / failed / expired
	Position int    `json:"position"`
	Message  string `json:"message"`
	Error    string `json:"error"`
	OrderURL string `json:"order_url"`
}

// 排队失败原因里表示售罄的错误码；queue_order_needs_attention 表示订单已建但账单未出。
var (
	queueSoldOutErrors   = map[string]bool{"plan_capacity_unavailable": true, "plan_unavailable": true}
	queueRecordedErrors  = map[string]bool{"queue_order_needs_attention": true}
	errQueueStatusFailed = errors.New("queue status unavailable")
)

// followQueue 跟进下单排队直到出结果。排队页本身不是失败：结算已被站点接受、按提交顺序处理。
// 优先轮询状态接口（排队页 HTML 不变，结果只在接口里）：
//   - complete：订单已建，找账单号（状态里的 order_url、排队页跳转 / 链接，或提交「继续付款」表单）；
//   - failed / expired：按错误码区分售罄（ErrOutOfStock）、订单已建但账单未出（按成功）与其它拒绝（ErrOrderRejected）；
//   - 接口不可用时退回看排队页本身是否跳到账单页 / 套餐页；
//   - 等到 queueWait 还在排队：按已下单返回（附排队页地址），避免重复下单。
func (p *Provider) followQueue(ctx context.Context, env provider.Env, queueURL string, result domain.OrderResult) (domain.OrderResult, error) {
	deadline := time.Now().Add(queueWait)
	var lastErr error
	lastState := ""
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				result.PayURL, result.Message = queueURL, "order queued by site, invoice not seen yet (check invoices)"
				return result, nil
			case <-time.After(queuePollInterval):
			}
		}
		status, err := p.queueStatus(ctx, env, queueURL)
		if errors.Is(err, provider.ErrSessionExpired) {
			return result, err
		}
		if err != nil {
			lastErr = err
			if res, done, pageErr := p.queuePage(ctx, env, queueURL, result); done {
				return res, pageErr
			}
			continue
		}
		if status.State != lastState {
			env.Logger().Info("ppflight purchase queue", "queue", queueURL, "state", status.State, "position", status.Position, "error", status.Error)
			lastState = status.State
		}
		switch status.State {
		case "complete":
			return p.queueComplete(ctx, env, queueURL, status, result), nil
		case "failed", "expired":
			message := cmp.Or(status.Message, status.Error, status.State)
			switch {
			case queueSoldOutErrors[status.Error]:
				return result, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
			case queueRecordedErrors[status.Error]:
				result.PayURL = cmp.Or(p.resolveLocal(status.OrderURL), queueURL)
				result.Message = "order recorded by purchase queue, invoice not ready: " + message
				return result, nil
			}
			return result, fmt.Errorf("%w: purchase queue %s (%s): %s", provider.ErrOrderRejected, status.State, cmp.Or(status.Error, "no code"), message)
		}
	}
	env.Logger().Warn("ppflight purchase queue still pending", "queue", queueURL, "state", lastState, "err", lastErr)
	result.PayURL, result.Message = queueURL, "order queued by site, invoice not seen yet (check invoices)"
	return result, nil
}

// queueStatus 读排队状态接口；登录失效（401/419、被跳到登录页）返回 ErrSessionExpired，其它异常返回 errQueueStatusFailed。
func (p *Provider) queueStatus(ctx context.Context, env provider.Env, queueURL string) (queueStatus, error) {
	target := strings.TrimRight(queueURL, "/") + "/status"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: target, Header: http.Header{"Accept": {"application/json"}, "Referer": {queueURL}}})
	if err != nil {
		return queueStatus{}, fmt.Errorf("%w: %w", errQueueStatusFailed, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == 419 || (resp.URL != "" && isLoginURL(resp.URL)) {
		return queueStatus{}, fmt.Errorf("%w: purchase queue status needs login", provider.ErrSessionExpired)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return queueStatus{}, fmt.Errorf("%w: http %d", errQueueStatusFailed, resp.StatusCode)
	}
	var status queueStatus
	if json.Unmarshal(resp.Body, &status) != nil {
		return queueStatus{}, fmt.Errorf("%w: not json: %s", errQueueStatusFailed, snippet(resp.Body))
	}
	switch status.State {
	case "waiting", "processing", "complete", "failed", "expired":
		return status, nil
	}
	return queueStatus{}, fmt.Errorf("%w: unknown state %q", errQueueStatusFailed, status.State)
}

// queueComplete 排队已出单：找账单号；找不到也按已下单返回（订单确实建好了）。
func (p *Provider) queueComplete(ctx context.Context, env provider.Env, queueURL string, status queueStatus, result domain.OrderResult) domain.OrderResult {
	if match := invoiceLinkPattern.FindStringSubmatch(status.OrderURL); match != nil {
		result.InvoiceID, result.PayURL, result.Message = match[1], p.resolveLocal(status.OrderURL), "order placed via purchase queue, invoice unpaid"
		return result
	}
	if res, done, err := p.queuePage(ctx, env, queueURL, result); done && err == nil {
		return res
	}
	if res, ok := p.queueContinue(ctx, env, queueURL, result); ok {
		return res
	}
	result.PayURL = cmp.Or(p.resolveLocal(status.OrderURL), queueURL)
	result.Message = "order placed via purchase queue, invoice not identified (check invoices)"
	return result
}

// queueContinue 提交排队页的「继续付款」表单（data-queue-continue），从跳转结果里取账单号。
func (p *Provider) queueContinue(ctx context.Context, env provider.Env, queueURL string, result domain.OrderResult) (domain.OrderResult, bool) {
	page, err := p.get(ctx, env, queueURL)
	if err != nil {
		return result, false
	}
	doc, err := htmlutil.Parse(page.Body)
	if err != nil {
		return result, false
	}
	form := doc.Find("form[data-queue-continue]").First()
	action := form.AttrOr("action", "")
	if action == "" {
		return result, false
	}
	values := url.Values{}
	form.Find("input[name]").Each(func(_ int, input *goquery.Selection) {
		values.Set(input.AttrOr("name", ""), input.AttrOr("value", ""))
	})
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: htmlutil.Resolve(queueURL, action), Form: values, Header: http.Header{"Referer": {queueURL}}})
	if err != nil {
		return result, false
	}
	final := cmp.Or(resp.URL, queueURL)
	if match := invoicePattern.FindStringSubmatch(pathOf(final)); match != nil {
		result.InvoiceID, result.PayURL, result.Message = match[1], final, "order placed via purchase queue, invoice unpaid"
		return result, true
	}
	if match := invoiceLinkPattern.FindSubmatch(resp.Body); match != nil {
		result.InvoiceID = string(match[1])
		result.PayURL = p.resolveLocal("/dashboard/invoices/" + result.InvoiceID)
		result.Message = "order placed via purchase queue, invoice unpaid"
		return result, true
	}
	return result, false
}

// queuePage 看排队页本身：跳到 / 链到账单页即成功；跳回套餐页 / 首页读提示（售罄或拒绝）；跳登录为会话失效。
// done=false 表示页面看不出结果（仍在排队或请求失败）。
func (p *Provider) queuePage(ctx context.Context, env provider.Env, queueURL string, result domain.OrderResult) (domain.OrderResult, bool, error) {
	page, err := p.get(ctx, env, queueURL)
	if err != nil {
		return result, false, nil
	}
	final := cmp.Or(page.URL, queueURL)
	finalPath := pathOf(final)
	if match := invoicePattern.FindStringSubmatch(finalPath); match != nil && strings.Contains(finalPath, "/invoice") {
		result.InvoiceID, result.PayURL, result.Message = match[1], final, "order placed via purchase queue, invoice unpaid"
		return result, true, nil
	}
	if match := invoiceLinkPattern.FindSubmatch(page.Body); match != nil {
		result.InvoiceID = string(match[1])
		result.PayURL = p.resolveLocal("/dashboard/invoices/" + result.InvoiceID)
		result.Message = "order placed via purchase queue, invoice unpaid"
		return result, true, nil
	}
	switch {
	case isLoginURL(final):
		return result, true, fmt.Errorf("%w: purchase queue redirected to login", provider.ErrSessionExpired)
	case finalPath == "/" || strings.HasPrefix(finalPath, "/buy"):
		message := pageMessage(page.Body)
		lower := strings.ToLower(message)
		if strings.Contains(lower, "sold out") || strings.Contains(lower, "out of stock") || strings.Contains(message, "售罄") {
			return result, true, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return result, true, fmt.Errorf("%w: purchase queue returned to %s: %s", provider.ErrOrderRejected, finalPath, cmp.Or(message, "no message"))
	}
	return result, false, nil
}

// resolveLocal 把站内相对路径补成绝对地址；空串或站外地址返回空串。
func (p *Provider) resolveLocal(path string) string {
	if path == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return ""
	}
	return htmlutil.Resolve(p.baseURL+"/", path)
}

func jsonMessage(body []byte) string {
	var data struct {
		Message string         `json:"message"`
		Errors  map[string]any `json:"errors"`
	}
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	parts := []string{}
	if data.Message != "" {
		parts = append(parts, data.Message)
	}
	for _, value := range data.Errors {
		if list, ok := value.([]any); ok && len(list) > 0 {
			parts = append(parts, fmt.Sprint(list[0]))
		}
	}
	return strings.Join(parts, "; ")
}

// snippet 响应正文开头，用于错误信息定位。
func snippet(body []byte) string {
	if !utf8.Valid(body) {
		return fmt.Sprintf("<binary %d bytes>", len(body))
	}
	text := strings.Join(strings.Fields(string(body)), " ")
	if len(text) > 300 {
		text = text[:300] + "…"
	}
	return text
}
