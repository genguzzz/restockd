package blesta

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// 下单流程（Blesta Order 插件，登录态来自导入的 Cookie：登录 / 注册页有 reCAPTCHA，结算没有）：
//
//  1. 清空购物车：购物车存在会话里，上次残留的套餐会混进这一单。
//  2. GET /order/config/index/<form>/?group_id=G&pricing_id=P：选周期对应的 pricing_id，填主机名（必须是完整域名），
//     其余可配置项保留页面默认值。
//  3. POST 配置 → 购物车。无货时站点把套餐移出购物车（「removed from your cart because of package restrictions」）。
//  4. 有优惠码时 POST /order/cart/applycoupon/<form>。
//  5. 试下单到此为止：读总价、清空购物车。
//  6. POST /order/checkout/index/<form>（agree_tos）；出现支付方式表单就选好再提交；从最终页面取账单号与支付链接。

var (
	_ provider.Orderer        = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

type page struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func (pg *page) url() string { return pg.resp.URL }

func (p *Provider) do(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	return &page{resp: resp, doc: doc}, nil
}

func (p *Provider) get(ctx context.Context, env provider.Env, path string) (*page, error) {
	return p.do(ctx, env, &fetch.Request{Method: http.MethodGet, URL: htmlutil.Resolve(p.baseURL+"/", path)})
}

// post 提交 form 所在页面的表单（action 相对 base 解析）。
func (p *Provider) post(ctx context.Context, env provider.Env, base, action string, values url.Values) (*page, error) {
	return p.do(ctx, env, &fetch.Request{Method: http.MethodPost, URL: htmlutil.Resolve(base, action), Form: values, Header: http.Header{"Referer": {base}}})
}

// loggedIn Blesta 客户区页面带退出链接（/client/logout 表单或链接）。
func loggedIn(doc *goquery.Document) bool {
	return doc.Find(`a[href*="/client/logout"], form[action*="/client/logout"]`).Length() > 0
}

// CheckSession 实现 provider.SessionChecker：客户区首页带退出链接即已登录。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	pg, err := p.get(ctx, env, "/client/")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if !loggedIn(pg.doc) || strings.Contains(pg.url(), "/client/login") {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return provider.SessionInfo{Identity: cmp.Or(clientName(pg.doc), clientTitle(pg.doc))}, nil
}

var clientTitlePattern = regexp.MustCompile(`Client #\d+`)

// clientTitle 客户区标题里的客户编号（如「Client #1908 | LowEndRack」），取不到客户名时用。
func clientTitle(doc *goquery.Document) string {
	return clientTitlePattern.FindString(doc.Find("title").First().Text())
}

// clientName 顶栏客户名（Blesta 默认主题：导航里带用户图标的下拉菜单）。
func clientName(doc *goquery.Document) string {
	name := ""
	doc.Find(".navbar .dropdown-toggle").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		if a.Find(".fa-user, .fa-user-circle").Length() > 0 || strings.Contains(a.AttrOr("href", ""), "/client/") {
			name = htmlutil.CleanText(a.Text())
			return name == ""
		}
		return true
	})
	return name
}

// Quote 实现 provider.Orderer：加购物车、套优惠码、读总价，然后清空购物车。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	cart, err := p.fillCart(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	quote := cartQuote(cart.doc, p.currency, spec.Coupon)
	p.emptyCart(ctx, env, cart)
	return quote, nil
}

// PlaceOrder 实现 provider.Orderer。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	cart, err := p.fillCart(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	quote := cartQuote(cart.doc, p.currency, spec.Coupon)
	checkout, err := p.checkoutForm(ctx, env, cart)
	if err != nil {
		p.emptyCart(ctx, env, cart)
		return domain.OrderResult{}, err
	}
	if spec.DryRun {
		p.emptyCart(ctx, env, cart)
		return domain.OrderResult{Total: quote.Total, Message: "dry run: stopped before checkout; " + cartSummary(cart.doc)}, nil
	}
	values := htmlutil.FormValues(checkout)
	values.Set("agree_tos", cmp.Or(checkout.Find(`input[name="agree_tos"]`).AttrOr("value", ""), "true"))
	// 结算表单提交后订单可能已经建好：之后的任何错误都不能重试，否则每次重试多下一单
	// （2026-12-19 VPS.Taxi 因此一次锁了 3 单），统一包装 ErrOrderRejected。
	// 结算前记下已有订单号：结算后无论页面报什么，都以订单历史里有没有新单为准。
	known, snapErr := p.orderNumbers(ctx, env)
	out, err := p.checkout(ctx, env, spec, cart, checkout, values, quote)
	if snapErr == nil {
		if placed, ok := p.newOrder(ctx, env, known); ok {
			if err == nil {
				out.OrderID = placed.OrderID
				return out, nil
			}
			// 页面报错但订单已经建好（VPS.Taxi：结算后的支付方式页提示要选支付方式）：按成功处理，人去付款。
			placed.Total = quote.Total
			placed.Message = "order placed; site page said: " + err.Error()
			return placed, nil
		}
	}
	return out, err
}

// checkout 提交结算表单（及其后的支付方式页），返回结果。
func (p *Provider) checkout(ctx context.Context, env provider.Env, spec domain.OrderSpec, cart *page, checkout *goquery.Selection, values url.Values, quote domain.Quote) (domain.OrderResult, error) {
	result, err := p.post(ctx, env, cart.url(), checkout.AttrOr("action", ""), values)
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("%w: checkout: %w", provider.ErrOrderRejected, err)
	}
	// 结算后停在选支付方式页：已经有账单号就算下单成功，留给人去付款；
	// 只有指定了网关（或还没出账单，比如结算前要先选支付方式）才代选并提交，最多两轮。
	for range 2 {
		form := gatewayForm(result.doc)
		if form == nil {
			break
		}
		gateway := pickGateway(form, spec.Gateway)
		if gateway == "" && invoicePattern.MatchString(result.url()) {
			break
		}
		values := htmlutil.FormValues(form)
		if gateway != "" {
			values.Set(gatewayField(form), gateway)
		}
		if form.Find(`input[name="agree_tos"]`).Length() > 0 {
			values.Set("agree_tos", cmp.Or(form.Find(`input[name="agree_tos"]`).AttrOr("value", ""), "true"))
		}
		next, err := p.post(ctx, env, result.url(), form.AttrOr("action", result.url()), values)
		if err != nil {
			return domain.OrderResult{}, fmt.Errorf("%w: checkout payment step (%s): %w", provider.ErrOrderRejected, result.url(), err)
		}
		if invoicePattern.MatchString(result.url()) && !invoicePattern.MatchString(next.url()) && errorText(next.doc) != "" {
			// 已出账单、只是代选网关失败：订单还在，按成功返回原付款页。
			break
		}
		result = next
	}
	if message := errorText(result.doc); message != "" && !strings.Contains(result.url(), "/pay") && !strings.Contains(result.url(), "/invoice") {
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	out := domain.OrderResult{Total: quote.Total, PayURL: result.url()}
	if m := invoicePattern.FindStringSubmatch(result.url()); m != nil {
		out.InvoiceID = m[1]
	} else if m := invoiceTextPattern.FindStringSubmatch(htmlutil.CleanText(result.doc.Text())); m != nil {
		out.InvoiceID = m[1]
	}
	if out.InvoiceID == "" && strings.Contains(result.url(), "/order/cart") {
		return domain.OrderResult{}, fmt.Errorf("%w: checkout did not leave the cart (%s): %s", provider.ErrOrderRejected, result.url(), cmp.Or(errorText(result.doc), cartSummary(result.doc)))
	}
	out.Message = "order placed: " + htmlutil.CleanText(result.doc.Find("title").First().Text())
	return out, nil
}

// checkoutForm 购物车页的结算表单。Blesta 自带模板（如 VPS.Taxi 的 vpstaxi_v2）的购物车页不直接输出它：
// cart.js 再 AJAX 拉 /order/signup/index/<表单>（JSON 字符串包着 HTML，已登录时是退出 + 结算表单）填进 #create-account。
func (p *Provider) checkoutForm(ctx context.Context, env provider.Env, cart *page) (*goquery.Selection, error) {
	if form := cart.doc.Find(`form[action*="/checkout/"]`).First(); form.Length() > 0 {
		return form, nil
	}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodGet,
		URL:    p.baseURL + "/order/signup/index/" + url.PathEscape(p.form),
		Header: http.Header{"X-Requested-With": {"XMLHttpRequest"}, "Accept": {"application/json"}, "Referer": {cart.url()}},
	})
	if err != nil {
		return nil, fmt.Errorf("load checkout form: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("load checkout form: %w", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL})
	}
	body := resp.Body
	var fragment string
	if json.Unmarshal(body, &fragment) == nil {
		body = []byte(fragment)
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("load checkout form: %w", err)
	}
	if form := doc.Find(`form[action*="/checkout/"]`).First(); form.Length() > 0 {
		return form, nil
	}
	if !loggedIn(doc) {
		return nil, provider.ErrSessionExpired
	}
	return nil, fmt.Errorf("checkout form not found on cart page (%s): %s", cart.url(), cmp.Or(errorText(cart.doc), cartSummary(cart.doc)))
}

// orderNumbers 订单历史（/order/orders/）里已有的订单号。
func (p *Provider) orderNumbers(ctx context.Context, env provider.Env) (map[string]bool, error) {
	orders, err := p.get(ctx, env, "/order/orders/")
	if err != nil {
		return nil, err
	}
	if !loggedIn(orders.doc) {
		return nil, provider.ErrSessionExpired
	}
	known := map[string]bool{}
	for _, row := range orderRows(orders.doc) {
		known[row.number] = true
	}
	return known, nil
}

type orderRow struct {
	number, status, invoice string
}

// orderRows 解析订单历史表：列按表头（Order # / Status / Invoice #）定位。
func orderRows(doc *goquery.Document) []orderRow {
	table := doc.Find("table#orders").First()
	cols := map[string]int{}
	table.Find("thead th").Each(func(i int, th *goquery.Selection) {
		switch label := strings.ToLower(htmlutil.CleanText(th.Text())); {
		case strings.HasPrefix(label, "order"):
			cols["number"] = i
		case strings.HasPrefix(label, "status"):
			cols["status"] = i
		case strings.HasPrefix(label, "invoice"):
			cols["invoice"] = i
		}
	})
	if _, ok := cols["number"]; !ok {
		return nil
	}
	var rows []orderRow
	table.Find("tbody tr").Each(func(_ int, tr *goquery.Selection) {
		cells := tr.Children()
		cell := func(key string) string {
			i, ok := cols[key]
			if !ok {
				return ""
			}
			return htmlutil.CleanText(cells.Eq(i).Text())
		}
		if number := cell("number"); number != "" {
			rows = append(rows, orderRow{number: number, status: cell("status"), invoice: cell("invoice")})
		}
	})
	return rows
}

// newOrder 订单历史里不在 known 中的最新订单（列表按下单时间倒序），连同账单付款链接。
func (p *Provider) newOrder(ctx context.Context, env provider.Env, known map[string]bool) (domain.OrderResult, bool) {
	orders, err := p.get(ctx, env, "/order/orders/")
	if err != nil {
		return domain.OrderResult{}, false
	}
	for _, row := range orderRows(orders.doc) {
		if known[row.number] || strings.EqualFold(row.status, "canceled") {
			continue
		}
		out := domain.OrderResult{OrderID: row.number, PayURL: p.baseURL + "/client/invoices/", Message: "order placed: " + row.number + " " + row.status}
		if invoices, err := p.get(ctx, env, "/client/invoices/"); err == nil && row.invoice != "" {
			invoices.doc.Find("tr").EachWithBreak(func(_ int, tr *goquery.Selection) bool {
				if htmlutil.CleanText(tr.Children().First().Text()) != row.invoice {
					return true
				}
				if href, ok := tr.Find(`a[href*="/pay/method/"]`).First().Attr("href"); ok {
					out.PayURL = htmlutil.Resolve(p.baseURL+"/", href)
					if m := invoicePattern.FindStringSubmatch(href); m != nil {
						out.InvoiceID = m[1]
					}
				}
				return false
			})
		}
		if out.InvoiceID == "" {
			out.InvoiceID = row.invoice
		}
		return out, true
	}
	return domain.OrderResult{}, false
}

var (
	invoicePattern     = regexp.MustCompile(`/(?:pay/(?:method|index)|invoices?/view|invoice)/(\d+)`)
	invoiceTextPattern = regexp.MustCompile(`(?i)invoice\s*#?\s*(\d+)`)
	removedPattern     = regexp.MustCompile(`(?i)removed from your cart|package restrictions|out of stock|no longer available`)
	hostnamePattern    = regexp.MustCompile(`(?i)^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
	hostnameJunk       = regexp.MustCompile(`[^a-zA-Z0-9-]+`)
	subtotalPattern    = regexp.MustCompile(`(?i)subtotal:?\s*([^\s]+)`)
)

// fillCart 清空购物车、配置套餐并加入购物车、套优惠码，返回购物车页。
func (p *Provider) fillCart(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*page, error) {
	cart, err := p.get(ctx, env, "/order/cart/index/"+url.PathEscape(p.form))
	if err != nil {
		return nil, fmt.Errorf("cart: %w", err)
	}
	if !loggedIn(cart.doc) {
		return nil, provider.ErrSessionExpired
	}
	p.emptyCart(ctx, env, cart)
	group, err := p.groupOf(ctx, env, spec.ProductID)
	if err != nil {
		return nil, err
	}
	var added *page
	for range max(spec.Qty, 1) {
		// Blesta 每提交一次配置只往购物车加一件：数量 N 就配置 N 次。
		if added, err = p.addPackage(ctx, env, spec, group); err != nil {
			return nil, err
		}
	}
	if spec.Coupon != "" {
		couponForm := added.doc.Find(`form[action*="applycoupon"]`).First()
		if couponForm.Length() == 0 {
			return nil, fmt.Errorf("%w: coupon form not found", provider.ErrCouponInvalid)
		}
		values := htmlutil.FormValues(couponForm)
		values.Set("coupon", spec.Coupon)
		applied, err := p.post(ctx, env, added.url(), couponForm.AttrOr("action", ""), values)
		if err != nil {
			return nil, fmt.Errorf("apply coupon: %w", err)
		}
		if message := errorText(applied.doc); message != "" && strings.Contains(strings.ToLower(message), "coupon") {
			p.emptyCart(ctx, env, applied)
			return nil, fmt.Errorf("%w: %s", provider.ErrCouponInvalid, message)
		}
		added = applied
	}
	return added, nil
}

// addPackage 打开套餐配置页、选周期、填主机名并提交，返回提交后跳到的购物车页。
func (p *Provider) addPackage(ctx context.Context, env provider.Env, spec domain.OrderSpec, group string) (*page, error) {
	configURL := p.baseURL + "/order/config/index/" + url.PathEscape(p.form) + "/?group_id=" + url.QueryEscape(group) + "&pricing_id=" + url.QueryEscape(spec.ProductID)
	config, err := p.do(ctx, env, &fetch.Request{Method: http.MethodGet, URL: configURL})
	if err != nil {
		return nil, fmt.Errorf("configure: %w", err)
	}
	form := config.doc.Find(`form`).FilterFunction(func(_ int, f *goquery.Selection) bool {
		return f.Find(`[name="pricing_id"]`).Length() > 0
	}).First()
	if form.Length() == 0 {
		if removedPattern.MatchString(config.doc.Text()) {
			return nil, provider.ErrOutOfStock
		}
		return nil, fmt.Errorf("configure form not found (%s, title %q)", config.url(), htmlutil.Title(config.resp.Body))
	}
	values := htmlutil.FormValues(form)
	if pricing := pricingFor(form, spec.Cycle); pricing != "" {
		values.Set("pricing_id", pricing)
	} else if spec.Cycle != "" {
		return nil, fmt.Errorf("cycle %s not offered for package %s", spec.Cycle, spec.ProductID)
	}
	for key, value := range spec.Options {
		values.Set(key, value)
	}
	form.Find(`input[name$="hostname"]`).Each(func(_ int, input *goquery.Selection) {
		name := input.AttrOr("name", "")
		if _, set := spec.Options[name]; !set {
			values.Set(name, orderHostname(spec.Hostname, p.shortHost))
		}
	})
	added, err := p.post(ctx, env, config.url(), form.AttrOr("action", config.url()), values)
	if err != nil {
		return nil, fmt.Errorf("add to cart: %w", err)
	}
	if strings.Contains(added.url(), "/order/config/") {
		return nil, fmt.Errorf("configure rejected: %s", cmp.Or(errorText(added.doc), "still on the configure page"))
	}
	if cartEmpty(added.doc) {
		if message := errorText(added.doc); removedPattern.MatchString(message) {
			return nil, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return nil, fmt.Errorf("cart is empty after adding package %s: %s", spec.ProductID, errorText(added.doc))
	}
	return added, nil
}

// groupOf 套餐所在分组：Catalog 时记下；重启后还没轮询过就现抓一次目录。
func (p *Provider) groupOf(ctx context.Context, env provider.Env, pricingID string) (string, error) {
	if group, ok := p.knownGroup(pricingID); ok {
		return group, nil
	}
	if _, err := p.Catalog(ctx, env); err != nil {
		return "", fmt.Errorf("locate package %s: %w", pricingID, err)
	}
	if group, ok := p.knownGroup(pricingID); ok {
		return group, nil
	}
	return "", fmt.Errorf("package %s not found on order form %s", pricingID, p.form)
}

func (p *Provider) knownGroup(pricingID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	group, ok := p.groupByPricing[pricingID]
	return group, ok
}

func (p *Provider) rememberGroups(products []domain.Product) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, product := range products {
		p.groupByPricing[product.ID] = product.Group
		for _, price := range product.Prices {
			p.groupByPricing[price.RefID] = product.Group
		}
	}
}

// pricingFor 配置页 pricing_id 下拉框里对应周期的选项；cycle 为空取当前选中项。
func pricingFor(form *goquery.Selection, cycle domain.BillingCycle) string {
	selected := ""
	form.Find(`select[name="pricing_id"] option, input[name="pricing_id"]`).EachWithBreak(func(_ int, option *goquery.Selection) bool {
		value := option.AttrOr("value", "")
		if cycle == "" {
			if _, ok := option.Attr("selected"); ok || selected == "" {
				selected = value
			}
			return true
		}
		if parseCycle(cmp.Or(option.AttrOr("data-period", ""), option.Text())) == cycle {
			selected = value
			return false
		}
		return true
	})
	return selected
}

// orderHostname 下单主机名。默认必须是完整域名（LowEndRack 拒收「gugu-test」）：不带点时补 .example.com；
// short 时反过来只留第一段（VPS.Taxi 拒收带点的主机名）。没给就生成 vps-<6 位 hex>。
func orderHostname(hostname string, short bool) string {
	hostname = strings.TrimSpace(hostname)
	if short {
		hostname, _, _ = strings.Cut(hostname, ".")
	} else if hostnamePattern.MatchString(hostname) {
		return hostname
	}
	if hostname == "" {
		buf := make([]byte, 3)
		_, _ = rand.Read(buf)
		hostname = "vps-" + hex.EncodeToString(buf)
	}
	hostname = strings.Trim(hostnameJunk.ReplaceAllString(hostname, "-"), "-")
	if short {
		return hostname
	}
	return hostname + ".example.com"
}

// emptyCart 清空购物车（尽力而为）：删除链接或删除表单都处理，失败只影响下一单前的残留检查。
func (p *Provider) emptyCart(ctx context.Context, env provider.Env, cart *page) {
	for range 10 {
		if cartEmpty(cart.doc) {
			return
		}
		var next *page
		var err error
		if link := cart.doc.Find(`a[href*="/cart/remove"]`).First(); link.Length() > 0 {
			next, err = p.do(ctx, env, &fetch.Request{Method: http.MethodGet, URL: htmlutil.Resolve(cart.url(), link.AttrOr("href", ""))})
		} else if form := cart.doc.Find(`form[action*="/cart/remove"]`).First(); form.Length() > 0 {
			next, err = p.post(ctx, env, cart.url(), form.AttrOr("action", ""), htmlutil.FormValues(form))
		} else {
			env.Logger().Warn("blesta: cart not empty but no remove control found", "url", cart.url())
			return
		}
		if err != nil {
			env.Logger().Warn("blesta: empty cart", "err", err)
			return
		}
		cart = next
	}
}

// cartEmpty 购物车页没有任何删除控件且小计为 0（空车页面的「Subtotal: $0.00」）。
func cartEmpty(doc *goquery.Document) bool {
	if doc.Find(`a[href*="/cart/remove"], form[action*="/cart/remove"]`).Length() > 0 {
		return false
	}
	text := htmlutil.CleanText(doc.Text())
	if m := subtotalPattern.FindStringSubmatch(text); m != nil {
		if money, ok := htmlutil.ParseMoney(m[1], "USD"); ok {
			return money.Cents == 0
		}
	}
	return true
}

var totalPatterns = map[string]*regexp.Regexp{
	"subtotal": regexp.MustCompile(`(?i)subtotal:?\s*(\$?[\d,]+\.\d{2}(?:\s*[A-Z]{3})?)`),
	"discount": regexp.MustCompile(`(?i)discount[^$\d-]*(-?\$?[\d,]+\.\d{2})`),
	"total":    regexp.MustCompile(`(?i)total due today:?\s*(\$?[\d,]+\.\d{2}(?:\s*[A-Z]{3})?)`),
}

// cartQuote 从购物车页读小计 / 折扣 / 今日应付。
func cartQuote(doc *goquery.Document, currency, coupon string) domain.Quote {
	text := htmlutil.CleanText(doc.Text())
	read := func(key string) domain.Money {
		if m := totalPatterns[key].FindStringSubmatch(text); m != nil {
			if money, ok := htmlutil.ParseMoney(strings.TrimPrefix(m[1], "-"), currency); ok {
				return money
			}
		}
		return domain.Money{Currency: currency}
	}
	quote := domain.Quote{Subtotal: read("subtotal"), Discount: read("discount"), Total: read("total")}
	quote.CouponValid = coupon == "" || quote.Discount.Cents > 0
	if quote.Total.Cents == 0 && quote.Subtotal.Cents > 0 {
		quote.Total = quote.Subtotal
	}
	quote.Message = cartSummary(doc)
	return quote
}

func cartSummary(doc *goquery.Document) string {
	text := htmlutil.CleanText(doc.Find(".order-summary, .cart, table").First().Text())
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}

// errorText 页面上的错误提示（Blesta 的 .alert-danger）。
func errorText(doc *goquery.Document) string {
	var parts []string
	doc.Find(".alert-danger, .alert-warning").Each(func(_ int, s *goquery.Selection) {
		if text := strings.TrimPrefix(htmlutil.CleanText(s.Text()), "× "); text != "" {
			parts = append(parts, strings.TrimPrefix(text, "×"))
		}
	})
	return strings.TrimSpace(strings.Join(parts, "; "))
}

// gatewayForm 结算后出现的支付方式表单（单选 gateway / payment_type）。
func gatewayForm(doc *goquery.Document) *goquery.Selection {
	form := doc.Find("form").FilterFunction(func(_ int, f *goquery.Selection) bool {
		return f.Find(`input[name="gateway"], select[name="gateway"], input[name="payment_type"]`).Length() > 0
	}).First()
	if form.Length() == 0 {
		return nil
	}
	return form
}

func gatewayField(form *goquery.Selection) string {
	if form.Find(`[name="gateway"]`).Length() > 0 {
		return "gateway"
	}
	return "payment_type"
}

// pickGateway 优先用指定的支付方式（按值或标签包含匹配），否则保留页面默认。
func pickGateway(form *goquery.Selection, want string) string {
	if want == "" {
		return ""
	}
	want = strings.ToLower(want)
	picked := ""
	form.Find(`input[name="gateway"], select[name="gateway"] option, input[name="payment_type"]`).EachWithBreak(func(_ int, option *goquery.Selection) bool {
		value := option.AttrOr("value", "")
		label := strings.ToLower(htmlutil.CleanText(option.Text() + " " + option.Parent().Text()))
		if strings.EqualFold(value, want) || strings.Contains(label, want) {
			picked = value
			return false
		}
		return true
	})
	return picked
}
