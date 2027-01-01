package zjmf

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var _ provider.Orderer = (*Provider)(nil)

// 下单流程（ZJMF 旧版购物车，与 WHMCS 相似的表单 + 会话购物车）：
//
//  1. 商品 ID（"<gid>-<slug>"）→ 商品组页面卡片上的购买链接取 pid（售罄卡片没有购买链接）；
//  2. GET /cart?action=configureproduct&pid= 读配置表单（CSRF token、配置项默认值、系统、主机名与随机 root 密码），
//     按 OrderSpec 改周期 / 系统 / 主机名 / 配置项后 POST 回同一地址，302 到购物车即加购成功；
//  3. GET /cart?action=viewcart（云悠对该页开了 Cloudflare 质询，站点需配 flaresolverr 抓取模式），
//     购物车里有之前残留的条目时逐个删除（POST statuscart=remove i=<序号>），只留刚加的这一条；
//     云悠 2026-12-26 起修改购物车（删除、优惠码）必须带页面上的 cart_view 校验值，每次改动后都要重新读页面取新值；
//  4. 优惠码：POST /cart?action=viewcart&statuscart=promo&ajax=true，返回 {SuccessMsg} 或 {ErrorMsg}；
//  5. 结算表单 #submit-form（token、备注、支付方式 payment、条款 terms）POST 到 statuscart=checkout，
//     生成未支付订单与账单后跳转到账单页。余额抵扣（paymt=credit）不勾选，只锁单不扣款。
const (
	configurePath = "/cart?action=configureproduct&pid="
	viewCartPath  = "/cart?action=viewcart"
	// maxStaleItems 购物车里最多清理几条残留条目，防止异常页面导致死循环。
	maxStaleItems = 10
)

var (
	orderSoldOutPattern = regexp.MustCompile(`(?i)库存不足|庫存不足|售罄|缺货|缺貨|无货|無貨|已售完|sold\s*out|out\s*of\s*stock`)
	invoiceIDPattern    = regexp.MustCompile(`(?i)[?&](?:invoiceid|id)=(\d+)`)
)

// osImage 一个可选操作系统（配置项子项）。
type osImage struct {
	id   string
	name string
}

// osPreference 未指定系统时的默认选择顺序（htmlutil.MatchOS）。
var osPreference = []string{"debian 12", "debian", "ubuntu 24", "ubuntu"}

// resolvePID 由商品 ID 找到站点 pid：纯数字直接当 pid；否则打开所在商品组页面，取卡片购买链接里的 pid。
func (p *Provider) resolvePID(ctx context.Context, env provider.Env, spec domain.OrderSpec) (string, error) {
	if pid := strings.TrimSpace(spec.Options["pid"]); isID(pid) {
		return pid, nil
	}
	if isID(spec.ProductID) {
		return spec.ProductID, nil
	}
	gid, _, ok := strings.Cut(spec.ProductID, "-")
	if !ok || !isID(gid) {
		return "", fmt.Errorf("%w: unrecognised product id %q (want <gid>-<name> or a pid)", provider.ErrOrderRejected, spec.ProductID)
	}
	group, err := p.fetchPage(ctx, env, p.GroupURL("", gid))
	if err != nil {
		return "", fmt.Errorf("load product group %s: %w", gid, err)
	}
	for _, prod := range group.products(gid) {
		if prod.ID != spec.ProductID {
			continue
		}
		if m := pidPattern.FindStringSubmatch(prod.URL); m != nil {
			return m[1], nil
		}
		return "", fmt.Errorf("%w: %s has no buy link (%s)", provider.ErrOutOfStock, spec.ProductID, cmp.Or(prod.Stock.Reason, string(prod.Stock.Status)))
	}
	return "", fmt.Errorf("%w: product %s not found in group %s", provider.ErrOrderRejected, spec.ProductID, gid)
}

// Quote 实现 provider.Orderer：加购、应用优惠码后读购物车总价，随后清空购物车，不提交结算。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	_, quote, err := p.prepareCheckout(ctx, env, spec)
	if err == nil {
		p.clearCart(ctx, env)
	}
	return quote, err
}

// PlaceOrder 实现 provider.Orderer：提交购物车结算表单，生成未支付订单与账单（不付款）。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	cart, quote, err := p.prepareCheckout(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("cart")
	if spec.Coupon != "" && !quote.CouponValid {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, quote.Message)
	}
	form := cart.doc.Find("form#submit-form").First()
	values, gateway, err := checkoutValues(form, cart, spec)
	if err != nil {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, err
	}
	if spec.DryRun {
		p.clearCart(ctx, env)
		message := fmt.Sprintf("dry run: stopped before checkout submit; gateway=%s (offered %s); %s", gateway, strings.Join(paymentOptions(form), ","), timings)
		if quote.Message != "" {
			message += "; " + quote.Message
		}
		return domain.OrderResult{Total: quote.Total, Message: message}, nil
	}
	action := htmlutil.Resolve(cart.resp.URL, cmp.Or(strings.TrimSpace(form.AttrOr("action", "")), "cart?action=viewcart&statuscart=checkout"))
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: action, Form: values, NoRedirect: true})
	timings.Lap("submit")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("checkout: %w; %s", err, timings)
	}
	result, err := p.parseCheckout(resp, quote)
	env.Logger().Info("zjmf checkout submit",
		"product", spec.ProductID,
		"gateway", gateway,
		"status", resp.StatusCode,
		"location", resp.Header.Get("Location"),
		"total", result.Total.String(),
		"invoice_id", result.InvoiceID,
		"err", err,
	)
	result.Message = timings.Append(result.Message)
	return result, err
}

// parseCheckout 结算提交的结果：302 或经 FlareSolverr 自动跟随到账单 / 支付页即锁单成功；留在购物车或回登录页为失败。
func (p *Provider) parseCheckout(resp *fetch.Response, quote domain.Quote) (domain.OrderResult, error) {
	result := domain.OrderResult{Total: quote.Total}
	target := resp.URL
	isRedirect := resp.StatusCode >= 300 && resp.StatusCode < 400
	if loc := resp.Header.Get("Location"); isRedirect && loc != "" {
		target = htmlutil.Resolve(p.baseURL+"/", loc)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return result, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	lowerTarget := strings.ToLower(target)
	if strings.Contains(lowerTarget, "/login") {
		return result, provider.ErrSessionExpired
	}
	isInvoiceTarget := invoiceIDPattern.MatchString(target) ||
		strings.Contains(lowerTarget, "viewbilling") ||
		strings.Contains(lowerTarget, "invoice") ||
		strings.Contains(lowerTarget, "pay") ||
		strings.Contains(lowerTarget, "order")
	if strings.Contains(lowerTarget, "action=viewcart") || strings.Contains(lowerTarget, "configureproduct") || (!isRedirect && !isInvoiceTarget) {
		message := pageMessage(resp.Body)
		if orderSoldOutPattern.MatchString(message) {
			return result, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return result, fmt.Errorf("%w: checkout did not create an order (landed on %s): %s", provider.ErrOrderRejected, target, cmp.Or(message, "no message"))
	}
	// 302 跳回空购物车 / 首页 / 用户中心不算锁单成功。
	if isRedirect && !isInvoiceTarget {
		if u, err := url.Parse(target); err == nil {
			path := strings.TrimRight(strings.ToLower(u.Path), "/")
			if path == "" || path == "/cart" || path == "/clientarea" {
				return result, fmt.Errorf("%w: checkout redirected to unexpected page %s", provider.ErrOrderRejected, target)
			}
		}
	}
	result.PayURL = target
	if m := invoiceIDPattern.FindStringSubmatch(target); m != nil {
		result.InvoiceID = m[1]
		result.OrderID = m[1]
		result.Message = fmt.Sprintf("invoice #%s created", m[1])
	} else {
		result.Message = "checkout submitted; redirected to " + target
	}
	return result, nil
}

// clearCart 清空购物车中所有条目（尽力而为），避免残留商品混入下一单或占用库存。
func (p *Provider) clearCart(ctx context.Context, env provider.Env) {
	prev := -1
	for range maxStaleItems {
		cart, err := p.get(ctx, env, viewCartPath)
		if err != nil {
			return
		}
		items := cartItems(cart.doc)
		if len(items) == 0 || (prev >= 0 && len(items) >= prev) {
			return
		}
		prev = len(items)
		if err := p.removeItem(ctx, env, cart, items[0]); err != nil {
			env.Logger().Warn("zjmf clear cart failed", "index", items[0], "items", len(items), "err", err)
			return
		}
	}
}

// prepareCheckout 先清掉购物车残留条目，再加购目标商品、应用优惠码，返回购物车页与报价。
func (p *Provider) prepareCheckout(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*page, domain.Quote, error) {
	pid, err := p.resolvePID(ctx, env, spec)
	if err != nil {
		return nil, domain.Quote{}, err
	}
	p.clearCart(ctx, env)
	if err := p.addToCart(ctx, env, pid, spec); err != nil {
		return nil, domain.Quote{}, err
	}
	cart, err := p.get(ctx, env, viewCartPath)
	if err != nil {
		return nil, domain.Quote{}, fmt.Errorf("view cart: %w", err)
	}
	for range maxStaleItems {
		items := cartItems(cart.doc)
		if len(items) <= 1 {
			break
		}
		// 兜底清理仍残留的条目。
		if err := p.removeItem(ctx, env, cart, items[0]); err != nil {
			return nil, domain.Quote{}, fmt.Errorf("remove stale cart item %s: %w", items[0], err)
		}
		env.Logger().Info("zjmf removed stale cart item", "product", spec.ProductID, "index", items[0], "items", len(items))
		if cart, err = p.get(ctx, env, viewCartPath); err != nil {
			return nil, domain.Quote{}, fmt.Errorf("view cart: %w", err)
		}
	}
	if n := len(cartItems(cart.doc)); n != 1 {
		return nil, domain.Quote{}, fmt.Errorf("%w: cart holds %d items after adding pid %s: %s", provider.ErrOrderRejected, n, pid, cmp.Or(pageMessage(cart.resp.Body), "unexpected cart state"))
	}
	quote := domain.Quote{CouponValid: spec.Coupon == ""}
	if spec.Coupon != "" {
		accepted, message, err := p.applyPromo(ctx, env, cart, spec.Coupon)
		if err != nil {
			return nil, domain.Quote{}, fmt.Errorf("apply promo: %w", err)
		}
		quote.CouponValid, quote.Message = accepted, message
		if accepted {
			if cart, err = p.get(ctx, env, viewCartPath); err != nil {
				return nil, domain.Quote{}, fmt.Errorf("view cart: %w", err)
			}
		}
	}
	if cart.doc.Find("form#submit-form").Length() == 0 {
		return nil, domain.Quote{}, fmt.Errorf("%w: checkout form not found on cart page", provider.ErrOrderRejected)
	}
	fillTotals(cart.doc, p.currency, &quote)
	env.Logger().Info("zjmf checkout prepared",
		"product", spec.ProductID,
		"pid", pid,
		"cycle", spec.Cycle,
		"coupon", spec.Coupon,
		"coupon_valid", quote.CouponValid,
		"subtotal", quote.Subtotal.String(),
		"discount", quote.Discount.String(),
		"total", quote.Total.String(),
		"gateways", paymentOptions(cart.doc.Find("form#submit-form")),
		"item", cartSummary(cart.doc),
	)
	return cart, quote, nil
}

// addToCart 读配置表单、按规格填写后提交；成功时站点 302 到购物车。
func (p *Provider) addToCart(ctx context.Context, env provider.Env, pid string, spec domain.OrderSpec) error {
	conf, err := p.get(ctx, env, configurePath+pid)
	if err != nil {
		return fmt.Errorf("configure page: %w", err)
	}
	form := configureForm(conf.doc)
	if form.Length() == 0 {
		message := pageMessage(conf.resp.Body)
		if orderSoldOutPattern.MatchString(message + " " + htmlutil.CleanText(conf.doc.Find("main, .main-content, body").First().Text())) {
			return fmt.Errorf("%w: pid %s: %s", provider.ErrOutOfStock, pid, cmp.Or(message, "sold out"))
		}
		return fmt.Errorf("%w: configure form not found for pid %s: %s", provider.ErrOrderRejected, pid, cmp.Or(message, htmlutil.Title(conf.resp.Body)))
	}
	values, err := configureValues(form, spec)
	if err != nil {
		return err
	}
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(conf.doc, conf.resp.Body))
	}
	action := htmlutil.Resolve(conf.resp.URL, cmp.Or(strings.TrimSpace(form.AttrOr("action", "")), configurePath+pid))
	// 加购成功跳转的购物车页可能要过 Cloudflare 质询：不跟随，单独请求，避免质询回落时把加购表单重放一次。
	// 若走 FlareSolverr，FlareSolverr 会自动跟随 302 并返回 200 + 最终 viewcart URL，同样视为加购成功。
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: action, Form: values, NoRedirect: true})
	if err != nil {
		return fmt.Errorf("add to cart: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	loc := resp.Header.Get("Location")
	if (resp.StatusCode >= 300 && resp.StatusCode < 400 && strings.Contains(loc, "viewcart")) ||
		(resp.StatusCode == http.StatusOK && strings.Contains(resp.URL, "viewcart")) {
		env.Logger().Info("zjmf added to cart", "product", spec.ProductID, "pid", pid, "cycle", values.Get("billingcycle"), "os", osChoiceLog(form, values))
		return nil
	}
	if strings.Contains(loc, "login") || strings.Contains(resp.URL, "/login") {
		return provider.ErrSessionExpired
	}
	message := pageMessage(resp.Body)
	if orderSoldOutPattern.MatchString(message) {
		return fmt.Errorf("%w: pid %s: %s", provider.ErrOutOfStock, pid, message)
	}
	return fmt.Errorf("%w: add to cart failed for pid %s (http %d, location %q): %s", provider.ErrOrderRejected, pid, resp.StatusCode, loc, cmp.Or(message, "no message"))
}

// configureForm 加购表单：云悠主题为 #addCartForm，其余主题取 action 含 configureproduct 的表单。
func configureForm(doc *goquery.Document) *goquery.Selection {
	if form := doc.Find("form#addCartForm").First(); form.Length() > 0 {
		return form
	}
	return doc.Find(`form[action*="configureproduct"]`).FilterFunction(func(_ int, form *goquery.Selection) bool {
		return form.Find(`input[name="pid"]`).Length() > 0
	}).First()
}

// configureValues 表单默认值 + 规格：周期、系统、主机名、数量与自定义配置项。
func configureValues(form *goquery.Selection, spec domain.OrderSpec) (url.Values, error) {
	values := htmlutil.FormValues(form)
	if spec.Cycle != "" {
		var cycles []string
		form.Find(`input[name="billingcycle"]`).Each(func(_ int, input *goquery.Selection) {
			cycles = append(cycles, input.AttrOr("value", ""))
		})
		if len(cycles) > 0 && !slices.Contains(cycles, string(spec.Cycle)) {
			return nil, fmt.Errorf("%w: cycle %s not offered (offered %s)", provider.ErrOrderRejected, spec.Cycle, strings.Join(cycles, ","))
		}
		values.Set("billingcycle", string(spec.Cycle))
	}
	if configID, images := osImages(form); configID != "" && len(images) > 0 {
		image, err := pickOS(images, spec.OS)
		if err != nil {
			return nil, err
		}
		values.Set("configoption["+configID+"]", image.id)
	}
	if host := strings.TrimSpace(spec.Hostname); host != "" {
		values.Set("host", host)
	}
	if spec.Qty > 1 {
		values.Set("qty", strconv.Itoa(spec.Qty))
	}
	for key, value := range spec.Options {
		switch {
		case key == "pid":
		case isID(key):
			values.Set("configoption["+key+"]", value)
		default:
			values.Set(key, value)
		}
	}
	return values, nil
}

// osImages 系统选择：云悠主题把各系统版本放在 #os-group-<配置项 ID> 的 data-os JSON 里，真实字段 configoption[<ID>]
// 的选项由脚本填充；默认主题直接是带选项的下拉框（已由 FormValues 取默认值，这里不处理）。
func osImages(form *goquery.Selection) (string, []osImage) {
	group := form.Find(`select[id^="os-group-"]`).First()
	if group.Length() == 0 {
		return "", nil
	}
	configID := strings.TrimPrefix(group.AttrOr("id", ""), "os-group-")
	if !isID(configID) {
		return "", nil
	}
	var images []osImage
	group.Find("option").Each(func(_ int, option *goquery.Selection) {
		var versions []struct {
			ID      json.Number `json:"id"`
			Version string      `json:"version"`
		}
		if json.Unmarshal([]byte(option.AttrOr("data-os", "")), &versions) != nil {
			return
		}
		for _, v := range versions {
			images = append(images, osImage{id: v.ID.String(), name: v.Version})
		}
	})
	return configID, images
}

// pickOS 指定系统时按 ID 或名称（htmlutil.MatchOS）匹配，否则按 osPreference 选。
func pickOS(images []osImage, want string) (osImage, error) {
	want = strings.ToLower(strings.TrimSpace(want))
	if want != "" {
		for _, image := range images {
			if image.id == want || htmlutil.MatchOS(image.name, want) {
				return image, nil
			}
		}
		names := make([]string, 0, len(images))
		for _, image := range images {
			names = append(names, image.name)
		}
		return osImage{}, fmt.Errorf("%w: os %q not offered (offered %s)", provider.ErrOrderRejected, want, strings.Join(names, ", "))
	}
	for _, pref := range osPreference {
		for _, image := range images {
			if htmlutil.MatchOS(image.name, pref) {
				return image, nil
			}
		}
	}
	return images[0], nil
}

func osChoiceLog(form *goquery.Selection, values url.Values) string {
	configID, images := osImages(form)
	if configID == "" {
		return ""
	}
	chosen := values.Get("configoption[" + configID + "]")
	for _, image := range images {
		if image.id == chosen {
			return image.name
		}
	}
	return chosen
}

// cartItems 购物车条目序号（每条一个隐藏域 name="i"）。
func cartItems(doc *goquery.Document) []string {
	var items []string
	doc.Find(`input[name="i"]`).Each(func(_ int, input *goquery.Selection) {
		if value := input.AttrOr("value", ""); value != "" && !slices.Contains(items, value) {
			items = append(items, value)
		}
	})
	return items
}

// cartChange 修改购物车的表单：页面带 data-cart-view 时一并提交，站点据此确认改的是最新的购物车。
func cartChange(cart *page, fields url.Values) url.Values {
	if view := cart.doc.Find("form#submit-form [data-cart-view]").First().AttrOr("data-cart-view", ""); view != "" {
		fields.Set("cart_view", view)
	}
	return fields
}

// removeItem 删除一条购物车条目。新版返回 JSON {status, msg}，status 不是 200 即未删除；旧版返回购物车页面。
func (p *Provider) removeItem(ctx context.Context, env provider.Env, cart *page, index string) error {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: p.baseURL + viewCartPath + "&statuscart=remove", Form: cartChange(cart, url.Values{"i": {index}}), NoRedirect: true})
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	var decoded struct {
		Status int    `json:"status"`
		Msg    string `json:"msg"`
	}
	if json.Unmarshal(resp.Body, &decoded) == nil && decoded.Status != 0 && decoded.Status != http.StatusOK {
		return fmt.Errorf("%w: cart item not removed: %s", provider.ErrOrderRejected, cmp.Or(decoded.Msg, "no message"))
	}
	return nil
}

// applyPromo 购物车页的「应用」按钮：JSON {SuccessMsg} 表示接受，{ErrorMsg} 为拒绝原因。
func (p *Provider) applyPromo(ctx context.Context, env provider.Env, cart *page, code string) (bool, string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: p.baseURL + viewCartPath + "&statuscart=promo&ajax=true", Form: cartChange(cart, url.Values{"promo": {code}})})
	if err != nil {
		return false, "", err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return false, "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	if strings.Contains(strings.ToLower(resp.URL), "/login") {
		return false, "", provider.ErrSessionExpired
	}
	var decoded struct {
		SuccessMsg string `json:"SuccessMsg"`
		ErrorMsg   string `json:"ErrorMsg"`
	}
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		if strings.Contains(strings.ToLower(string(resp.Body)), `id="loginform"`) {
			return false, "", provider.ErrSessionExpired
		}
		return false, "", fmt.Errorf("promo response: %w", err)
	}
	if decoded.SuccessMsg != "" {
		return true, "promo applied: " + decoded.SuccessMsg, nil
	}
	return false, cmp.Or(decoded.ErrorMsg, "promo rejected"), nil
}

// fillTotals 购物车页的小计（各条目「小计」之和）与总计（.price-num）。
func fillTotals(doc *goquery.Document, currency string, quote *domain.Quote) {
	parse := func(text string) (domain.Money, bool) {
		money, ok := htmlutil.ParseMoney(text, currency)
		money.Currency = currency
		return money, ok
	}
	if total, ok := parse(doc.Find(".price-num").First().Text()); ok {
		quote.Total = total
	}
	var subtotal int64
	doc.Find("span").Each(func(_ int, label *goquery.Selection) {
		if strings.TrimSpace(strings.TrimSuffix(htmlutil.CleanText(label.Text()), ":")) != "小计" {
			return
		}
		if money, ok := parse(label.Next().Find("strong").First().Text()); ok {
			subtotal += money.Cents
		}
	})
	quote.Subtotal = domain.Money{Cents: subtotal, Currency: currency}
	if subtotal == 0 {
		quote.Subtotal = quote.Total
	}
	quote.Total.Currency = currency
	if quote.Subtotal.Cents > quote.Total.Cents {
		quote.Discount = domain.Money{Cents: quote.Subtotal.Cents - quote.Total.Cents, Currency: currency}
	} else {
		quote.Discount = domain.Money{Currency: currency}
	}
}

// checkoutValues 结算表单：同意条款、选支付方式（spec.Gateway 按值不区分大小写匹配，否则用页面默认）、填优惠码。
func checkoutValues(form *goquery.Selection, cart *page, spec domain.OrderSpec) (url.Values, string, error) {
	if form.Length() == 0 {
		return nil, "", fmt.Errorf("%w: checkout form not found", provider.ErrOrderRejected)
	}
	values := htmlutil.FormValues(form)
	// 余额抵扣 / 信用额度只在明确指定时使用：锁单只生成账单，不动账户余额。
	values.Del("paymt")
	options := paymentOptions(form)
	gateway := values.Get("payment")
	if want := strings.TrimSpace(spec.Gateway); want != "" {
		if strings.EqualFold(want, "credit") || strings.EqualFold(want, "credit_limit") {
			values.Set("paymt", strings.ToLower(want))
		} else {
			idx := slices.IndexFunc(options, func(option string) bool { return strings.EqualFold(option, want) })
			if idx < 0 {
				return nil, "", fmt.Errorf("%w: gateway %q not offered (offered %s)", provider.ErrOrderRejected, want, strings.Join(options, ","))
			}
			gateway = options[idx]
		}
	}
	if gateway == "" && len(options) > 0 {
		gateway = options[0]
	}
	if gateway != "" {
		values.Set("payment", gateway)
	}
	values.Set("terms", cmp.Or(form.Find(`input[name="terms"]`).AttrOr("value", ""), "1"))
	if spec.Coupon != "" {
		values.Set("promo", spec.Coupon)
	}
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(cart.doc, cart.resp.Body))
	}
	return values, cmp.Or(gateway, values.Get("paymt")), nil
}

func paymentOptions(form *goquery.Selection) []string {
	var options []string
	form.Find(`input[name="payment"]`).Each(func(_ int, input *goquery.Selection) {
		if value := input.AttrOr("value", ""); value != "" && !slices.Contains(options, value) {
			options = append(options, value)
		}
	})
	return options
}

// pageMessage 页面加载即弹出的报错（toastr）或提示框文案。
func pageMessage(body []byte) string {
	if m := toastrPattern.FindSubmatch(body); m != nil {
		return string(m[1])
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return ""
	}
	return htmlutil.CleanText(doc.Find(".alert-danger, .alert-warning").First().Text())
}

// cartSummary 购物车条目的名称与配置摘要（日志用）。
func cartSummary(doc *goquery.Document) string {
	parts := []string{htmlutil.CleanText(doc.Find("address strong").First().Text())}
	doc.Find(".goods_info .info").Each(func(_ int, info *goquery.Selection) {
		parts = append(parts, htmlutil.CleanText(info.Text()))
	})
	return strings.Join(parts, " | ")
}
