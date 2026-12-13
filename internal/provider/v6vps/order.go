package v6vps

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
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
//   - 下单页 GET /order/<pid>（未登录时只显示「请先登录后再下单」）：表单 POST 回同一地址，字段 csrf（每会话一个，
//     与登录页的不同）、months（1/3/6/12 单选）、promo（优惠码，可选）、root_password（必填，10–64 位含大小写和数字）、
//     gateway（隐藏域 v6alipay）、agree=1。没有验证码。
//   - 提交后进入付款页（选支付宝 / USDT，可用余额抵扣），此时已生成未付款账单，可在 /my/invoices 取消；这里停在付款页。
//   - 优惠码只在提交时校验（页面没有单独的校验接口），dry_run 无法确认是否有效。
//   - 缺货套餐没有 /order/<pid> 链接，商品 ID（套餐名）到 pid 的映射从 /store 读。

var (
	_ provider.Orderer = (*Provider)(nil)

	payIDPattern   = regexp.MustCompile(`/(?:invoices?|pay|checkout|my/orders?)/([A-Za-z0-9_-]+)`)
	outOfStockText = regexp.MustCompile(`(?i)库存不足|已售罄|售罄|缺货|无货|out of stock|sold out`)
	couponText     = regexp.MustCompile(`(?i)优惠码|促销码|折扣码|promo|coupon`)
)

type orderForm struct {
	pageURL string
	action  string
	values  url.Values
	cycles  map[domain.BillingCycle]cycleOption
	order   []domain.BillingCycle
}

type cycleOption struct {
	months string
	price  domain.Money
}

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

// resolvePID 商品 ID（套餐名）或数字 pid -> pid：先查目录缓存，没有再拉一次 /store。
func (p *Provider) resolvePID(ctx context.Context, env provider.Env, productID string) (string, error) {
	if _, err := strconv.Atoi(productID); err == nil {
		return productID, nil
	}
	if pid := p.pid(productID); pid != "" {
		return pid, nil
	}
	if _, err := p.Catalog(ctx, env); err != nil {
		return "", err
	}
	if pid := p.pid(productID); pid != "" {
		return pid, nil
	}
	return "", fmt.Errorf("%w: %s has no order link (sold out or removed)", provider.ErrOutOfStock, productID)
}

func (p *Provider) pid(productID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pids[productID]
}

func (p *Provider) loadOrderForm(ctx context.Context, env provider.Env, productID string) (*orderForm, error) {
	pid, err := p.resolvePID(ctx, env, productID)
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
		return s.Find(`input[name="months"]`).Length() > 0
	}).First()
	if form.Length() == 0 {
		main := htmlutil.CleanText(doc.Find("main").Text())
		switch {
		case doc.Find(`main a[href="/login"]`).Length() > 0:
			return nil, provider.ErrSessionExpired // 「请先登录后再下单」
		case outOfStockText.MatchString(main):
			return nil, fmt.Errorf("%w: %s", provider.ErrOutOfStock, truncate(main, 200))
		}
		return nil, fmt.Errorf("%w: order form not found on %s: %s", provider.ErrOrderRejected, pageURL, truncate(cmp.Or(errorText(doc), main), 200))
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
		price, _ := htmlutil.ParseMoney(htmlutil.CleanText(label.Find(".opt-r").Text()), "USD")
		if _, dup := out.cycles[cycle]; !dup {
			out.cycles[cycle] = cycleOption{months: months, price: price}
			out.order = append(out.order, cycle)
		}
	})
	if len(out.cycles) == 0 {
		return nil, fmt.Errorf("order form on %s has no billing cycles", pageURL)
	}
	return out, nil
}

// fill 按 spec 填表：周期、优惠码、root 密码（未指定时随机生成）、勾选同意条款。返回选中周期的页面价格。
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
	f.values.Set("promo", strings.TrimSpace(spec.Coupon))
	password := spec.Options["root_password"]
	if !validRootPassword(password) {
		var err error
		if password, err = randomRootPassword(); err != nil {
			return domain.Money{}, "", err
		}
	}
	f.values.Set("root_password", password)
	f.values.Set("agree", "1")
	if gateway := strings.TrimSpace(spec.Gateway); gateway != "" && strings.HasPrefix(gateway, "v6") {
		f.values.Set("gateway", gateway)
	}
	return option.price, cycle, nil
}

// validRootPassword 站点规则：10–64 位，含大写、小写字母和数字。
func validRootPassword(password string) bool {
	if len(password) < 10 || len(password) > 64 {
		return false
	}
	var upper, lower, digit bool
	for _, r := range password {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= '0' && r <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}

const passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"

func randomRootPassword() (string, error) {
	for {
		buf := make([]byte, 16)
		for i := range buf {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passwordAlphabet))))
			if err != nil {
				return "", err
			}
			buf[i] = passwordAlphabet[n.Int64()]
		}
		if password := string(buf); validRootPassword(password) {
			return password, nil
		}
	}
}

func quoteFor(price domain.Money, qty int, coupon string) domain.Quote {
	total := domain.Money{Cents: price.Cents * int64(max(qty, 1)), Currency: price.Currency}
	quote := domain.Quote{Subtotal: total, Total: total, Discount: domain.Money{Currency: price.Currency}, CouponValid: coupon == ""}
	if coupon != "" {
		quote.Message = "coupon is only checked by the site on submit; total shown before discount"
	}
	return quote
}

// Quote 实现 provider.Orderer：读下单页上所选周期的价格。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	form, err := p.loadOrderForm(ctx, env, spec.ProductID)
	if err != nil {
		return domain.Quote{}, err
	}
	price, _, err := form.fill(spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return quoteFor(price, max(spec.Qty, 1), spec.Coupon), nil
}

// PlaceOrder 实现 provider.Orderer：每台单独提交一次；dry_run 填好表单后停在提交前。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	form, err := p.loadOrderForm(ctx, env, spec.ProductID)
	if err != nil {
		return domain.OrderResult{}, err
	}
	price, cycle, err := form.fill(spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	qty := max(spec.Qty, 1)
	quote := quoteFor(price, qty, spec.Coupon)
	summary := fmt.Sprintf("%s months=%s gateway=%s", cycle, form.values.Get("months"), form.values.Get("gateway"))
	if spec.Coupon != "" {
		summary += " promo=" + spec.Coupon
	}
	if spec.DryRun {
		return domain.OrderResult{Total: quote.Total, Message: "dry run: stopped before submit; " + summary}, nil
	}
	var out domain.OrderResult
	placed := 0
	for i := range qty {
		if i > 0 {
			if form, err = p.loadOrderForm(ctx, env, spec.ProductID); err != nil {
				out.Total = domain.Money{Cents: price.Cents * int64(placed), Currency: price.Currency}
				return out, fmt.Errorf("order %d/%d: %w", i+1, qty, err)
			}
			if _, _, err = form.fill(spec); err != nil {
				out.Total = domain.Money{Cents: price.Cents * int64(placed), Currency: price.Currency}
				return out, err
			}
		}
		result, err := p.submit(ctx, env, form, spec.Coupon)
		if err != nil {
			if i == 0 {
				return domain.OrderResult{}, err
			}
			out.Total = domain.Money{Cents: price.Cents * int64(placed), Currency: price.Currency}
			return out, fmt.Errorf("order %d/%d: %w", i+1, qty, err)
		}
		placed++
		out.InvoiceID = joinID(out.InvoiceID, result.InvoiceID)
		out.PayURL = cmp.Or(out.PayURL, result.PayURL)
	}
	out.Total = quote.Total
	out.Message = "order placed (unpaid, pay on the site; root password was generated randomly, reset it in the panel): " + summary
	return out, nil
}

func (p *Provider) submit(ctx context.Context, env provider.Env, form *orderForm, coupon string) (domain.OrderResult, error) {
	header := http.Header{"Origin": {p.baseURL}, "Referer": {form.pageURL}}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: form.action, Form: form.values, Header: header})
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("submit order: %w", err)
	}
	if isLoginURL(resp.URL) {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	return parseSubmitResult(resp, coupon)
}

// parseSubmitResult 成功会离开下单页（到付款页 / 账单页）；仍在下单页或带 .err-box 为站点拒绝。
func parseSubmitResult(resp *fetch.Response, coupon string) (domain.OrderResult, error) {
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
	if doc.Find(`main a[href="/login"]`).Length() > 0 && doc.Find(`main form input[name="root_password"]`).Length() == 0 && !payIDPattern.MatchString(resp.URL) {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	stillOnForm := doc.Find(`main form input[name="root_password"]`).Length() > 0
	if message := errorText(doc); message != "" || stillOnForm || resp.StatusCode >= http.StatusBadRequest {
		message = cmp.Or(message, htmlutil.Title(resp.Body), http.StatusText(resp.StatusCode))
		switch {
		case outOfStockText.MatchString(message):
			return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		case coupon != "" && couponText.MatchString(message):
			return domain.OrderResult{}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, message)
		}
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	out := domain.OrderResult{PayURL: resp.URL}
	if match := payIDPattern.FindStringSubmatch(resp.URL); match != nil {
		out.InvoiceID = match[1]
		return out, nil
	}
	if href := doc.Find(`main a[href*="/invoices/"], main a[href*="/invoice/"]`).First().AttrOr("href", ""); href != "" {
		out.PayURL = htmlutil.Resolve(resp.URL, href)
		if match := payIDPattern.FindStringSubmatch(href); match != nil {
			out.InvoiceID = match[1]
			return out, nil
		}
	}
	return domain.OrderResult{}, fmt.Errorf("%w: unexpected submit page %s (no invoice/payment reference)", provider.ErrOrderRejected, resp.URL)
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
