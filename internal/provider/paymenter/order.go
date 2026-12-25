package paymenter

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var _ provider.Orderer = (*Provider)(nil)

// 下单流程（分步商店 + Paymenter 购物车组件，全部经 Livewire update 接口）：
//
//  1. 清空购物车：GET /cart 读 cart 组件，对每个条目调用 removeProduct(<条目 ID>)；
//  2. GET /products/<分类>：打开分步商店时站点会把默认套餐放进购物车（一个会话只占一个条目，之后选套餐改的也是它）；
//     依次调用 setSelectedGroup / setSelectedCountry / setSelectedRegion / selectPlan(<商品 ID>)，
//     再用 setCheckoutSelection(<商品 ID>, 'os_group' | 'template_id', 值) 选系统；
//  3. GET /cart：购物车里应只剩这一条；按规格 updatePlan(<条目>, <计费方案 ID>) 改周期、updateQuantity 改数量，
//     优惠码为属性 coupon + applyCoupon（无效时派发 notify 错误）；
//  4. 结算：属性 tos=true、use_credits=false、gateway=<支付网关 ID> 后调用 checkout，站点生成订单与未支付账单并跳转到
//     /invoices/<ID>。不使用账户余额，只锁单。
//
// 套餐所在的 商品组 / 国家 / 区域 由 Catalog 记录（storePath）；实例刚启动还没轮询过时先走一遍目录。
const defaultOS = "debian 12"

var (
	orderSoldOutPattern = regexp.MustCompile(`(?i)out\s*of\s*stock|sold\s*out|no\s+stock|not\s+(?:in\s+stock|available)|unavailable`)
	selectionPattern    = regexp.MustCompile(`setCheckoutSelection\(\s*(\d+)\s*,\s*'(\w+)'\s*,\s*'([^']*)'\s*\)`)
	invoicePattern      = regexp.MustCompile(`/invoices/(\d+)`)
	orderPattern        = regexp.MustCompile(`/orders?/(\d+)`)
)

// cartState 购物车组件的当前状态（后续调用都基于最新 snapshot）。
type cartState struct {
	page     livewirePage
	snapshot string
	data     map[string]json.RawMessage
	itemID   string
	cycle    domain.BillingCycle
	html     string
}

// Quote 实现 provider.Orderer：把套餐放进购物车、改周期、应用优惠码后读购物车总价，随后清空购物车，不结算。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	_, quote, err := p.prepareCart(ctx, env, spec)
	if err == nil {
		_ = p.clearCart(ctx, env)
	}
	return quote, err
}

// PlaceOrder 实现 provider.Orderer：结算购物车，生成订单与未支付账单（不付款、不扣余额）。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	cart, quote, err := p.prepareCart(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("cart")
	if spec.Coupon != "" && !quote.CouponValid {
		_ = p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, quote.Message)
	}
	updates, gateway, err := checkoutUpdates(cart.data, spec.Gateway)
	if err != nil {
		_ = p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, err
	}
	if spec.DryRun {
		_ = p.clearCart(ctx, env)
		message := fmt.Sprintf("dry run: stopped before checkout; cart item %s, cycle %s, gateway=%s (offered %s); %s", cart.itemID, cart.cycle, gateway, strings.Join(gatewayIDs(cart.data), ","), timings)
		if quote.Message != "" {
			message += "; " + quote.Message
		}
		return domain.OrderResult{Total: quote.Total, Message: message}, nil
	}
	result, err := cart.page.update(ctx, cart.snapshot, updates, []livewireCall{{Method: "checkout", Params: []any{}}})
	timings.Lap("checkout")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("checkout: %w; %s", err, timings)
	}
	order := domain.OrderResult{Total: quote.Total, PayURL: result.redirect}
	env.Logger().Info("paymenter checkout submit",
		"product", spec.ProductID,
		"gateway", gateway,
		"redirect", result.redirect,
		"errors", result.errorText(),
		"total", quote.Total.String(),
	)
	if result.redirect != "" && isLoginURL(result.redirect) {
		return order, provider.ErrSessionExpired
	}
	if m := invoicePattern.FindStringSubmatch(result.redirect); m != nil {
		order.InvoiceID = m[1]
		order.OrderID = m[1]
		if o := orderPattern.FindStringSubmatch(result.redirect); o != nil {
			order.OrderID = o[1]
		}
		order.Message = timings.Append(fmt.Sprintf("invoice #%s created (gateway %s)", m[1], gateway))
		return order, nil
	}
	message := result.errorText()
	if result.redirect != "" && message == "" {
		if u, err := url.Parse(result.redirect); err == nil {
			path := strings.TrimRight(strings.ToLower(u.Path), "/")
			if path == "" || path == "/cart" || path == "/account" || strings.HasSuffix(path, "/cart") {
				return order, fmt.Errorf("%w: checkout redirected back to %s; %s", provider.ErrOrderRejected, result.redirect, timings)
			}
		}
		// 未知去向（如直接跳到服务列表）：订单多半已生成，交给用户在站点确认。
		order.Message = timings.Append("checkout redirected to " + result.redirect)
		return order, nil
	}
	if orderSoldOutPattern.MatchString(message) {
		return order, fmt.Errorf("%w: %s; %s", provider.ErrOutOfStock, message, timings)
	}
	return order, fmt.Errorf("%w: checkout: %s; %s", provider.ErrOrderRejected, cmp.Or(message, "no redirect"), timings)
}

// prepareCart 清空购物车、在分步商店选中套餐与系统，再在购物车里改周期 / 数量、应用优惠码。
func (p *Provider) prepareCart(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*cartState, domain.Quote, error) {
	path, listed, err := p.locate(ctx, env, spec.ProductID)
	if err != nil {
		return nil, domain.Quote{}, err
	}
	if err := p.clearCart(ctx, env); err != nil {
		return nil, domain.Quote{}, fmt.Errorf("clear cart: %w", err)
	}
	if listed != "" {
		err = p.addListed(ctx, env, spec, listed)
	} else {
		err = p.selectPlan(ctx, env, spec, path)
	}
	if err != nil {
		return nil, domain.Quote{}, err
	}
	cart, err := p.loadCart(ctx, env)
	if err != nil {
		return nil, domain.Quote{}, err
	}
	items := cart.itemIDs()
	if len(items) != 1 {
		return nil, domain.Quote{}, fmt.Errorf("%w: cart holds %d items after selecting product %s", provider.ErrOrderRejected, len(items), spec.ProductID)
	}
	cart.itemID = items[0]
	plans := billingPlans(cart.html, cart.itemID)
	cart.cycle = selectedCycle(plans)
	if listed != "" && len(plans) == 0 {
		cart.cycle = spec.Cycle // chosen on the product page; this cart cannot change it
	}
	if spec.Cycle != "" && spec.Cycle != cart.cycle {
		idx := slices.IndexFunc(plans, func(plan billingPlan) bool { return plan.cycle == spec.Cycle })
		if idx < 0 {
			return nil, domain.Quote{}, fmt.Errorf("%w: cycle %s not offered for %s", provider.ErrOrderRejected, spec.Cycle, spec.ProductID)
		}
		if err := cart.apply(ctx, nil, livewireCall{Method: "updatePlan", Params: []any{atoiOr(cart.itemID), plans[idx].id}}); err != nil {
			return nil, domain.Quote{}, fmt.Errorf("update billing cycle: %w", err)
		}
		cart.cycle = spec.Cycle
	}
	if spec.Qty > 1 && cart.data["quantities"] == nil {
		return nil, domain.Quote{}, fmt.Errorf("%w: this shop orders one server at a time", provider.ErrOrderRejected)
	}
	if spec.Qty > 1 {
		if err := cart.apply(ctx, nil, livewireCall{Method: "updateQuantity", Params: []any{atoiOr(cart.itemID), spec.Qty}}); err != nil {
			return nil, domain.Quote{}, fmt.Errorf("update quantity: %w", err)
		}
	}
	quote := domain.Quote{CouponValid: spec.Coupon == ""}
	if spec.Coupon != "" {
		result, err := cart.page.update(ctx, cart.snapshot, map[string]any{"coupon": spec.Coupon}, []livewireCall{{Method: "applyCoupon", Params: []any{}}})
		if err != nil {
			return nil, domain.Quote{}, fmt.Errorf("apply coupon: %w", err)
		}
		cart.snapshot, cart.data = result.snapshot, result.data
		if message := result.errorText(); message != "" {
			quote.Message = message
		} else {
			quote.CouponValid = true
			quote.Message = "coupon applied"
		}
	}
	fillQuote(cart.data, p.currency, &quote)
	if spec.Coupon != "" && quote.CouponValid && quote.Discount.Cents == 0 && (quote.Subtotal.Cents == 0 || quote.Total.Cents >= quote.Subtotal.Cents) {
		quote.CouponValid = false
		quote.Message = "coupon accepted but no discount applied"
	}
	env.Logger().Info("paymenter cart prepared",
		"product", spec.ProductID,
		"item", cart.itemID,
		"cycle", cart.cycle,
		"coupon", spec.Coupon,
		"coupon_valid", quote.CouponValid,
		"subtotal", quote.Subtotal.String(),
		"discount", quote.Discount.String(),
		"total", quote.Total.String(),
		"gateways", gatewayIDs(cart.data),
	)
	return cart, quote, nil
}

// locate 商品在分步商店里的位置，或普通商店里的分类（listed，非空即普通商品）；未记录时先拉一次目录。
func (p *Provider) locate(ctx context.Context, env provider.Env, productID string) (path storePath, listed string, err error) {
	for attempt := range 2 {
		if path, ok := p.pathOf(productID); ok {
			return path, "", nil
		}
		if category, ok := p.categoryOf(productID); ok {
			return storePath{}, category, nil
		}
		if attempt == 0 {
			if _, err := p.Catalog(ctx, env); err != nil {
				return storePath{}, "", fmt.Errorf("load catalog: %w", err)
			}
		}
	}
	return storePath{}, "", fmt.Errorf("%w: product %s is no longer listed", provider.ErrOrderRejected, productID)
}

// addListed puts a product of an ordinary shop into the cart: /products/<category>/<slug>/checkout is the component
// products.checkout, whose checkout() stores the selection and redirects to /cart. Sold-out products have no such page.
func (p *Provider) addListed(ctx context.Context, env provider.Env, spec domain.OrderSpec, category string) error {
	path := "/products/" + category + "/" + spec.ProductID + "/checkout"
	loaded, err := p.getPage(ctx, env, path)
	if err != nil {
		return fmt.Errorf("product page: %w", err)
	}
	snapshot := componentSnapshot(loaded.doc, "products.checkout")
	if snapshot == "" {
		return fmt.Errorf("%w: %s has no order form", provider.ErrOutOfStock, spec.ProductID)
	}
	updates := map[string]any{}
	options := loaded.doc.Find(`select[name="plan_id"] option`)
	if spec.Cycle != "" && options.Length() > 0 {
		option := options.FilterFunction(func(_ int, option *goquery.Selection) bool { return htmlutil.ParseCycle(option.Text()) == spec.Cycle }).First()
		if option.Length() == 0 {
			return fmt.Errorf("%w: cycle %s not offered for %s", provider.ErrOrderRejected, spec.Cycle, spec.ProductID)
		}
		updates["plan_id"] = atoiOr(option.AttrOr("value", ""))
	}
	for key, value := range spec.Options {
		updates[key] = value
	}
	lp := p.livewirePageOf(env, loaded.doc, loaded.resp.Body, loaded.resp.URL)
	result, err := lp.update(ctx, snapshot, updates, []livewireCall{{Method: "checkout", Params: []any{}}})
	if err != nil {
		return fmt.Errorf("add to cart: %w", err)
	}
	if message := result.errorText(); message != "" || result.redirect == "" {
		message = cmp.Or(message, "no redirect to the cart")
		if orderSoldOutPattern.MatchString(message) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return fmt.Errorf("%w: add to cart: %s", provider.ErrOrderRejected, message)
	}
	return nil
}

var removePattern = regexp.MustCompile(`removeProduct\((\d+)\)`)

// itemIDs lists the cart items; versions without the quantities property only name them in the remove buttons.
func (c *cartState) itemIDs() []string {
	if _, ok := c.data["quantities"]; ok {
		return cartItemIDs(c.data)
	}
	var ids []string
	for _, match := range removePattern.FindAllStringSubmatch(c.html, -1) {
		if !slices.Contains(ids, match[1]) {
			ids = append(ids, match[1])
		}
	}
	return ids
}

// clearCart 删除购物车里的全部条目（含打开商店时自动加入的默认套餐）。
func (p *Provider) clearCart(ctx context.Context, env provider.Env) error {
	cart, err := p.loadCart(ctx, env)
	if err != nil {
		return err
	}
	items := cart.itemIDs()
	if len(items) == 0 {
		return nil
	}
	calls := make([]livewireCall, 0, len(items))
	for _, item := range items {
		calls = append(calls, livewireCall{Method: "removeProduct", Params: []any{atoiOr(item)}})
	}
	return cart.apply(ctx, nil, calls...)
}

// loadCart GET /cart 读购物车组件（需登录）。
func (p *Provider) loadCart(ctx context.Context, env provider.Env) (*cartState, error) {
	loaded, err := p.getAuthed(ctx, env, "/cart")
	if err != nil {
		return nil, fmt.Errorf("cart page: %w", err)
	}
	snapshot := componentSnapshot(loaded.doc, "cart")
	if snapshot == "" {
		return nil, fmt.Errorf("paymenter: cart component not found on %s", loaded.resp.URL)
	}
	var snap struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(snapshot), &snap); err != nil {
		return nil, fmt.Errorf("paymenter: cart snapshot: %w", err)
	}
	return &cartState{
		page:     p.livewirePageOf(env, loaded.doc, loaded.resp.Body, loaded.resp.URL),
		snapshot: snapshot,
		data:     snap.Data,
		html:     string(loaded.resp.Body),
	}, nil
}

// apply 在购物车组件上执行调用，校验错误或 error 提示视为失败。
func (c *cartState) apply(ctx context.Context, updates map[string]any, calls ...livewireCall) error {
	result, err := c.page.update(ctx, c.snapshot, updates, calls)
	if err != nil {
		return err
	}
	c.snapshot, c.data = result.snapshot, result.data
	if result.html != "" {
		c.html = result.html
	}
	if message := result.errorText(); message != "" {
		if orderSoldOutPattern.MatchString(message) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	return nil
}

// selectPlan 打开分步商店并选中套餐与系统；套餐卡片显示售罄时报 ErrOutOfStock。
func (p *Provider) selectPlan(ctx context.Context, env provider.Env, spec domain.OrderSpec, path storePath) error {
	pid, err := strconv.Atoi(spec.ProductID)
	if err != nil {
		return fmt.Errorf("%w: product id %q is not numeric", provider.ErrOrderRejected, spec.ProductID)
	}
	pageURL := p.CategoryURL(path.category)
	store, err := p.getPage(ctx, env, "/products/"+path.category)
	if err != nil {
		return fmt.Errorf("store page: %w", err)
	}
	snapshot := storeSnapshot(store.doc)
	if snapshot == "" {
		return fmt.Errorf("paymenter: store component not found at %s", pageURL)
	}
	lp := p.livewirePageOf(env, store.doc, store.resp.Body, pageURL)
	var calls []livewireCall
	for _, step := range []struct{ method, id string }{{"setSelectedGroup", path.group}, {"setSelectedCountry", path.country}, {"setSelectedRegion", path.region}} {
		if id, err := strconv.Atoi(step.id); err == nil {
			calls = append(calls, livewireCall{Method: step.method, Params: []any{id}})
		}
	}
	calls = append(calls, livewireCall{Method: "selectPlan", Params: []any{pid}})
	result, err := lp.update(ctx, snapshot, nil, calls)
	if err != nil {
		return fmt.Errorf("select plan: %w", err)
	}
	if message := result.errorText(); message != "" {
		if orderSoldOutPattern.MatchString(message) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return fmt.Errorf("%w: select plan: %s", provider.ErrOrderRejected, message)
	}
	doc, err := htmlutil.Parse([]byte(result.html))
	if err != nil {
		return err
	}
	matchedPlan := false
	for _, prod := range p.parsePlans(doc.Selection, path.category, pageURL, location{}) {
		if prod.ID != spec.ProductID {
			continue
		}
		matchedPlan = true
		if prod.Stock.Status == domain.StockOut {
			return fmt.Errorf("%w: %s: %s", provider.ErrOutOfStock, prod.Name, cmp.Or(prod.Stock.Reason, "sold out"))
		}
	}
	if !matchedPlan {
		return fmt.Errorf("%w: product %s not found after selecting region %s", provider.ErrOrderRejected, spec.ProductID, path.region)
	}
	osName, err := p.selectOS(ctx, lp, result, pid, spec)
	if err != nil {
		return err
	}
	env.Logger().Info("paymenter plan selected", "product", spec.ProductID, "region", path.region, "os", osName)
	return nil
}

// osChoice 商店里的一个系统选项按钮（os_group 或 template_id）。
type osChoice struct {
	field, value, label string
	active              bool
}

func osChoices(html string, pid int) []osChoice {
	doc, err := htmlutil.Parse([]byte(html))
	if err != nil {
		return nil
	}
	var out []osChoice
	doc.Find(`[wire\:click*="setCheckoutSelection"]`).Each(func(_ int, node *goquery.Selection) {
		m := selectionPattern.FindStringSubmatch(node.AttrOr("wire:click", ""))
		if m == nil || m[1] != strconv.Itoa(pid) {
			return
		}
		out = append(out, osChoice{field: m[2], value: m[3], label: htmlutil.CleanText(node.Text()), active: node.HasClass("is-active")})
	})
	return out
}

// selectOS 选系统：spec.Options 的 os_group / template_id 直接用；否则按 spec.OS（默认 Debian 12）匹配模板名称，
// 当前系统族里没有就先切换到名称匹配的系统族。未指定系统且找不到默认值时保留站点默认。返回最终选中的模板名称。
func (p *Provider) selectOS(ctx context.Context, lp livewirePage, result *livewireResult, pid int, spec domain.OrderSpec) (string, error) {
	snapshot := result.snapshot
	choices := osChoices(result.html, pid)
	call := func(field, value string) error {
		res, err := lp.update(ctx, snapshot, nil, []livewireCall{{Method: "setCheckoutSelection", Params: []any{pid, field, value}}})
		if err != nil {
			return fmt.Errorf("select %s: %w", field, err)
		}
		if message := res.errorText(); message != "" {
			return fmt.Errorf("%w: select %s=%s: %s", provider.ErrOrderRejected, field, value, message)
		}
		snapshot = res.snapshot
		choices = osChoices(res.html, pid)
		return nil
	}
	group, template := strings.TrimSpace(spec.Options["os_group"]), strings.TrimSpace(spec.Options["template_id"])
	if group != "" || template != "" {
		if group != "" {
			if err := call("os_group", group); err != nil {
				return "", err
			}
		}
		if template != "" {
			if err := call("template_id", template); err != nil {
				return "", err
			}
		}
		return activeTemplate(choices), nil
	}
	want := strings.ToLower(strings.TrimSpace(spec.OS))
	explicit := want != ""
	want = cmp.Or(want, defaultOS)
	pick, ok := matchTemplate(choices, want)
	if !ok {
		offered := choices
		for _, choice := range offered {
			// 系统族按名称首词匹配（"rocky 9" → Rocky Linux，"ubuntu 24" → Ubuntu）。
			family := strings.Fields(choice.label)
			if choice.field != "os_group" || choice.active || len(family) == 0 || !htmlutil.MatchOS(want, family[0]) {
				continue
			}
			if err := call("os_group", choice.value); err != nil {
				return "", err
			}
			pick, ok = matchTemplate(choices, want)
			break
		}
		if !ok && explicit {
			var labels []string
			for _, choice := range offered {
				labels = append(labels, choice.label)
			}
			return "", fmt.Errorf("%w: os %q not offered (offered %s)", provider.ErrOrderRejected, spec.OS, strings.Join(labels, ", "))
		}
	}
	if ok && !pick.active {
		if err := call("template_id", pick.value); err != nil {
			return "", err
		}
	}
	return activeTemplate(choices), nil
}

func activeTemplate(choices []osChoice) string {
	for _, choice := range choices {
		if choice.field == "template_id" && choice.active {
			return choice.label
		}
	}
	return ""
}

func matchTemplate(choices []osChoice, want string) (osChoice, bool) {
	for _, choice := range choices {
		if choice.field == "template_id" && (choice.value == want || htmlutil.MatchOS(choice.label, want)) {
			return choice, true
		}
	}
	return osChoice{}, false
}

// cartItemIDs 购物车条目 ID（cart 组件 quantities 的键）。
func cartItemIDs(data map[string]json.RawMessage) []string {
	var tuple []json.RawMessage
	if json.Unmarshal(data["quantities"], &tuple) != nil || len(tuple) == 0 {
		return nil
	}
	var quantities map[string]json.RawMessage
	if json.Unmarshal(tuple[0], &quantities) != nil {
		return nil
	}
	ids := make([]string, 0, len(quantities))
	for id := range quantities {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// billingPlan 购物车条目的一个计费方案（select#plan_<条目> 的选项）。
type billingPlan struct {
	id       string
	cycle    domain.BillingCycle
	selected bool
}

func billingPlans(html, itemID string) []billingPlan {
	doc, err := htmlutil.Parse([]byte(html))
	if err != nil {
		return nil
	}
	var plans []billingPlan
	doc.Find("select#plan_" + itemID + " option").Each(func(_ int, option *goquery.Selection) {
		_, selected := option.Attr("selected")
		plans = append(plans, billingPlan{id: option.AttrOr("value", ""), cycle: htmlutil.ParseCycle(option.Text()), selected: selected})
	})
	return plans
}

func selectedCycle(plans []billingPlan) domain.BillingCycle {
	for _, plan := range plans {
		if plan.selected {
			return plan.cycle
		}
	}
	if len(plans) > 0 {
		return plans[0].cycle
	}
	return ""
}

// cartTotal cart 组件 total 属性（Price 对象，Livewire 序列化为 [值, {"s":"price"}]）。
type cartTotal struct {
	Price            float64 `json:"price"`
	SetupFee         float64 `json:"setup_fee"`
	Discount         float64 `json:"discount"`
	OriginalPrice    float64 `json:"original_price"`
	OriginalSetupFee float64 `json:"original_setup_fee"`
	Currency         struct {
		Code string `json:"code"`
	} `json:"currency"`
	Formatted struct {
		Total string `json:"total"`
	} `json:"formatted"`
}

func fillQuote(data map[string]json.RawMessage, fallbackCurrency string, quote *domain.Quote) {
	var tuple []json.RawMessage
	var total cartTotal
	if json.Unmarshal(data["total"], &tuple) != nil || len(tuple) == 0 || json.Unmarshal(tuple[0], &total) != nil {
		return
	}
	currency := strings.ToUpper(cmp.Or(total.Currency.Code, fallbackCurrency))
	cents := func(v float64) int64 { return int64(math.Round(v * 100)) }
	quote.Total = domain.Money{Cents: cents(total.Price + total.SetupFee), Currency: currency}
	if money, ok := parseMoney(total.Formatted.Total, currency); ok {
		quote.Total = domain.Money{Cents: money.Cents, Currency: currency}
	}
	subtotal := cents(total.OriginalPrice + total.OriginalSetupFee)
	if subtotal == 0 {
		subtotal = quote.Total.Cents
	}
	quote.Subtotal = domain.Money{Cents: subtotal, Currency: currency}
	discount := max(cents(total.Discount), subtotal-quote.Total.Cents, 0)
	quote.Discount = domain.Money{Cents: discount, Currency: currency}
}

// gatewayIDs 购物车可选支付网关 ID（gateways 属性是模型集合：[[ [null,{"key":8}], … ], {"s":"arr"}]）。
func gatewayIDs(data map[string]json.RawMessage) []string {
	var tuple []json.RawMessage
	if json.Unmarshal(data["gateways"], &tuple) != nil || len(tuple) == 0 {
		return nil
	}
	var models [][]json.RawMessage
	if json.Unmarshal(tuple[0], &models) != nil {
		return nil
	}
	var ids []string
	for _, model := range models {
		if len(model) < 2 {
			continue
		}
		var meta struct {
			Key json.Number `json:"key"`
		}
		if json.Unmarshal(model[1], &meta) == nil && meta.Key != "" {
			ids = append(ids, meta.Key.String())
		}
	}
	return ids
}

// checkoutUpdates 结算前的属性：同意条款、不用余额、支付网关（spec.Gateway 为网关 ID；"credits" 表示用账户余额）。
func checkoutUpdates(data map[string]json.RawMessage, want string) (map[string]any, string, error) {
	updates := map[string]any{"tos": true, "use_credits": false}
	gateways := gatewayIDs(data)
	var current json.Number
	_ = json.Unmarshal(data["gateway"], &current)
	gateway := current.String()
	want = strings.TrimSpace(want)
	switch {
	case strings.EqualFold(want, "credits") || strings.EqualFold(want, "credit"):
		updates["use_credits"] = true
		return updates, "credits", nil
	case want != "":
		if !slices.Contains(gateways, want) {
			return nil, "", fmt.Errorf("%w: gateway %q not offered (offered gateway ids %s)", provider.ErrOrderRejected, want, strings.Join(gateways, ","))
		}
		gateway = want
	case gateway == "" && len(gateways) > 0:
		gateway = gateways[0]
	}
	if id, err := strconv.Atoi(gateway); err == nil {
		updates["gateway"] = id
	}
	return updates, gateway, nil
}

func atoiOr(value string) any {
	if n, err := strconv.Atoi(value); err == nil {
		return n
	}
	return value
}
