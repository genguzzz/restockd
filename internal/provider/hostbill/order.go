package hostbill

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

// 下单流程（onestep_sidesummary_2019 订单页，Cloudnium 实测；购物车在会话里）：
//
//  1. GET ?cmd=cart&clear=true&step=4 清空购物车（上次残留的商品会混进这一单）。
//  2. GET /cart/<分类>/ 取 security_token。
//  3. XHR POST ?cmd=cart id=<pid>：返回配置片段，开头是 HTML 注释 <!-- {"ERROR":[…],"INFO":[…],…} -->，
//     片段里 form#cartforms 是该商品的可配置项（custom[<id>]…，各商品 ID 不同，按页面默认值提交），
//     select[name=cycle] 是周期，form#promoform 是优惠码。
//  4. XHR POST ?cmd=cart（#cartforms 全部字段 + cycle）：按所选配置与周期重算，ERROR 非空即配置被拒。
//  5. 有优惠码时 XHR POST ?cmd=cart&addcoupon=true promocode=…：码不存在时 ERROR 为「The promotion code you have entered doesn't exist」。
//  6. POST /cart/<分类>/ make=order（订单页的 form#cartdetails）→ 302 /cart/：订单汇总页，带 make=checkout 结算表单。
//  7. 试下单到此为止：读总价、清空购物车。
//  8. POST cart make=checkout gateway=<支付方式> notes= submit=Checkout：没有 TOS 勾选、没有验证码；
//     任一支付方式都只是生成未付款账单，余额 0 也能下单。Cloudnium 成功后落在 /cart/&step=5（不带账单号，
//     购物车里仍留着这件商品，GET 该页会再下一单）：清空购物车后从 /clientarea/invoices/ 取编号最大的账单，
//     比结算前大才算成功（缺货时同样落到第 5 步但不生成账单）。
//     其它站点跳到账单 / 订单完成页时从地址或页面取账单号。

// ZgoCloud uses HostBill's multi-step wizard instead of steps 3–6: see addThroughWizard.

var _ provider.Orderer = (*Provider)(nil)

var (
	fragmentMetaPattern = regexp.MustCompile(`(?s)^\s*<!--\s*(\{.*?\})\s*-->`)
	outOfStockMessage   = regexp.MustCompile(`(?i)out of stock|sold out|no longer available|not available|stock`)
	couponMessage       = regexp.MustCompile(`(?i)promo|coupon|code`)
	invoiceURLPattern   = regexp.MustCompile(`(?i)invoice[/=&a-z]*?(\d+)`)
	invoiceTextPattern  = regexp.MustCompile(`(?i)invoice\s*#?\s*(\d+)`)
	orderTextPattern    = regexp.MustCompile(`(?i)order\s*(?:number|#|id)\s*:?\s*#?\s*(\d+)`)
	// confirmedStep 结算后落在购物车第 5 步即下单成功（HostBill 订单完成页，标题仍是「Place new Order」）。
	confirmedStep      = regexp.MustCompile(`(?i)[?&]step=5\b`)
	invoiceLinkPattern = regexp.MustCompile(`clientarea/invoice/(\d+)/`)
	hostnamePattern    = regexp.MustCompile(`(?i)^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
	hostnameJunk       = regexp.MustCompile(`[^a-zA-Z0-9-]+`)
	osLabelPattern     = regexp.MustCompile(`(?i)\bos\b|operating|template|image|distribution|系统`)
	hostLabelPattern   = regexp.MustCompile(`(?i)hostname|主机名`)
)

// cartReply XHR ?cmd=cart 的返回：开头注释里的状态 + 配置片段。
type cartReply struct {
	Errors []string
	Infos  []string
	doc    *goquery.Document
	body   []byte
}

func parseCartReply(body []byte) (cartReply, error) {
	reply := cartReply{body: body}
	if m := fragmentMetaPattern.FindSubmatch(body); m != nil {
		var meta struct {
			ERROR []string `json:"ERROR"`
			INFO  []string `json:"INFO"`
		}
		if err := json.Unmarshal(m[1], &meta); err == nil {
			for _, e := range meta.ERROR {
				reply.Errors = append(reply.Errors, htmlutil.CleanText(e))
			}
			for _, e := range meta.INFO {
				reply.Infos = append(reply.Infos, htmlutil.CleanText(e))
			}
		}
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return reply, err
	}
	reply.doc = doc
	return reply, nil
}

func (p *Provider) cartXHR(ctx context.Context, env provider.Env, query, referer string, values url.Values) (cartReply, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodPost,
		URL:    htmlutil.Resolve(p.baseURL+"/", "?cmd=cart"+query),
		Form:   values,
		Header: http.Header{"X-Requested-With": {"XMLHttpRequest"}, "Referer": {referer}},
	})
	if err != nil {
		return cartReply{}, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return cartReply{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: p.baseURL + "/?cmd=cart"}
	}
	return parseCartReply(resp.Body)
}

// Quote 实现 provider.Orderer：配置并加入购物车、套优惠码、读总价，然后清空购物车。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	cart, err := p.fillCart(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	quote := cartQuote(cart.doc, p.currency, spec.Coupon)
	p.clearCart(ctx, env)
	return quote, nil
}

// PlaceOrder 实现 provider.Orderer。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	// 结算前账单列表里最大的编号（与配置购物车并行取，不拖慢锁单）：第 5 步落地页不带账单号，
	// 要靠「出现了更大的编号」确认这次真的下了单（缺货时也会落到第 5 步，却不生成账单）。
	before := make(chan int, 1)
	if !spec.DryRun {
		go func() { before <- p.latestInvoice(ctx, env) }()
	}
	cart, err := p.fillCart(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	quote := cartQuote(cart.doc, p.currency, spec.Coupon)
	if spec.Coupon != "" && !quote.CouponValid {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s", provider.ErrCouponInvalid, spec.Coupon)
	}
	checkout := checkoutForm(cart.doc)
	gateways := gatewayLabels(checkout)
	if spec.DryRun {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total, Message: fmt.Sprintf("dry run: stopped before checkout; %s; gateways: %s", quote.Message, strings.Join(gateways, ", "))}, nil
	}
	values := htmlutil.FormValues(checkout)
	// 只锁单生成未付款账单，不自动勾选余额抵扣项。
	for key := range values {
		if lower := strings.ToLower(key); strings.Contains(lower, "credit") || strings.Contains(lower, "balance") {
			values.Del(key)
		}
	}
	// 必填条款复选框（如有）。
	checkout.Find(`input[type="checkbox"]`).Each(func(_ int, box *goquery.Selection) {
		name := box.AttrOr("name", "")
		if name == "" || values.Get(name) != "" {
			return
		}
		lower := strings.ToLower(name)
		if _, req := box.Attr("required"); req || strings.Contains(lower, "tos") || strings.Contains(lower, "agree") || strings.Contains(lower, "terms") {
			values.Set(name, cmp.Or(box.AttrOr("value", ""), "1"))
		}
	})
	if gateway := pickGateway(checkout, spec.Gateway); gateway != "" {
		values.Set("gateway", gateway)
	} else if spec.Gateway != "" {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: gateway %q not offered (offered %s)", provider.ErrOrderRejected, spec.Gateway, strings.Join(gateways, ", "))
	}
	values.Set("submit", "Checkout")
	if values.Get("security_token") == "" {
		values.Set("security_token", securityToken(cart.doc))
	}
	result, err := p.post(ctx, env, htmlutil.Resolve(cart.base(), cmp.Or(checkout.AttrOr("action", ""), "cart")), cart.url(), values)
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("checkout: %w", err)
	}
	if findLoginForm(result.doc) != nil || strings.Contains(strings.ToLower(result.url()), "cmd=login") || strings.Contains(strings.ToLower(result.url()), "/login") {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	errs := pageErrors(result.resp.Body)
	if checkoutForm(result.doc) != nil || len(errs) > 0 {
		message := cmp.Or(strings.Join(errs, "; "), "still on the cart page")
		if outOfStockMessage.MatchString(message) {
			return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return domain.OrderResult{}, fmt.Errorf("%w: checkout: %s", provider.ErrOrderRejected, message)
	}
	if confirmedStep.MatchString(result.url()) {
		// 订单完成步：页面不带账单号，且购物车里还留着这件商品（再打开 step=5 会再下一单），先清空再去账单列表取最新一张。
		p.clearCart(ctx, env)
		previous := <-before
		latest := p.latestInvoice(ctx, env)
		if latest <= previous {
			return domain.OrderResult{}, fmt.Errorf("%w: checkout reached cart step 5 but no new invoice appeared (latest #%d)", provider.ErrOutOfStock, latest)
		}
		id := strconv.Itoa(latest)
		return domain.OrderResult{Total: quote.Total, InvoiceID: id, PayURL: p.siteURL("/clientarea/invoice/" + id + "/"), Message: "order placed: invoice #" + id}, nil
	}
	out := domain.OrderResult{Total: quote.Total, PayURL: result.url()}
	text := htmlutil.CleanText(result.doc.Find(".section-main, body").First().Text())
	if m := invoiceURLPattern.FindStringSubmatch(result.url()); m != nil {
		out.InvoiceID = m[1]
	} else if m := invoiceTextPattern.FindStringSubmatch(text); m != nil {
		out.InvoiceID = m[1]
	}
	if m := orderTextPattern.FindStringSubmatch(text); m != nil {
		out.OrderID = m[1]
	}
	lowerURL := strings.ToLower(result.url())
	if out.InvoiceID == "" && out.OrderID == "" && !strings.Contains(lowerURL, "invoice") && !strings.Contains(lowerURL, "complete") && !strings.Contains(lowerURL, "pay") && !strings.Contains(lowerURL, "thank") {
		return domain.OrderResult{}, fmt.Errorf("%w: checkout did not confirm order (landed on %s, title %q)", provider.ErrOrderRejected, result.url(), htmlutil.Title(result.resp.Body))
	}
	out.Message = "order placed: " + cmp.Or(htmlutil.Title(result.resp.Body), result.url())
	return out, nil
}

// latestInvoice 账单列表里最大的账单编号；取不到为 0。
func (p *Provider) latestInvoice(ctx context.Context, env provider.Env) int {
	list, err := p.get(ctx, env, "clientarea/invoices/")
	if err != nil {
		env.Logger().Warn("hostbill: list invoices", "err", err)
		return 0
	}
	best := 0
	for _, m := range invoiceLinkPattern.FindAllSubmatch(list.resp.Body, -1) {
		if id, err := strconv.Atoi(string(m[1])); err == nil && id > best {
			best = id
		}
	}
	return best
}

// fillCart 清空购物车、逐件配置加入、套优惠码，返回订单汇总页（带结算表单）。
func (p *Provider) fillCart(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*page, error) {
	group, err := p.groupOf(ctx, env, spec.ProductID)
	if err != nil {
		return nil, err
	}
	p.clearCart(ctx, env)
	category, err := p.get(ctx, env, p.CategoryURL(group))
	if err != nil {
		return nil, fmt.Errorf("category %s: %w", group, err)
	}
	if !loggedIn(category.doc) {
		return nil, provider.ErrSessionExpired
	}
	var cart *page
	for i := range max(spec.Qty, 1) {
		// 优惠码只在第一件上套一次（HostBill 优惠码作用于整个购物车）。
		withCoupon := spec
		if i > 0 {
			withCoupon.Coupon = ""
		}
		if cart, err = p.addProduct(ctx, env, category, withCoupon); err != nil {
			p.clearCart(ctx, env)
			return nil, err
		}
	}
	return cart, nil
}

// addProduct 选商品、按默认值（叠加 spec）配置、套优惠码并 make=order 加入购物车，返回汇总页。
func (p *Provider) addProduct(ctx context.Context, env provider.Env, category *page, spec domain.OrderSpec) (*page, error) {
	referer := category.url()
	if card := wizardCard(category.doc, spec.ProductID); card != nil {
		return p.addThroughWizard(ctx, env, category, card, spec)
	}
	selected, err := p.cartXHR(ctx, env, "", referer, url.Values{"id": {spec.ProductID}})
	if err != nil {
		return nil, fmt.Errorf("select product: %w", err)
	}
	if err := replyError(selected, "select product"); err != nil {
		return nil, err
	}
	form := selected.doc.Find("form#cartforms").First()
	if form.Length() == 0 {
		return nil, fmt.Errorf("configure form not found for product %s", spec.ProductID)
	}
	values, notes := configValues(form, spec)
	for _, note := range notes {
		env.Logger().Warn("hostbill: "+note, "product", spec.ProductID)
	}
	cycle, err := cycleCode(selected.doc, spec.Cycle)
	if err != nil {
		return nil, err
	}
	values.Set("cycle", cycle)
	configured, err := p.cartXHR(ctx, env, "", referer, values)
	if err != nil {
		return nil, fmt.Errorf("configure: %w", err)
	}
	if err := replyError(configured, "configure"); err != nil {
		return nil, err
	}
	if spec.Coupon != "" {
		applied, err := p.cartXHR(ctx, env, "&addcoupon=true", referer, url.Values{"promocode": {spec.Coupon}})
		if err != nil {
			return nil, fmt.Errorf("apply coupon: %w", err)
		}
		if len(applied.Errors) > 0 {
			return nil, fmt.Errorf("%w: %s", provider.ErrCouponInvalid, strings.Join(applied.Errors, "; "))
		}
	}
	orderValues := url.Values{"make": {"order"}, "security_token": {securityToken(category.doc)}}
	cart, err := p.post(ctx, env, referer, referer, orderValues)
	if err != nil {
		return nil, fmt.Errorf("add to cart: %w", err)
	}
	if checkoutForm(cart.doc) == nil {
		message := cmp.Or(strings.Join(pageErrors(cart.resp.Body), "; "), fmt.Sprintf("no checkout form at %s (title %q)", cart.url(), htmlutil.Title(cart.resp.Body)))
		if outOfStockMessage.MatchString(message) {
			return nil, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return nil, fmt.Errorf("%w: add to cart: %s", provider.ErrOrderRejected, message)
	}
	return cart, nil
}

// wizardCard finds the product's own form on the category page of the multi-step order wizard (ZgoCloud): each card
// posts action=add, id and cycle. The one-step order page has no such forms.
func wizardCard(doc *goquery.Document, productID string) *goquery.Selection {
	var card *goquery.Selection
	doc.Find("form").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if form.Find(`input[name="action"][value="add"]`).Length() > 0 && form.Find(`input[name="id"]`).AttrOr("value", "") == productID {
			card = form
			return false
		}
		return true
	})
	return card
}

// addThroughWizard adds a product through the multi-step wizard: the card form leads to step 3 (form#cart3 with cycle,
// hostname and options, posted as action=addconfig), then to the same summary page as the one-step order page.
// Products without options skip step 3.
func (p *Provider) addThroughWizard(ctx context.Context, env provider.Env, category *page, card *goquery.Selection, spec domain.OrderSpec) (*page, error) {
	refused := func(step string, pg *page) error {
		message := cmp.Or(strings.Join(pageErrors(pg.resp.Body), "; "), fmt.Sprintf("landed on %s (title %q)", pg.url(), htmlutil.Title(pg.resp.Body)))
		if outOfStockMessage.MatchString(message) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return fmt.Errorf("%w: %s: %s", provider.ErrOrderRejected, step, message)
	}
	withToken := func(values url.Values, pg *page) url.Values {
		if values.Get("security_token") == "" {
			values.Set("security_token", securityToken(pg.doc))
		}
		return values
	}
	cycle, err := cycleCode(goquery.NewDocumentFromNode(card.Get(0)), spec.Cycle)
	if err != nil {
		return nil, err
	}
	values := htmlutil.FormValues(card)
	values.Set("cycle", cycle)
	current, err := p.post(ctx, env, category.url(), category.url(), withToken(values, category))
	if err != nil {
		return nil, fmt.Errorf("select product: %w", err)
	}
	if form := current.doc.Find("form#cart3").First(); form.Length() > 0 {
		values, notes := configValues(form, spec)
		for _, note := range notes {
			env.Logger().Warn("hostbill: "+note, "product", spec.ProductID)
		}
		if spec.OS != "" {
			// Options are rows of <dt>label</dt><dd>control</dd> here.
			form.Find("dt").Each(func(_ int, term *goquery.Selection) {
				if sel := term.Next().Find("select").First(); sel.Length() > 0 && osLabelPattern.MatchString(term.Text()) {
					if value := matchOption(sel, spec.OS); value != "" {
						values.Set(sel.AttrOr("name", ""), value)
					}
				}
			})
		}
		values.Set("cycle", cycle)
		next, err := p.post(ctx, env, current.url(), current.url(), withToken(values, current))
		if err != nil {
			return nil, fmt.Errorf("configure: %w", err)
		}
		if next.doc.Find("form#cart3").Length() > 0 {
			return nil, refused("configure", next)
		}
		current = next
	}
	if spec.Coupon != "" {
		applied, err := p.cartXHR(ctx, env, "&addcoupon=true", current.url(), withToken(url.Values{"promocode": {spec.Coupon}}, current))
		if err != nil {
			return nil, fmt.Errorf("apply coupon: %w", err)
		}
		if len(applied.Errors) > 0 {
			return nil, fmt.Errorf("%w: %s", provider.ErrCouponInvalid, strings.Join(applied.Errors, "; "))
		}
		if current, err = p.get(ctx, env, "?cmd=cart&step=4"); err != nil {
			return nil, fmt.Errorf("reload cart: %w", err)
		}
	}
	if checkoutForm(current.doc) == nil {
		return nil, refused("add to cart", current)
	}
	return current, nil
}

// replyError 配置片段 ERROR 非空：无货单独归类，其余按站点拒单处理。
func replyError(reply cartReply, step string) error {
	if len(reply.Errors) == 0 {
		if reply.doc != nil && reply.doc.Find("form#cartforms").Length() == 0 && bytes.Contains(bytes.ToLower(reply.body), []byte("out of stock")) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, step)
		}
		return nil
	}
	message := strings.Join(reply.Errors, "; ")
	if outOfStockMessage.MatchString(message) {
		return fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
	}
	return fmt.Errorf("%w: %s: %s", provider.ErrOrderRejected, step, message)
}

// configValues #cartforms 的默认值，叠加 spec：Options 按字段名直接覆盖；OS 按「系统」下拉框选项文本包含匹配；
// SSHKey 填 SSH 公钥文本框；主机名（有的商品有，如 Cloudnium LA-5 的「Hostname」= input name=domain，空着 make=order
// 会报「The domain you entered is in the wrong format」）填 spec.Hostname，没给就随机一个完整域名。
// 每个配置块是「h3 标题 + 控件」，标题包在 d-flex 行里，块为它的上一级。
// 返回无法满足的要求（只记日志，不阻断锁单：抢货时默认系统好过下不了单）。
func configValues(form *goquery.Selection, spec domain.OrderSpec) (url.Values, []string) {
	values := htmlutil.FormValues(form)
	var notes []string
	hostname := orderHostname(spec.Hostname)
	form.Find("h3").Each(func(_ int, heading *goquery.Selection) {
		label := htmlutil.CleanText(heading.Text())
		item := heading.Parent().Parent()
		if spec.OS != "" && osLabelPattern.MatchString(label) {
			if sel := item.Find("select").First(); sel.Length() > 0 {
				if value := matchOption(sel, spec.OS); value != "" {
					values.Set(sel.AttrOr("name", ""), value)
				} else {
					notes = append(notes, fmt.Sprintf("os %q not offered in %q, keeping default", spec.OS, label))
				}
			}
		}
		if hostLabelPattern.MatchString(label) {
			if input := item.Find(`input[type="text"], input:not([type])`).First(); input.Length() > 0 {
				values.Set(input.AttrOr("name", ""), hostname)
			}
		}
	})
	if spec.SSHKey != "" {
		if area := form.Find("textarea.ssh_key_textarea, textarea[name*=\"[new]\"]").First(); area.Length() > 0 {
			values.Set(area.AttrOr("name", ""), spec.SSHKey)
		} else {
			notes = append(notes, "ssh key field not found")
		}
	}
	form.Find(`input[name*="hostname"], input[type="text"][name="domain"]`).Each(func(_ int, input *goquery.Selection) {
		values.Set(input.AttrOr("name", ""), hostname)
	})
	for key, value := range spec.Options {
		values.Set(key, value)
	}
	return values, notes
}

// matchOption 下拉框里按 OS/文本/值匹配选项。
func matchOption(sel *goquery.Selection, want string) string {
	want = strings.TrimSpace(want)
	picked := ""
	sel.Find("option").EachWithBreak(func(_ int, option *goquery.Selection) bool {
		value := option.AttrOr("value", "")
		text := htmlutil.CleanText(option.Text())
		if strings.EqualFold(value, want) || htmlutil.MatchOS(text, want) || strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
			picked = value
			return false
		}
		return true
	})
	return picked
}

// cycleCode 周期下拉框（select[name=cycle]，值为 m/q/s/a/b/t）里对应周期的代码；cycle 为空取选中项。
func cycleCode(doc *goquery.Document, cycle domain.BillingCycle) (string, error) {
	sel := doc.Find(`select[name="cycle"]`).First()
	if sel.Length() == 0 {
		if cycle == "" || cycle == domain.CycleMonthly {
			return "m", nil
		}
		return "", fmt.Errorf("%w: billing cycle selector not found", provider.ErrOrderRejected)
	}
	if cycle == "" {
		option := sel.Find("option[selected]").First()
		if option.Length() == 0 {
			option = sel.Find("option").First()
		}
		return option.AttrOr("value", "m"), nil
	}
	var offered []string
	code := ""
	sel.Find("option").Each(func(_ int, option *goquery.Selection) {
		value := option.AttrOr("value", "")
		offered = append(offered, value)
		if cycleCodes[value] == cycle {
			code = value
		}
	})
	if code == "" {
		return "", fmt.Errorf("%w: cycle %s not offered (offered %s)", provider.ErrOrderRejected, cycle, strings.Join(offered, ","))
	}
	return code, nil
}

// orderHostname 主机名补成完整域名；没给时随机一个。
func orderHostname(hostname string) string {
	hostname = strings.TrimSpace(hostname)
	if hostnamePattern.MatchString(hostname) {
		return hostname
	}
	if hostname == "" {
		buf := make([]byte, 3)
		_, _ = rand.Read(buf)
		hostname = "vps-" + hex.EncodeToString(buf)
	}
	return strings.Trim(hostnameJunk.ReplaceAllString(hostname, "-"), "-") + ".example.com"
}

// clearCart 清空购物车（尽力而为）：?cmd=cart&clear=true 会 302 到 /cart/ 再到 /products/。
func (p *Provider) clearCart(ctx context.Context, env provider.Env) {
	if _, err := p.get(ctx, env, "?cmd=cart&clear=true&step=4"); err != nil {
		env.Logger().Warn("hostbill: clear cart", "err", err)
	}
}

// checkoutForm 订单汇总页的结算表单（隐藏域 make=checkout）。
func checkoutForm(doc *goquery.Document) *goquery.Selection {
	form := doc.Find(`input[name="make"][value="checkout"]`).First().Closest("form")
	if form.Length() == 0 {
		return nil
	}
	return form
}

// gatewayLabels 结算表单里的支付方式「值=名称」。
func gatewayLabels(form *goquery.Selection) []string {
	var out []string
	form.Find(`input[name="gateway"]`).Each(func(_ int, radio *goquery.Selection) {
		out = append(out, radio.AttrOr("value", "")+"="+htmlutil.CleanText(radio.Parent().Text()))
	})
	return out
}

// pickGateway 按值或名称包含匹配指定的支付方式；未指定返回空（保留页面默认选中项）。
func pickGateway(form *goquery.Selection, want string) string {
	if want == "" {
		return ""
	}
	want = strings.ToLower(strings.TrimSpace(want))
	picked := ""
	form.Find(`input[name="gateway"]`).EachWithBreak(func(_ int, radio *goquery.Selection) bool {
		value := radio.AttrOr("value", "")
		if strings.EqualFold(value, want) || strings.Contains(strings.ToLower(htmlutil.CleanText(radio.Parent().Text())), want) {
			picked = value
			return false
		}
		return true
	})
	return picked
}

var (
	subtotalPattern = regexp.MustCompile(`(?i)subtotal:?\s*([^\d\s-]*\s*[\d,]+(?:\.\d{2})?(?:\s*[A-Z]{3})?)`)
	discountPattern = regexp.MustCompile(`(?i)(?:discount|promotion|coupon)[^$€£¥-]*?(-\s*[^\d\s-]*\s*[\d,]+(?:\.\d{2})?|[$€£¥]\s*[\d,]+(?:\.\d{2})?)`)
	totalPattern    = regexp.MustCompile(`(?i)total due today:?\s*([^\d\s-]*\s*[\d,]+(?:\.\d{2})?(?:\s*[A-Z]{3})?)`)
)

// cartQuote 读订单汇总页的小计 / 折扣 / 今日应付（今日应付拆成「$」「18.00」两个 span，清洗空白后再匹配）。
func cartQuote(doc *goquery.Document, currency, coupon string) domain.Quote {
	table := doc.Find(".cards-cart table").First()
	if table.Length() == 0 {
		table = doc.Selection
	}
	text := htmlutil.CleanText(table.Text())
	read := func(pattern *regexp.Regexp) domain.Money {
		if m := pattern.FindStringSubmatch(text); m != nil {
			if money, ok := htmlutil.ParseMoney(strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(m[1]), "-"), " ", ""), currency); ok {
				return money
			}
		}
		return domain.Money{Currency: currency}
	}
	quote := domain.Quote{Subtotal: read(subtotalPattern), Discount: read(discountPattern), Total: read(totalPattern)}
	if quote.Total.Cents == 0 && quote.Subtotal.Cents > 0 && quote.Discount.Cents == 0 {
		quote.Total = quote.Subtotal
	}
	quote.CouponValid = coupon == "" || quote.Discount.Cents > 0 || quote.Total.Cents < quote.Subtotal.Cents
	var items []string
	doc.Find(`.cards-cart td[data-label="Description"]`).Each(func(_ int, td *goquery.Selection) {
		items = append(items, htmlutil.CleanText(td.Text()))
	})
	quote.Message = fmt.Sprintf("%s; due today %s", strings.Join(items, " + "), quote.Total)
	return quote
}

// groupOf 商品所在分类：Catalog / RefreshProduct 时记下；重启后还没轮询过就现抓一次目录。
func (p *Provider) groupOf(ctx context.Context, env provider.Env, pid string) (string, error) {
	if group, ok := p.knownGroup(pid); ok {
		return group, nil
	}
	if _, err := p.Catalog(ctx, env); err != nil {
		return "", fmt.Errorf("locate product %s: %w", pid, err)
	}
	if group, ok := p.knownGroup(pid); ok {
		return group, nil
	}
	return "", fmt.Errorf("%w: product %s not found in any cart category", provider.ErrOrderRejected, pid)
}

func (p *Provider) knownGroup(pid string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	group, ok := p.groups[pid]
	return group, ok
}

func (p *Provider) rememberGroups(products []domain.Product) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, product := range products {
		if product.Group != "" {
			p.groups[product.ID] = product.Group
		}
	}
}
