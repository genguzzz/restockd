package hkcloudx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// 锁单流程（需登录）：
//
//   - 下单页 GET /order/<pid>：表单 POST 回同一地址，字段 csrf（每会话一个）、months（1|12 单选）、os（下拉）、
//     label（备注名，可选）、ssh_key（可选）、backup（加购备份，不勾）。没有验证码，也没有优惠码输入框。
//   - 提交后生成账单（/invoices 下），在账单页选 USDT / 支付宝 / 账户余额付款；这里只生成未付款账单。
//   - 售罄套餐没有 /order/<pid> 链接，商品 ID（套餐名）到 pid 的映射从目录页 /order 读。

var (
	_ provider.Orderer = (*Provider)(nil)

	pidPattern       = regexp.MustCompile(`/order/(\d+)`)
	invoiceIDPattern = regexp.MustCompile(`/invoices?/([A-Za-z0-9_-]+)`)
	outOfStockText   = regexp.MustCompile(`(?i)库存不足|已售罄|售罄|缺货|无货|out of stock|sold out`)
	labelJunk        = regexp.MustCompile(`[^A-Za-z0-9.-]+`)
)

// orderForm 下单页解析结果。
type orderForm struct {
	pageURL string
	action  string
	values  url.Values
	// cycles 周期 -> months 取值与价格。
	cycles map[domain.BillingCycle]cycleOption
	order  []domain.BillingCycle
	osList []osOption
}

type cycleOption struct {
	months string
	price  domain.Money
	ok     bool
}

type osOption struct {
	value, label string
}

// monthsCycle months 单选值对应的周期。
func monthsCycle(months string) domain.BillingCycle {
	switch months {
	case "1":
		return domain.CycleMonthly
	case "3":
		return domain.CycleQuarterly
	case "6":
		return domain.CycleSemiannually
	case "12":
		return domain.CycleAnnually
	case "24":
		return domain.CycleBiennially
	case "36":
		return domain.CycleTriennially
	}
	return ""
}

// resolvePID 商品 ID（套餐名）或数字 pid -> pid：先查目录缓存，没有再拉一次目录页。
func (p *Provider) resolvePID(ctx context.Context, env provider.Env, productID string) (string, error) {
	if _, err := strconv.Atoi(productID); err == nil {
		return productID, nil
	}
	p.mu.Lock()
	pid := p.pids[productID]
	p.mu.Unlock()
	if pid != "" {
		return pid, nil
	}
	orderURL := p.baseURL + "/order"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: orderURL})
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: orderURL}
	}
	if _, err := p.parseOrder(resp.Body); err != nil {
		return "", err
	}
	p.mu.Lock()
	pid = p.pids[productID]
	p.mu.Unlock()
	if pid == "" {
		return "", fmt.Errorf("%w: %s has no order link (sold out or removed)", provider.ErrOutOfStock, productID)
	}
	return pid, nil
}

// loadOrderForm 打开下单页：未登录会被 303 到 /login。
func (p *Provider) loadOrderForm(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*orderForm, error) {
	pid, err := p.resolvePID(ctx, env, spec.ProductID)
	if err != nil {
		return nil, err
	}
	pageURL := p.baseURL + "/order/" + pid
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, err
	}
	if isLoginURL(resp.URL) {
		return nil, provider.ErrSessionExpired
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: order page %s not found", provider.ErrOutOfStock, pageURL)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	return parseOrderForm(resp.Body, pageURL)
}

func parseOrderForm(body []byte, pageURL string) (*orderForm, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	form := doc.Find(`main form[method="post"]`).FilterFunction(func(_ int, s *goquery.Selection) bool {
		return pidPattern.MatchString(s.AttrOr("action", "")) || s.Find(`input[name="months"]`).Length() > 0
	}).First()
	if form.Length() == 0 {
		message := cmp.Or(errorText(doc), htmlutil.CleanText(doc.Find("main").Text()))
		if outOfStockText.MatchString(message) {
			return nil, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return nil, fmt.Errorf("%w: order form not found on %s: %s", provider.ErrOrderRejected, pageURL, truncate(message, 200))
	}
	out := &orderForm{
		pageURL: pageURL,
		action:  htmlutil.Resolve(pageURL, cmp.Or(form.AttrOr("action", ""), pageURL)),
		values:  htmlutil.FormValues(form),
		cycles:  map[domain.BillingCycle]cycleOption{},
	}
	if out.values.Get("csrf") == "" {
		return nil, fmt.Errorf("order form on %s has no csrf token", pageURL)
	}
	form.Find(`input[name="months"]`).Each(func(_ int, radio *goquery.Selection) {
		months := radio.AttrOr("value", "")
		label := radio.Closest("label")
		cycle := cmp.Or(monthsCycle(months), htmlutil.ParseCycle(label.Text()))
		if cycle == "" {
			return
		}
		option := cycleOption{months: months}
		option.price, option.ok = htmlutil.ParseMoney(htmlutil.CleanText(label.Find(".cycle__price").Text()), "USD")
		if _, dup := out.cycles[cycle]; !dup {
			out.cycles[cycle] = option
			out.order = append(out.order, cycle)
		}
	})
	if len(out.cycles) == 0 {
		return nil, fmt.Errorf("order form on %s has no billing cycles", pageURL)
	}
	form.Find(`select[name="os"] option`).Each(func(_ int, option *goquery.Selection) {
		out.osList = append(out.osList, osOption{value: option.AttrOr("value", ""), label: htmlutil.CleanText(option.Text())})
	})
	// 加购备份另收费：不勾。
	out.values.Del("backup")
	return out, nil
}

// fill 按 spec 填表，返回选中周期的价格。
func (f *orderForm) fill(spec domain.OrderSpec) (domain.Money, domain.BillingCycle, error) {
	cycle := cmp.Or(spec.Cycle, f.order[0])
	option, ok := f.cycles[cycle]
	if !ok {
		if spec.Cycle != "" {
			return domain.Money{}, "", fmt.Errorf("%w: cycle %s not offered (have %v)", provider.ErrOrderRejected, spec.Cycle, f.order)
		}
		cycle, option = f.order[0], f.cycles[f.order[0]]
	}
	f.values.Set("months", option.months)
	if value := pickOS(f.osList, spec.OS); value != "" {
		f.values.Set("os", value)
	}
	if label := labelFor(spec.Hostname); label != "" {
		f.values.Set("label", label)
	}
	if key := strings.TrimSpace(spec.SSHKey); key != "" {
		f.values.Set("ssh_key", key)
	}
	return option.price, cycle, nil
}

// pickOS spec.OS 按取值或名称匹配；未指定时保留页面默认（Debian 12）。
func pickOS(list []osOption, want string) string {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return ""
	}
	compact := strings.NewReplacer(" ", "", ".", "", "-", "").Replace(want)
	for _, item := range list {
		if strings.EqualFold(item.value, want) || strings.EqualFold(item.label, want) {
			return item.value
		}
	}
	for _, item := range list {
		if strings.Contains(strings.ToLower(item.value), compact) || strings.Contains(strings.ToLower(item.label), want) {
			return item.value
		}
	}
	return ""
}

// labelFor 备注名限 [A-Za-z0-9][A-Za-z0-9.-]{0,31}。
func labelFor(hostname string) string {
	label := strings.Trim(labelJunk.ReplaceAllString(strings.TrimSpace(hostname), "-"), ".-")
	if len(label) > 32 {
		label = strings.TrimRight(label[:32], ".-")
	}
	return label
}

func quoteFor(price domain.Money, qty int, coupon string) domain.Quote {
	total := domain.Money{Cents: price.Cents * int64(max(qty, 1)), Currency: price.Currency}
	quote := domain.Quote{Subtotal: total, Total: total, Discount: domain.Money{Currency: price.Currency}, CouponValid: coupon == ""}
	if coupon != "" {
		quote.Message = "site has no coupon field; coupon ignored"
	}
	return quote
}

// Quote 实现 provider.Orderer：价格直接读下单页上的周期价（没有优惠码，不需要提交）。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	form, err := p.loadOrderForm(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	price, _, err := form.fill(spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return quoteFor(price, max(spec.Qty, 1), strings.TrimSpace(spec.Coupon)), nil
}

// PlaceOrder 实现 provider.Orderer：每台单独提交一次（下单页一次只开一台）；dry_run 填好表单后停在提交前。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	if coupon := strings.TrimSpace(spec.Coupon); coupon != "" {
		return domain.OrderResult{}, fmt.Errorf("%w: %s: site does not support promo codes", provider.ErrCouponInvalid, coupon)
	}
	form, err := p.loadOrderForm(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	price, cycle, err := form.fill(spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	qty := max(spec.Qty, 1)
	quote := quoteFor(price, qty, spec.Coupon)
	summary := fmt.Sprintf("%s months=%s os=%s", cycle, form.values.Get("months"), form.values.Get("os"))
	if spec.DryRun {
		return domain.OrderResult{Total: quote.Total, Message: "dry run: stopped before submit; " + summary}, nil
	}
	var out domain.OrderResult
	for i := range qty {
		if i > 0 {
			if form, err = p.loadOrderForm(ctx, env, spec); err != nil {
				return out, fmt.Errorf("order %d/%d: %w", i+1, qty, err)
			}
			if _, _, err = form.fill(spec); err != nil {
				return out, err
			}
		}
		result, err := p.submit(ctx, env, form)
		if err != nil {
			if i == 0 {
				return domain.OrderResult{}, err
			}
			return out, fmt.Errorf("order %d/%d: %w", i+1, qty, err)
		}
		out.InvoiceID = joinID(out.InvoiceID, result.InvoiceID)
		out.PayURL = cmp.Or(out.PayURL, result.PayURL)
	}
	out.Total = quote.Total
	out.Message = "order placed (unpaid invoice): " + summary
	return out, nil
}

// submit 提交下单表单：成功后会跳到账单页；仍停在下单页且带错误提示则为站点拒绝。
func (p *Provider) submit(ctx context.Context, env provider.Env, form *orderForm) (domain.OrderResult, error) {
	header := http.Header{"Origin": {p.baseURL}, "Referer": {form.pageURL}}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: form.action, Form: form.values, Header: header})
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("submit order: %w", err)
	}
	if isLoginURL(resp.URL) {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	return parseSubmitResult(resp)
}

func parseSubmitResult(resp *fetch.Response) (domain.OrderResult, error) {
	if resp.StatusCode == http.StatusUnauthorized {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests {
		return domain.OrderResult{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if message := errorText(doc); message != "" || resp.StatusCode >= http.StatusBadRequest {
		message = cmp.Or(message, htmlutil.Title(resp.Body), http.StatusText(resp.StatusCode))
		if outOfStockText.MatchString(message) {
			return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	out := domain.OrderResult{PayURL: resp.URL}
	if match := invoiceIDPattern.FindStringSubmatch(resp.URL); match != nil {
		out.InvoiceID = match[1]
		return out, nil
	}
	if pidPattern.MatchString(resp.URL) {
		// 没有错误提示却回到了下单页：多半是表单校验没过。
		return domain.OrderResult{}, fmt.Errorf("%w: still on order page after submit: %s", provider.ErrOrderRejected, truncate(htmlutil.CleanText(doc.Find("main").Text()), 200))
	}
	if href := doc.Find(`main a[href*="/invoices/"]`).First().AttrOr("href", ""); href != "" {
		out.PayURL = htmlutil.Resolve(resp.URL, href)
		if match := invoiceIDPattern.FindStringSubmatch(href); match != nil {
			out.InvoiceID = match[1]
			return out, nil
		}
	}
	return domain.OrderResult{}, fmt.Errorf("%w: unexpected submit page %s (no invoice reference)", provider.ErrOrderRejected, resp.URL)
}

// errorText 页面上的错误提示（忽略顶部常驻公告 .notice）。
func errorText(doc *goquery.Document) string {
	return htmlutil.CleanText(doc.Find(".alert--error, .alert--danger, .alert--bad").Not(".notice").First().Text())
}

func isLoginURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Path == "/login" || strings.HasPrefix(u.Path, "/login/"))
}

func joinID(have, add string) string {
	switch {
	case have == "":
		return add
	case add == "":
		return have
	}
	return have + "," + add
}

func truncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

var errNoBalance = errors.New("balance not found on account page")
