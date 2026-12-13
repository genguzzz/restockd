package isvoro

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

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

// 下单流程（与购买页一致）：DELETE /cart 清空 → POST /cart/items 加入商品与方案（checkout_config 填系统等必选项）
// → 可选 POST /cart/coupon → POST /checkout {gateway_id} 生成账单，返回 invoice_id 与支付页 redirect_url，不付款。
//
// 前端结算时还会上报设备指纹 / GPS（POST /risk/client-profile）换 X-Risk-Session-Token 头；采集失败时前端也会省略该头，
// 这里不伪造指纹，直接省略。

var outOfStockPattern = regexp.MustCompile(`(?i)stock|库存|售罄|sold ?out`)

type checkoutField struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Options  []struct {
		Label string          `json:"label"`
		Value json.RawMessage `json:"value"`
	} `json:"options"`
}

type productDetail struct {
	rawProduct
	CheckoutFields []checkoutField `json:"checkout_fields"`
}

type rawCart struct {
	CurrencyCode      string     `json:"currency_code"`
	Subtotal          flexNumber `json:"subtotal"`
	SetupFee          flexNumber `json:"setup_fee"`
	Discount          flexNumber `json:"discount"`
	SeckillDiscount   flexNumber `json:"seckill_discount"`
	AffiliateDiscount flexNumber `json:"affiliate_discount"`
	MemberDiscount    flexNumber `json:"member_discount"`
	TaxAmount         flexNumber `json:"tax_amount"`
	Total             flexNumber `json:"total"`
	Items             []struct {
		ProductID int `json:"product_id"`
		PlanID    int `json:"plan_id"`
	} `json:"items"`
}

type orderPlan struct {
	product productDetail
	plan    rawPlan
	config  map[string]string
}

// slugFor 商品 ID → slug：优先用目录轮询时的缓存，缺失时重新拉一次商品列表。
func (p *Provider) slugFor(ctx context.Context, env provider.Env, id int) (string, error) {
	p.mu.Lock()
	slug := p.slugs[id]
	p.mu.Unlock()
	if slug != "" {
		return slug, nil
	}
	if _, err := p.listProducts(ctx, env); err != nil {
		return "", err
	}
	p.mu.Lock()
	slug = p.slugs[id]
	p.mu.Unlock()
	if slug == "" {
		return "", fmt.Errorf("%w: product %d is no longer listed", provider.ErrOutOfStock, id)
	}
	return slug, nil
}

// prepare GET /products/{slug} 取实时库存、方案与结算字段，选定周期并填好 checkout_config。
func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (orderPlan, error) {
	id, err := strconv.Atoi(strings.TrimSpace(spec.ProductID))
	if err != nil || id <= 0 {
		return orderPlan{}, fmt.Errorf("%w: bad product id %q", provider.ErrOrderRejected, spec.ProductID)
	}
	if spec.Qty > 1 {
		return orderPlan{}, fmt.Errorf("%w: only one server per order is supported", provider.ErrOrderRejected)
	}
	slug, err := p.slugFor(ctx, env, id)
	if err != nil {
		return orderPlan{}, err
	}
	var plan orderPlan
	if err := p.call(ctx, env, http.MethodGet, "/products/"+url.PathEscape(slug), nil, &plan.product); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
			return orderPlan{}, fmt.Errorf("%w: product %s is no longer listed", provider.ErrOutOfStock, slug)
		}
		return orderPlan{}, fmt.Errorf("product %s: %w", slug, err)
	}
	if plan.product.ID != id {
		return orderPlan{}, fmt.Errorf("%w: slug %s now points at product %d", provider.ErrOrderRejected, slug, plan.product.ID)
	}
	if st := stock(plan.product.Stock); plan.product.Hidden || !st.Status.Orderable() {
		return orderPlan{}, fmt.Errorf("%w: product %d is sold out", provider.ErrOutOfStock, id)
	}
	want := cmp.Or(spec.Cycle, domain.CycleMonthly)
	var plans []rawPlan
	for _, candidate := range plan.product.Plans {
		if !candidate.Hidden {
			plans = append(plans, candidate)
		}
	}
	found := false
	for _, candidate := range plans {
		if cycle, ok := planCycle(candidate); ok && cycle == want {
			plan.plan, found = candidate, true
			break
		}
	}
	if !found {
		if spec.Cycle != "" || len(plans) == 0 {
			return orderPlan{}, fmt.Errorf("%w: cycle %s not offered for product %d", provider.ErrOrderRejected, want, id)
		}
		plan.plan = plans[0]
	}
	plan.config, err = checkoutConfig(plan.product.CheckoutFields, spec)
	if err != nil {
		return orderPlan{}, err
	}
	return plan, nil
}

// checkoutConfig 结算字段取值：spec.Options[字段名] 优先；系统（os）按 spec.OS 匹配选项，默认 Debian 12 → Debian → Ubuntu；
// 其余必选下拉取第一项。
func checkoutConfig(fields []checkoutField, spec domain.OrderSpec) (map[string]string, error) {
	out := map[string]string{}
	for _, field := range fields {
		if field.Name == "" {
			continue
		}
		if value := strings.TrimSpace(spec.Options[field.Name]); value != "" {
			out[field.Name] = value
			continue
		}
		if len(field.Options) == 0 {
			if field.Required {
				return nil, fmt.Errorf("%w: required checkout field %q (%s) has no value; set it in order options", provider.ErrOrderRejected, field.Name, field.Label)
			}
			continue
		}
		values := make([]string, len(field.Options))
		labels := make([]string, len(field.Options))
		for i, option := range field.Options {
			values[i] = strings.Trim(strings.TrimSpace(string(option.Value)), `"`)
			labels[i] = strings.ToLower(option.Label)
		}
		isOS := strings.EqualFold(field.Name, "os") || strings.Contains(field.Label, "系统")
		pick := -1
		if want := strings.ToLower(strings.TrimSpace(spec.OS)); isOS && want != "" {
			for i := range values {
				if values[i] == want || labels[i] == want {
					pick = i
					break
				}
			}
			for i := range labels {
				if pick < 0 && strings.Contains(labels[i], want) {
					pick = i
				}
			}
			if pick < 0 {
				return nil, fmt.Errorf("%w: os %q not offered", provider.ErrOrderRejected, spec.OS)
			}
		}
		if pick < 0 && isOS {
			for _, prefer := range []string{"debian 12", "debian", "ubuntu"} {
				for i := range labels {
					if pick < 0 && strings.Contains(labels[i], prefer) {
						pick = i
					}
				}
			}
		}
		if pick < 0 {
			if !field.Required {
				continue
			}
			pick = 0
		}
		out[field.Name] = values[pick]
	}
	return out, nil
}

// fillCart 清空购物车后加入本商品，有优惠码时应用；返回站点算好的购物车金额。
func (p *Provider) fillCart(ctx context.Context, env provider.Env, plan orderPlan, coupon string) (rawCart, error) {
	if err := p.call(ctx, env, http.MethodDelete, "/cart", nil, nil); err != nil {
		return rawCart{}, fmt.Errorf("clear cart: %w", err)
	}
	item := map[string]any{"product_id": plan.product.ID, "plan_id": plan.plan.ID, "quantity": 1}
	if len(plan.config) > 0 {
		item["checkout_config"] = plan.config
	}
	var cart rawCart
	if err := p.call(ctx, env, http.MethodPost, "/cart/items", item, &cart); err != nil {
		return rawCart{}, fmt.Errorf("add to cart: %w", classifyOrderErr(err))
	}
	matched := false
	for _, line := range cart.Items {
		matched = matched || (line.ProductID == plan.product.ID && line.PlanID == plan.plan.ID)
	}
	if !matched || len(cart.Items) != 1 {
		return rawCart{}, fmt.Errorf("%w: cart does not hold exactly product %d plan %d", provider.ErrOrderRejected, plan.product.ID, plan.plan.ID)
	}
	if coupon != "" {
		var preview rawCart
		if err := p.call(ctx, env, http.MethodPost, "/cart/coupon", map[string]string{"code": coupon}, &preview); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.status != http.StatusForbidden && apiErr.status != http.StatusTooManyRequests &&
				((apiErr.status >= 400 && apiErr.status < 500) || apiErr.status == http.StatusOK) {
				return cart, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, apiErr.message)
			}
			return rawCart{}, fmt.Errorf("apply coupon: %w", err)
		}
		if float64(preview.Discount) <= 0 {
			return preview, fmt.Errorf("%w: %s: no discount applied", provider.ErrCouponInvalid, coupon)
		}
		cart = preview
	}
	return cart, nil
}

func (p *Provider) cartQuote(cart rawCart, coupon string) domain.Quote {
	currency := strings.ToUpper(cmp.Or(cart.CurrencyCode, p.currency))
	discount := float64(cart.Discount) + float64(cart.SeckillDiscount) + float64(cart.AffiliateDiscount) + float64(cart.MemberDiscount)
	return domain.Quote{
		Subtotal:    money(float64(cart.Subtotal)+float64(cart.SetupFee), currency),
		Discount:    money(discount, currency),
		Total:       money(float64(cart.Total), currency),
		CouponValid: coupon == "" || float64(cart.Discount) > 0,
	}
}

// Quote 实现 provider.Orderer：用购物车让站点算价（含会员 / 推广折扣与优惠码），算完清空购物车。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	plan, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	coupon := strings.TrimSpace(spec.Coupon)
	cart, err := p.fillCart(ctx, env, plan, coupon)
	defer p.clearCart(ctx, env)
	if errors.Is(err, provider.ErrCouponInvalid) {
		quote := p.cartQuote(cart, "")
		quote.CouponValid, quote.Message = false, err.Error()
		return quote, nil
	}
	if err != nil {
		return domain.Quote{}, err
	}
	return p.cartQuote(cart, coupon), nil
}

func (p *Provider) clearCart(ctx context.Context, env provider.Env) {
	if err := p.call(context.WithoutCancel(ctx), env, http.MethodDelete, "/cart", nil, nil); err != nil {
		env.Logger().Warn("isvoro clear cart", "err", err)
	}
}

type rawGateway struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Extension string `json:"extension"`
	Enabled   *bool  `json:"enabled"`
}

// pickGateway 按 ID / 名称 / 扩展名匹配支付方式，未指定时优先取第一个非余额类的启用网关，避免误扣余额。
func pickGateway(gateways []rawGateway, want string) (rawGateway, error) {
	var enabled []rawGateway
	for _, gateway := range gateways {
		if gateway.Enabled == nil || *gateway.Enabled {
			enabled = append(enabled, gateway)
		}
	}
	if len(enabled) == 0 {
		return rawGateway{}, fmt.Errorf("%w: no payment gateway available", provider.ErrOrderRejected)
	}
	want = strings.TrimSpace(want)
	if want == "" {
		for _, gateway := range enabled {
			if !isBalanceGateway(gateway) {
				return gateway, nil
			}
		}
		return enabled[0], nil
	}
	for _, gateway := range enabled {
		if strconv.Itoa(gateway.ID) == want || strings.EqualFold(gateway.Name, want) || strings.EqualFold(gateway.Extension, want) {
			return gateway, nil
		}
	}
	for _, gateway := range enabled {
		if strings.Contains(strings.ToLower(gateway.Name+" "+gateway.Extension), strings.ToLower(want)) {
			return gateway, nil
		}
	}
	return rawGateway{}, fmt.Errorf("%w: payment gateway %q not offered", provider.ErrOrderRejected, want)
}

func isBalanceGateway(g rawGateway) bool {
	s := strings.ToLower(g.Name + " " + g.Extension)
	return strings.Contains(s, "balance") || strings.Contains(s, "wallet") || strings.Contains(s, "credit") || strings.Contains(s, "余额")
}

// PlaceOrder 实现 provider.Orderer：备好购物车后 POST /checkout {gateway_id} 生成待付账单；
// 演练模式停在结算前，并清空购物车。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	plan, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	var gateways []rawGateway
	if err := p.call(ctx, env, http.MethodGet, "/checkout/gateways", nil, &gateways); err != nil {
		return domain.OrderResult{}, fmt.Errorf("gateways: %w", err)
	}
	gateway, err := pickGateway(gateways, cmp.Or(spec.Gateway, env.Site.Config["gateway"]))
	if err != nil {
		return domain.OrderResult{}, err
	}
	coupon := strings.TrimSpace(spec.Coupon)
	cart, err := p.fillCart(ctx, env, plan, coupon)
	if err != nil {
		p.clearCart(ctx, env)
		if errors.Is(err, provider.ErrCouponInvalid) {
			return domain.OrderResult{Total: p.cartQuote(cart, "").Total}, err
		}
		return domain.OrderResult{}, err
	}
	quote := p.cartQuote(cart, coupon)
	timings.Lap("cart")
	summary := fmt.Sprintf("product=%s plan=%d config=%v gateway=%s", plan.product.Slug, plan.plan.ID, plan.config, gateway.Name)
	if spec.DryRun {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total, Message: "dry run: checkout not submitted; " + summary}, nil
	}

	var resp struct {
		InvoiceID    json.RawMessage `json:"invoice_id"`
		OrderID      json.RawMessage `json:"order_id"`
		RedirectURL  string          `json:"redirect_url"`
		PaymentURL   string          `json:"payment_url"`
		PaymentError string          `json:"payment_error"`
	}
	err = p.call(ctx, env, http.MethodPost, "/checkout", map[string]any{"gateway_id": gateway.ID}, &resp)
	timings.Lap("checkout")
	if err != nil {
		p.clearCart(ctx, env)
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("checkout: %w; %s", classifyOrderErr(err), timings)
	}
	invoiceID, orderID := rawID(resp.InvoiceID), rawID(resp.OrderID)
	if invoiceID == "" && orderID == "" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: checkout returned no invoice", provider.ErrOrderRejected)
	}
	result := domain.OrderResult{OrderID: cmp.Or(orderID, invoiceID), InvoiceID: invoiceID, Total: quote.Total, PayURL: p.absURL(cmp.Or(resp.RedirectURL, resp.PaymentURL))}
	if result.PayURL == "" && invoiceID != "" {
		result.PayURL = p.baseURL + "/invoices/" + invoiceID
	}
	message := fmt.Sprintf("invoice #%s created (%s)", cmp.Or(invoiceID, "-"), summary)
	if resp.PaymentError != "" {
		message += "; payment page error: " + resp.PaymentError
	}
	result.Message = timings.Append(message)
	env.Logger().Info("isvoro order placed", "product", spec.ProductID, "invoice_id", invoiceID, "total", quote.Total.String(), "timings", timings.String())
	return result, nil
}

// CancelOrder 实现 provider.Canceler：POST /invoices/{id}/cancel 作废待付账单。
func (p *Provider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	invoiceID := cmp.Or(result.InvoiceID, result.OrderID)
	if invoiceID == "" {
		return fmt.Errorf("%w: order has no invoice id", provider.ErrOrderRejected)
	}
	if err := p.call(ctx, env, http.MethodPost, "/invoices/"+url.PathEscape(invoiceID)+"/cancel", nil, nil); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status >= 400 && apiErr.status < 500 {
			return fmt.Errorf("%w: %s", provider.ErrOrderRejected, apiErr.message)
		}
		return fmt.Errorf("cancel invoice %s: %w", invoiceID, err)
	}
	return nil
}

func (p *Provider) absURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	return p.baseURL + "/" + strings.TrimLeft(raw, "/")
}

func rawID(raw json.RawMessage) string {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" || text == "0" {
		return ""
	}
	return text
}

func classifyOrderErr(err error) error {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return err
	}
	if outOfStockPattern.MatchString(apiErr.message) {
		return fmt.Errorf("%w: %s", provider.ErrOutOfStock, apiErr.message)
	}
	if apiErr.status >= 400 && apiErr.status < 500 && apiErr.status != http.StatusTooManyRequests {
		return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
	}
	return err
}
