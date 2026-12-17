package nnb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

// 锁单（与 /dashboard/create 前端一致，只做月付）：
//
//   - 配置：CPU / 内存 / 硬盘 / 带宽默认取节点下限（前端默认值 clamp(limits, 1C/1G/10G/100M)），主网卡取第一张带流量包的，
//     流量取起步量，模板按 spec.OS 匹配（默认第一个，通常是 Debian），不加 CMCC NAT 第二网卡（要实名）。
//     spec.Options 可覆盖 cpu / memory_gb / disk_gb / bandwidth_mbps / traffic_gb / auto_renew。
//   - 只支持 SSH 公钥登录：用 spec.SSHKey，没有就用账号在站点保存的公钥；都没有拒绝下单。
//   - 优惠码：GET /user/coupons/check?code&node_id&billing_mode 校验（不存在返回 400），通过后作为 coupon_code 提交。
//   - 余额够：POST /user/services 直接开通（扣余额）；余额不够：POST /user/services/checkout（同一请求体 + method、use_balance），
//     返回 checkout_url 付款页，付款后开通。两个请求都要 Turnstile（X-Captcha-Token）。
//   - 价格（1/10000 元）：月价 = base + 超出下限部分 × 单价 + 主网卡月费 + 超出起步的流量费；
//     n 个月 = floor(月价 × n × (100 - 折扣) / 100)；优惠码按百分比或固定金额再减。

var _ provider.Orderer = (*Provider)(nil)

type template struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Group  string `json:"group"`
	OSType string `json:"os_type"`
}

type coupon struct {
	Code         string          `json:"code"`
	DiscountType string          `json:"discount_type"`
	Value        json.RawMessage `json:"value"`
}

// discount 与前端一致：percent 按百分比向下取整，否则为固定金额（raw），都不超过应付。
func (c coupon) discount(amount int64) int64 {
	if amount <= 0 {
		return 0
	}
	if c.DiscountType == "percent" {
		var pct float64
		if json.Unmarshal(c.Value, &pct) != nil {
			var text string
			if json.Unmarshal(c.Value, &text) == nil {
				pct, _ = strconv.ParseFloat(text, 64)
			}
		}
		return int64(math.Floor(float64(amount) * math.Min(pct, 100) / 100))
	}
	var fixed money
	if json.Unmarshal(c.Value, &fixed) != nil {
		var raw int64
		_ = json.Unmarshal(c.Value, &raw)
		fixed.Raw = raw
	}
	return min(fixed.Raw, amount)
}

// orderPlan 一次下单的完整配置与价格。
type orderPlan struct {
	node     node
	months   int
	body     map[string]any
	subtotal int64 // 折扣后、优惠码前（raw）
	discount int64 // 优惠码减免（raw）
	summary  string
}

func (o orderPlan) total() int64 { return max(o.subtotal-o.discount, 0) }

func (p *Provider) loadNode(ctx context.Context, env provider.Env, id string) (node, error) {
	var resp struct {
		Items []node `json:"items"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/nodes", nil, &resp, ""); err != nil {
		return node{}, fmt.Errorf("nodes: %w", err)
	}
	for _, item := range resp.Items {
		if strconv.Itoa(item.ID) == id {
			return item, nil
		}
	}
	return node{}, fmt.Errorf("%w: node %s not found", provider.ErrOutOfStock, id)
}

func monthsFor(cycle domain.BillingCycle) (int, bool) {
	if cycle == "" {
		return 1, true
	}
	for _, period := range periods {
		if period.cycle == cycle {
			return period.months, true
		}
	}
	return 0, false
}

func clamp(value float64, lim limit) float64 {
	return math.Min(lim.Max, math.Max(lim.Min, value))
}

// optionNumber spec.Options 里的数值覆盖（无或非法时用默认值），夹在节点上下限内。
func optionNumber(options map[string]string, key string, fallback float64, lim limit) float64 {
	if raw, ok := options[key]; ok {
		if value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
			return clamp(value, lim)
		}
	}
	return clamp(fallback, lim)
}

// trafficGB 流量按 step 对齐并夹在起步与上限之间（与前端一致）。
func trafficGB(t *traffic, want int) int {
	step := max(t.StepGB, 1)
	steps := int(math.Round(float64(want-t.MinGB) / float64(step)))
	maxSteps := (t.MaxGB - t.MinGB) / step
	return t.MinGB + min(max(steps, 0), max(maxSteps, 0))*step
}

// trafficCost 超出起步的流量费，按用量所在档位打折。
func trafficCost(t *traffic, gb int) int64 {
	if t == nil {
		return 0
	}
	cost := int64(max(gb-t.MinGB, 0)/max(t.StepGB, 1)) * t.Price.Raw
	discount := 0.0
	for _, tier := range t.Tiers {
		if gb <= tier.UpToGB {
			discount = tier.Discount
			break
		}
	}
	if discount = math.Min(discount, 100); discount > 0 {
		return int64(math.Floor(float64(cost) * (100 - discount) / 100))
	}
	return cost
}

func pickTemplate(items []template, want string) (template, bool) {
	if len(items) == 0 {
		return template{}, false
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if want != "" {
		for _, item := range items {
			if strconv.Itoa(item.ID) == want || strings.EqualFold(item.Name, want) {
				return item, true
			}
		}
		for _, item := range items {
			if strings.Contains(strings.ToLower(item.Name), want) || strings.Contains(strings.ToLower(item.Group), want) {
				return item, true
			}
		}
	}
	for _, item := range items {
		if strings.Contains(strings.ToLower(item.Name), "debian") {
			return item, true
		}
	}
	return items[0], true
}

// sshKeys spec.SSHKey 优先，否则用账号在站点保存的公钥（换行分隔）。
func (p *Provider) sshKeys(ctx context.Context, env provider.Env, spec domain.OrderSpec) (string, error) {
	if key := strings.TrimSpace(spec.SSHKey); key != "" {
		return key, nil
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/user/ssh-keys", nil, &resp, ""); err != nil {
		if isUnauthorized(err) {
			return "", provider.ErrSessionExpired
		}
		return "", fmt.Errorf("ssh keys: %w", err)
	}
	var keys []string
	for _, item := range resp.Items {
		for _, field := range []string{"public_key", "key", "content"} {
			value, _ := item[field].(string)
			if value = strings.TrimSpace(value); strings.HasPrefix(value, "ssh-") || strings.HasPrefix(value, "ecdsa-") {
				keys = append(keys, value)
				break
			}
		}
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("%w: nnb only allows SSH key login; set an SSH public key in the account defaults or on the site", provider.ErrOrderRejected)
	}
	return strings.Join(keys, "\n"), nil
}

// plan 拉节点、模板、公钥（与优惠码），组出请求体并算价。
func (p *Provider) plan(ctx context.Context, env provider.Env, spec domain.OrderSpec) (orderPlan, error) {
	if sessionValue(env.Session, jwtCookieName) == "" {
		return orderPlan{}, provider.ErrSessionExpired
	}
	item, err := p.loadNode(ctx, env, spec.ProductID)
	if err != nil {
		return orderPlan{}, err
	}
	if stock := stock(item); stock.Status != domain.StockIn {
		return orderPlan{}, fmt.Errorf("%w: node %d %s", provider.ErrOutOfStock, item.ID, stock.Reason)
	}
	months, ok := monthsFor(spec.Cycle)
	if !ok {
		return orderPlan{}, fmt.Errorf("%w: cycle %s not offered (monthly/quarterly/semiannually/annually)", provider.ErrOrderRejected, spec.Cycle)
	}
	var templates struct {
		Items         []template `json:"items"`
		Provisionable *bool      `json:"provisionable"`
	}
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/nodes/%d/templates", item.ID), nil, &templates, ""); err != nil {
		if isUnauthorized(err) {
			return orderPlan{}, provider.ErrSessionExpired
		}
		return orderPlan{}, fmt.Errorf("templates: %w", err)
	}
	if templates.Provisionable != nil && !*templates.Provisionable {
		return orderPlan{}, fmt.Errorf("%w: node %d not provisionable", provider.ErrOutOfStock, item.ID)
	}
	tmpl, ok := pickTemplate(templates.Items, spec.OS)
	if !ok {
		return orderPlan{}, fmt.Errorf("%w: node %d has no OS templates", provider.ErrOrderRejected, item.ID)
	}
	keys, err := p.sshKeys(ctx, env, spec)
	if err != nil {
		return orderPlan{}, err
	}

	lim := item.Limits
	cpu := optionNumber(spec.Options, "cpu", 1, lim.CPU)
	memory := optionNumber(spec.Options, "memory_gb", 1, lim.MemoryGB)
	disk := optionNumber(spec.Options, "disk_gb", 10, lim.DiskGB)
	bandwidth := optionNumber(spec.Options, "bandwidth_mbps", 100, lim.Bandwidth)
	prices := item.MonthlyPrices
	monthly := prices.Base.Raw +
		int64(cpu-lim.CPU.Min)*prices.CPU.Raw +
		int64(math.Floor(math.Round((memory-lim.MemoryGB.Min)*100)*float64(prices.MemoryGB.Raw)/100)) +
		int64(disk-lim.DiskGB.Min)*prices.DiskGB.Raw +
		int64(bandwidth-lim.Bandwidth.Min)*prices.Bandwidth.Raw

	body := map[string]any{
		"billing_mode":   "monthly",
		"node_id":        item.ID,
		"months":         months,
		"auto_renew":     strings.EqualFold(spec.Options["auto_renew"], "true") || spec.Options["auto_renew"] == "1",
		"cpu":            cpu,
		"memory_gb":      memory,
		"disk_gb":        disk,
		"bandwidth_mbps": bandwidth,
		"template_id":    tmpl.ID,
		"ssh_keys":       keys,
		"regional_codes": []string{},
	}
	if name := strings.TrimSpace(spec.Hostname); name != "" {
		body["name"] = name
	}
	nicLabel := ""
	if nic := firstTrafficNIC(item.PrimaryNICs); nic != nil {
		body["primary_nic"] = nic.ID
		nicLabel = nic.Label
		monthly += nic.MonthlyPrice.Raw
		gb := nic.Traffic.MinGB
		if raw, ok := spec.Options["traffic_gb"]; ok {
			if want, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				gb = trafficGB(nic.Traffic, want)
			}
		}
		body["traffic_gb"] = gb
		monthly += trafficCost(nic.Traffic, gb)
	} else {
		return orderPlan{}, fmt.Errorf("%w: node %d has no primary NIC with a monthly traffic package", provider.ErrOrderRejected, item.ID)
	}
	out := orderPlan{
		node:     item,
		months:   months,
		body:     body,
		subtotal: periodRaw(monthly, months, item.Discounts),
		summary: fmt.Sprintf("node %d %s · %s · %d 个月 · %sC/%sG/%sG/%sM · %s · %s", item.ID, item.Name, nicLabel, months,
			formatNumber(cpu), formatNumber(memory), formatNumber(disk), formatNumber(bandwidth), tmpl.Name, trafficLabel(body["traffic_gb"])),
	}
	if code := strings.TrimSpace(spec.Coupon); code != "" {
		var c coupon
		query := url.Values{"code": {code}, "node_id": {strconv.Itoa(item.ID)}, "billing_mode": {"monthly"}}
		if err := p.call(ctx, env, http.MethodGet, "/user/coupons/check?"+query.Encode(), nil, &c, ""); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.status >= 400 && apiErr.status < 500 && !isUnauthorized(err) {
				return out, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, code, apiErr.message)
			}
			if isUnauthorized(err) {
				return out, provider.ErrSessionExpired
			}
			return out, fmt.Errorf("coupon check: %w", err)
		}
		body["coupon_code"] = cmp.Or(c.Code, code)
		out.discount = c.discount(out.subtotal)
	}
	return out, nil
}

func trafficLabel(value any) string {
	if gb, ok := value.(int); ok {
		return fmt.Sprintf("%d GB 流量", gb)
	}
	return ""
}

// firstTrafficNIC 月付时前端只列带流量包的主网卡，默认选第一张。
func firstTrafficNIC(nics []nic) *nic {
	for i := range nics {
		if nics[i].Traffic != nil {
			return &nics[i]
		}
	}
	return nil
}

func (o orderPlan) quote(coupon string, qty int) domain.Quote {
	n := int64(max(qty, 1))
	quote := domain.Quote{
		Subtotal:    cny(o.subtotal * n),
		Discount:    cny(o.discount * n),
		Total:       cny(o.total() * n),
		CouponValid: coupon == "" || o.discount > 0,
	}
	if coupon != "" && o.discount == 0 {
		quote.Message = "coupon accepted but gives no discount on this config"
	}
	return quote
}

// Quote 实现 provider.Orderer：本地按前端算法算价，优惠码经站点校验。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	plan, err := p.plan(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return plan.quote(strings.TrimSpace(spec.Coupon), spec.Qty), nil
}

// PlaceOrder 实现 provider.Orderer：dry_run 在求解验证码、提交之前停下。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	plan, err := p.plan(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	coupon := strings.TrimSpace(spec.Coupon)
	if coupon != "" && plan.discount <= 0 {
		return domain.OrderResult{Total: cny(plan.total() * int64(max(spec.Qty, 1)))}, fmt.Errorf("%w: %s: no discount applied", provider.ErrCouponInvalid, coupon)
	}
	w, err := p.wallet(ctx, env)
	if err != nil {
		return domain.OrderResult{}, err
	}
	qty := max(spec.Qty, 1)
	total := plan.total()
	useCheckout := w.Balance.Raw < total
	method := pickMethod(w, spec.Gateway)
	mode := "balance"
	if useCheckout {
		mode = "checkout via " + cmp.Or(method, "default")
	}
	if spec.DryRun {
		return domain.OrderResult{Total: cny(total * int64(qty)), Message: fmt.Sprintf("dry run: stopped before submit (%s); %s", mode, plan.summary)}, nil
	}
	remaining := w.Balance.Raw
	var out domain.OrderResult
	placed := 0
	anyCheckout := false
	for i := range qty {
		stepCheckout := remaining < total
		result, err := p.submit(ctx, env, plan, stepCheckout, method)
		if err != nil {
			if i == 0 {
				return domain.OrderResult{}, err
			}
			out.Total = cny(total * int64(placed))
			return out, fmt.Errorf("order %d/%d: %w", i+1, qty, err)
		}
		placed++
		if stepCheckout {
			anyCheckout = true
			remaining = 0
		} else {
			remaining -= total
		}
		out.OrderID = joinID(out.OrderID, result.OrderID)
		out.PayURL = cmp.Or(out.PayURL, result.PayURL)
	}
	out.Total = cny(total * int64(qty))
	if anyCheckout {
		out.Message = "checkout created, pay on " + out.PayURL + "; " + plan.summary
	} else {
		out.Message, out.Paid = "service created from balance; "+plan.summary, true
	}
	return out, nil
}

func (p *Provider) submit(ctx context.Context, env provider.Env, plan orderPlan, useCheckout bool, method string) (domain.OrderResult, error) {
	pageURL := fmt.Sprintf("%s/dashboard/create?node=%d", p.baseURL, plan.node.ID)
	token, err := p.solveCaptcha(ctx, env, pageURL, fmt.Sprintf("%s 下单 %s", env.Site.Name, plan.node.Name))
	if err != nil {
		return domain.OrderResult{}, err
	}
	body := map[string]any{}
	for key, value := range plan.body {
		body[key] = value
	}
	var resp struct {
		ID          json.Number `json:"id"`
		OrderNo     string      `json:"order_no"`
		CheckoutURL string      `json:"checkout_url"`
	}
	path := "/user/services"
	if useCheckout {
		path = "/user/services/checkout"
		body["use_balance"] = true
		if method != "" {
			body["method"] = method
		}
	}
	if err := p.call(ctx, env, http.MethodPost, path, body, &resp, token); err != nil {
		return domain.OrderResult{}, classifyOrderErr(err)
	}
	if useCheckout {
		if resp.CheckoutURL == "" {
			return domain.OrderResult{}, errors.New("checkout response has no checkout_url")
		}
		return domain.OrderResult{OrderID: resp.OrderNo, PayURL: resp.CheckoutURL}, nil
	}
	id := resp.ID.String()
	return domain.OrderResult{OrderID: id, PayURL: p.baseURL + "/dashboard/services/" + id}, nil
}

// pickMethod 付款方式：spec.Gateway 按 id 或名称匹配（aggpay = 在线支付，epay = USDT），默认第一个。
func pickMethod(w wallet, gateway string) string {
	gateway = strings.TrimSpace(gateway)
	for _, method := range w.TopupMethods {
		if gateway != "" && (strings.EqualFold(method.ID, gateway) || strings.EqualFold(method.Label, gateway)) {
			return method.ID
		}
	}
	if len(w.TopupMethods) > 0 {
		return w.TopupMethods[0].ID
	}
	return ""
}

func classifyOrderErr(err error) error {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return err
	}
	lower := strings.ToLower(apiErr.message)
	switch {
	case isUnauthorized(err):
		return provider.ErrSessionExpired
	case isCaptchaError(err):
		return fmt.Errorf("order captcha rejected: %w", err)
	case strings.Contains(lower, "stock") || strings.Contains(lower, "库存") || strings.Contains(lower, "售罄") || strings.Contains(lower, "无货") || strings.Contains(lower, "缺货") || strings.Contains(lower, "sold out") || strings.Contains(lower, "not orderable") || strings.Contains(lower, "capacity"):
		return fmt.Errorf("%w: %s", provider.ErrOutOfStock, apiErr.message)
	case strings.Contains(lower, "coupon") || strings.Contains(lower, "优惠"):
		return fmt.Errorf("%w: %s", provider.ErrCouponInvalid, apiErr.message)
	case apiErr.status >= 400 && apiErr.status < 500 && apiErr.status != http.StatusTooManyRequests:
		return fmt.Errorf("%w: %s", provider.ErrOrderRejected, apiErr.message)
	}
	return err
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
