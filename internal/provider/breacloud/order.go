package breacloud

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

// defaultGateway 下单支付方式：invoice = 前端「仅生成账单」，建单 + 待付账单，不扣款，即锁单。
const defaultGateway = "invoice"

var outOfStockPattern = regexp.MustCompile(`(?i)库存不足|售罄|已满|sold ?out|out of stock|stock`)

// orderPlan 一次下单的选择结果。
type orderPlan struct {
	raw      rawProduct
	pool     rawPool
	cycle    string // 站点周期名，如 monthly
	unit     int64  // 单价 + 初装费（微单位）
	qty      int
	template rawTemplate
}

type rawTemplate struct {
	ID           int    `json:"id"`
	TemplateName string `json:"template_name"`
	OSName       string `json:"os_name"`
}

// parseProductID 目录 ID 为 {product_id}-{pool_id}。
func parseProductID(id string) (productID, poolID int, err error) {
	left, right, ok := strings.Cut(strings.TrimSpace(id), "-")
	productID, err = strconv.Atoi(left)
	if err != nil || productID <= 0 {
		return 0, 0, fmt.Errorf("bad product id %q", id)
	}
	if ok {
		if poolID, err = strconv.Atoi(right); err != nil || poolID <= 0 {
			return 0, 0, fmt.Errorf("bad product id %q", id)
		}
	}
	return productID, poolID, nil
}

// siteCycle domain 周期 → 站点周期名。
func siteCycle(cycle domain.BillingCycle) string {
	for name, value := range cycles {
		if value == cycle {
			return name
		}
	}
	return ""
}

// plan 取实时商品与资源池，确认可下单，选定周期、价格与系统模板。
func (p *Provider) plan(ctx context.Context, env provider.Env, spec domain.OrderSpec) (orderPlan, error) {
	productID, poolID, err := parseProductID(spec.ProductID)
	if err != nil {
		return orderPlan{}, fmt.Errorf("%w: %v", provider.ErrOrderRejected, err)
	}
	products, err := p.loadProducts(ctx, env)
	if err != nil {
		return orderPlan{}, err
	}
	var plan orderPlan
	found := false
	for _, raw := range products {
		if raw.ID == productID {
			plan.raw, found = raw, true
			break
		}
	}
	if !found || !strings.EqualFold(cmp.Or(plan.raw.Status, "active"), "active") {
		return orderPlan{}, fmt.Errorf("%w: product %d is no longer listed", provider.ErrOutOfStock, productID)
	}
	if !periodic(plan.raw.BillingMode) {
		return orderPlan{}, fmt.Errorf("%w: product %d is billed %s (pay-as-you-go from balance), only periodic products can be ordered", provider.ErrOrderRejected, productID, plan.raw.BillingMode)
	}
	poolFound := false
	for _, pool := range plan.raw.Pools {
		if pool.PoolID == poolID && (pool.Enabled == nil || *pool.Enabled) {
			plan.pool, poolFound = pool, true
			break
		}
	}
	if !poolFound {
		return orderPlan{}, fmt.Errorf("%w: region %d is not offered for product %d", provider.ErrOutOfStock, poolID, productID)
	}
	if st := stock(plan.raw, plan.pool); !st.Status.Orderable() {
		return orderPlan{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, cmp.Or(st.Reason, "sold out"))
	}

	pricing := plan.pool.Pricing
	if len(pricing) == 0 {
		pricing = plan.raw.Pricing
	}
	want := siteCycle(cmp.Or(spec.Cycle, domain.CycleMonthly))
	for _, item := range pricing {
		if strings.EqualFold(item.Cycle, want) {
			plan.cycle, plan.unit = item.Cycle, item.Price+item.SetupFee
			break
		}
	}
	if plan.cycle == "" {
		if spec.Cycle != "" || len(pricing) == 0 {
			return orderPlan{}, fmt.Errorf("%w: cycle %s not offered for %s", provider.ErrOrderRejected, cmp.Or(spec.Cycle, domain.CycleMonthly), spec.ProductID)
		}
		plan.cycle, plan.unit = pricing[0].Cycle, pricing[0].Price+pricing[0].SetupFee
	}
	plan.qty = max(spec.Qty, 1)
	return plan, nil
}

func periodic(mode string) bool {
	mode = strings.ToLower(mode)
	return mode == "" || strings.Contains(mode, "periodic")
}

// pickTemplate 按 spec.OS 匹配模板（ID、模板名或系统名），未指定时优先 Debian 12，再 Debian / Ubuntu。
func pickTemplate(templates []rawTemplate, want string) (rawTemplate, bool) {
	if len(templates) == 0 {
		return rawTemplate{}, false
	}
	if want = strings.ToLower(strings.TrimSpace(want)); want != "" {
		for _, item := range templates {
			if strconv.Itoa(item.ID) == want || strings.EqualFold(item.TemplateName, want) || strings.EqualFold(item.OSName, want) {
				return item, true
			}
		}
		for _, item := range templates {
			if strings.Contains(strings.ToLower(item.OSName+" "+item.TemplateName), want) {
				return item, true
			}
		}
		return rawTemplate{}, false
	}
	for _, prefer := range []string{"debian-12", "debian", "ubuntu"} {
		for _, item := range templates {
			if strings.HasPrefix(strings.ToLower(item.TemplateName), prefer) {
				return item, true
			}
		}
	}
	return templates[0], true
}

func (p *Provider) loadTemplate(ctx context.Context, env provider.Env, plan *orderPlan, want string) error {
	var resp struct {
		Templates []rawTemplate `json:"os_templates"`
	}
	path := "/meta/os-templates?pool=" + strconv.Itoa(plan.pool.PoolID)
	if err := p.call(ctx, env, http.MethodGet, path, nil, &resp, sessionValue(env.Session, accessCookie) != ""); err != nil {
		return fmt.Errorf("os templates: %w", err)
	}
	template, ok := pickTemplate(resp.Templates, want)
	if !ok {
		return fmt.Errorf("%w: os %q not available in region %d", provider.ErrOrderRejected, want, plan.pool.PoolID)
	}
	plan.template = template
	return nil
}

// checkLimit GET /orders/product-limit/{id}：限购商品本账号已买满时不再提交（remaining = -1 表示不限）。
func (p *Provider) checkLimit(ctx context.Context, env provider.Env, plan orderPlan) error {
	var limit struct {
		Held      int `json:"held"`
		Max       int `json:"max_per_client"`
		Remaining int `json:"remaining"`
	}
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/orders/product-limit/%d", plan.raw.ID), nil, &limit, true); err != nil {
		return fmt.Errorf("product limit: %w", err)
	}
	if limit.Max > 0 && limit.Remaining >= 0 && limit.Remaining < plan.qty {
		// 单品限购只拒绝本商品订单，不标全局 ErrAccountAction，避免影响同账号购买其他商品。
		return fmt.Errorf("%w: per-account limit %d reached for product %d (held %d)", provider.ErrOrderRejected, limit.Max, plan.raw.ID, limit.Held)
	}
	return nil
}

// quote 本地算价（站点没有算价接口，前端同样是单价 × 数量），有优惠码时 POST /promotions/validate 取折扣。
func (p *Provider) quote(ctx context.Context, env provider.Env, plan orderPlan, coupon string) (domain.Quote, error) {
	subtotal := plan.unit * int64(plan.qty)
	quote := domain.Quote{Subtotal: p.money(subtotal), Discount: p.money(0), Total: p.money(subtotal), CouponValid: true}
	if coupon == "" {
		return quote, nil
	}
	var resp struct {
		Discount int64 `json:"discount"`
	}
	body := map[string]any{"code": coupon, "product_id": plan.raw.ID, "currency": p.currency, "subtotal": subtotal}
	if err := p.call(ctx, env, http.MethodPost, "/promotions/validate", body, &resp, true); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status != http.StatusForbidden && apiErr.status != http.StatusTooManyRequests &&
			((apiErr.status >= 400 && apiErr.status < 500) || apiErr.status == http.StatusOK) {
			quote.CouponValid = false
			quote.Message = cmp.Or(apiErr.message, apiErr.code)
			return quote, nil
		}
		return domain.Quote{}, fmt.Errorf("validate promo: %w", err)
	}
	discount := min(max(resp.Discount, 0), subtotal)
	quote.Discount, quote.Total = p.money(discount), p.money(subtotal-discount)
	quote.CouponValid = discount > 0
	if !quote.CouponValid {
		quote.Message = "promo code gives no discount"
	}
	return quote, nil
}

// Quote 实现 provider.Orderer。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	plan, err := p.plan(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return p.quote(ctx, env, plan, strings.TrimSpace(spec.Coupon))
}

// PlaceOrder 实现 provider.Orderer：校验库存 / 限购 / 优惠码后 POST /orders 建单。
// 默认 gateway=invoice 只生成待付账单（与前端「仅生成账单」一致），不调用 /invoices/{id}/pay，不扣余额。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	if sessionValue(env.Session, accessCookie) == "" && sessionValue(env.Session, refreshCookie) == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	plan, err := p.plan(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if err := p.checkLimit(ctx, env, plan); err != nil {
		return domain.OrderResult{}, err
	}
	if err := p.loadTemplate(ctx, env, &plan, spec.OS); err != nil {
		return domain.OrderResult{}, err
	}
	coupon := strings.TrimSpace(spec.Coupon)
	quote, err := p.quote(ctx, env, plan, coupon)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if coupon != "" && !quote.CouponValid {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, quote.Message)
	}
	timings.Lap("prepare")
	gateway := strings.TrimSpace(cmp.Or(spec.Gateway, env.Site.Config["gateway"], defaultGateway))
	summary := fmt.Sprintf("product=%s region=%s cycle=%s os=%s gateway=%s", plan.raw.Slug, plan.pool.Name, plan.cycle, plan.template.TemplateName, gateway)
	if spec.DryRun {
		return domain.OrderResult{Total: quote.Total, Message: "dry run: order not submitted; " + summary}, nil
	}

	item := map[string]any{
		"product_id":  plan.raw.ID,
		"cycle":       plan.cycle,
		"qty":         plan.qty,
		"extra_ips":   0,
		"config":      map[string]any{},
		"pool_id":     plan.pool.PoolID,
		"os_template": plan.template.TemplateName,
	}
	if hostname := strings.TrimSpace(spec.Hostname); hostname != "" {
		item["domain"] = hostname
	}
	if key := strings.TrimSpace(spec.SSHKey); key != "" {
		item["ssh_key"] = key
	} else {
		// 站点要求 root 密码或 SSH 公钥二选一；没给公钥时随机生成，开通后在面板「凭据」里查看或重置。
		encrypted, err := p.encrypt(ctx, env, randomPassword(16))
		if err != nil {
			return domain.OrderResult{}, fmt.Errorf("encrypt root password: %w", err)
		}
		item["root_password"] = encrypted
	}
	body := map[string]any{"currency": p.currency, "gateway": gateway, "items": []any{item}}
	if coupon != "" {
		body["promo_code"] = coupon
	}
	var resp struct {
		Order   map[string]json.RawMessage `json:"order"`
		Invoice map[string]json.RawMessage `json:"invoice"`
	}
	err = p.call(ctx, env, http.MethodPost, "/orders", body, &resp, true)
	timings.Lap("order")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("create order: %w; %s", classifyOrderErr(err), timings)
	}
	orderID, invoiceID := rawID(resp.Order["id"]), rawID(resp.Invoice["id"])
	if orderID == "" && invoiceID == "" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: create order returned no order or invoice", provider.ErrOrderRejected)
	}
	result := domain.OrderResult{OrderID: orderID, InvoiceID: invoiceID, Total: quote.Total, PayURL: p.baseURL + "/invoices"}
	if invoiceID != "" {
		result.PayURL = p.baseURL + "/invoices/" + invoiceID
	}
	result.Message = timings.Append(fmt.Sprintf("order #%s invoice #%s created (%s)", cmp.Or(orderID, "-"), cmp.Or(invoiceID, "-"), summary))
	env.Logger().Info("breacloud order placed", "product", spec.ProductID, "order_id", orderID, "invoice_id", invoiceID, "total", quote.Total.String(), "timings", timings.String())
	return result, nil
}

// rawID 数字或字符串 ID。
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
	if outOfStockPattern.MatchString(apiErr.code + " " + apiErr.message) {
		return fmt.Errorf("%w: %s", provider.ErrOutOfStock, apiErr.message)
	}
	if strings.Contains(strings.ToUpper(apiErr.code), "PROMO") {
		return fmt.Errorf("%w: %s", provider.ErrCouponInvalid, apiErr.message)
	}
	if apiErr.status >= 400 && apiErr.status < 500 && apiErr.status != http.StatusTooManyRequests {
		return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
	}
	return err
}

// randomPassword 生成满足站点强度要求（≥10 位、至少 3 类字符）的随机密码，四类字符各至少一个。
func randomPassword(length int) string {
	const (
		upper  = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lower  = "abcdefghijkmnpqrstuvwxyz"
		digits = "23456789"
		symbol = "!@#%^*-_=+"
	)
	pick := func(set string) byte {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		return set[n.Int64()]
	}
	out := []byte{pick(upper), pick(lower), pick(digits), pick(symbol)}
	for len(out) < length {
		out = append(out, pick(upper+lower+digits+symbol))
	}
	for i := len(out) - 1; i > 0; i-- {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		j := int(n.Int64())
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}
