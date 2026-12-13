package netcup

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

var _ provider.Orderer = (*Provider)(nil)

// 下单（只做到干跑）：
//
//   - 商品号：商店页条目 id 是内容系统页面 ID，不能加购；读商品详情页（条目 fullUrl）的 __NUXT_DATA__，
//     按条目名（"VPS 1000 G12.5 iv 12M NUE"）找商店商品对象的 id（如 6276）。
//   - 加购物车：POST /api/shop/cart?locale=en {item:{productId,type:"product",amount:1},locale:"en"}，
//     返回购物车条目（itemIds），并下发 cartId Cookie；随后 POST /api/shop/order/cart/<cartId>/item/<itemId>/detail
//     {serverNetwork:{ipv4:1,ipv6:1},type:"serverNetwork"} 选 IPv4 + IPv6（与页面默认一致，月费 +0.50 EUR 净价）。
//   - 优惠码：POST /api/shop/cart {item:{type:"voucher",voucherCode,amount:1}}，无效时 400 "The voucher code is not valid."。
//   - 算价：GET /api/shop/order/cart/<cartId>/item?locale=en，首期 = (netPrice + 网络选项价) × billing_period + 开通费（净价，
//     不含增值税；美国等非欧盟账单地址为 0%）。
//
// 真实下单不支持：netcup 没有独立注册，账号只是结算流程里的「预账户」（存在会话 Cookie token 里，邮箱验证码
// 只在当次会话有效）；客户号与 CCP 登录要等第一笔订单人工审核后才生成，结算页登录走 customercontrolpanel.de SSO。
// 因此无法用托管账号密码自动登录，也就无法自动提交订单（且 netcup 对新客户订单会人工风控 / 要求身份证明）。

const (
	cartAPI       = "/api/shop/cart?locale=en"
	cartItemsAPI  = "/api/shop/order/cart/%s/item?locale=en"
	cartDetailAPI = "/api/shop/order/cart/%s/item/%d/detail"
)

// shopResponse netcup 商店 API 的统一包装；Nuxt 代理出错时外面再包一层 {error,statusCode,data:{...}}。
type shopResponse struct {
	Success bool            `json:"success"`
	Errors  []shopError     `json:"errors"`
	Result  json.RawMessage `json:"result"`
	Data    *struct {
		Errors []shopError `json:"errors"`
	} `json:"data"`
	Message string `json:"message"`
}

type shopError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r shopResponse) errorText() string {
	errs := r.Errors
	if r.Data != nil {
		errs = append(errs, r.Data.Errors...)
	}
	var parts []string
	for _, e := range errs {
		parts = append(parts, cmp.Or(e.Message, e.Code))
	}
	if len(parts) == 0 && r.Message != "" {
		parts = append(parts, r.Message)
	}
	return strings.Join(parts, "; ")
}

// cartEntry 购物车条目（加购与读购物车返回同一结构）。
type cartEntry struct {
	Amount  int     `json:"amount"`
	ItemIDs []int64 `json:"itemIds"`
	Product *struct {
		ID                      int64   `json:"id"`
		Title                   string  `json:"title"`
		NetPrice                float64 `json:"netPrice"`
		NetSetupCosts           float64 `json:"netSetup_costs"`
		BillingPeriod           int     `json:"billing_period"`
		AvailableToOrder        bool    `json:"availableToOrder"`
		NetworkingConfiguration []struct {
			Option string  `json:"option"`
			Price  float64 `json:"price"`
		} `json:"networkingConfiguration"`
	} `json:"product"`
	Details []struct {
		Type          string         `json:"type"`
		ServerNetwork map[string]int `json:"serverNetwork"`
	} `json:"details"`
	Voucher *struct {
		Code string `json:"code"`
	} `json:"voucher"`
}

// Quote 实现 provider.Orderer：在新的匿名购物车里加入商品（与优惠码）并算首期金额。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	quote, _, err := p.prepareCart(ctx, env, spec)
	return quote, err
}

// PlaceOrder 实现 provider.Orderer：只支持干跑（见文件头说明）。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	if !spec.DryRun {
		return domain.OrderResult{}, fmt.Errorf("%w: netcup checkout needs an existing customer account (customer number + CCP login, created only after a first manual order); place the order manually", provider.ErrNotSupported)
	}
	timings := provider.NewTimings()
	quote, productID, err := p.prepareCart(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if spec.Coupon != "" && !quote.CouponValid {
		return domain.OrderResult{}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, quote.Message)
	}
	timings.Lap("cart")
	message := fmt.Sprintf("dry run: cart ready, netcup product %d, %s; %s", productID, quote.Message, timings)
	return domain.OrderResult{Total: quote.Total, Message: message}, nil
}

// prepareCart 找到目录商品对应周期的 netcup 商品号，放进新购物车并算价。
func (p *Provider) prepareCart(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, int64, error) {
	product, err := p.findProduct(ctx, env, spec.ProductID)
	if err != nil {
		return domain.Quote{}, 0, err
	}
	price, err := pickPrice(product, spec.Cycle)
	if err != nil {
		return domain.Quote{}, 0, err
	}
	productID, err := p.shopProductID(ctx, env, product, price.Cycle)
	if err != nil {
		return domain.Quote{}, 0, err
	}
	if spec.Qty > 1 {
		return domain.Quote{}, 0, fmt.Errorf("%w: one server per order", provider.ErrOrderRejected)
	}
	if env.Session != nil {
		env.Session.DropCookie("cartId") // 每次从空购物车开始，避免干跑残留的条目被算进去
		defer env.Session.DropCookie("cartId")
	}
	entries, err := p.cartPost(ctx, env, map[string]any{"item": map[string]any{"productId": productID, "type": "product", "amount": 1}, "locale": "en"})
	if err != nil {
		return domain.Quote{}, 0, fmt.Errorf("add to cart: %w", classifyShopErr(err))
	}
	cartID := p.cartID(env)
	if cartID == "" {
		return domain.Quote{}, 0, fmt.Errorf("add to cart: no cartId cookie")
	}
	entry := findEntry(entries, productID)
	if entry == nil || len(entry.ItemIDs) == 0 {
		return domain.Quote{}, 0, fmt.Errorf("add to cart: product %d not in cart", productID)
	}
	if entry.Product != nil && !entry.Product.AvailableToOrder {
		return domain.Quote{}, 0, provider.ErrOutOfStock
	}
	detail := map[string]any{"serverNetwork": map[string]int{"ipv4": 1, "ipv6": 1}, "type": "serverNetwork"}
	if _, err := p.shopCall(ctx, env, http.MethodPost, fmt.Sprintf(cartDetailAPI, cartID, entry.ItemIDs[0]), detail); err != nil {
		return domain.Quote{}, 0, fmt.Errorf("cart network option: %w", err)
	}

	quote := domain.Quote{}
	voucherNote := ""
	if spec.Coupon != "" {
		_, err := p.cartPost(ctx, env, map[string]any{"item": map[string]any{"type": "voucher", "voucherCode": spec.Coupon, "amount": 1}, "locale": "en"})
		var rejected *shopRejection
		switch {
		case err == nil:
			quote.CouponValid = true
			voucherNote = ", voucher accepted (discount applied on the invoice)"
		case errors.As(err, &rejected):
			quote.Message = rejected.message
		default:
			return domain.Quote{}, 0, fmt.Errorf("redeem voucher: %w", err)
		}
	}
	raw, err := p.shopCall(ctx, env, http.MethodGet, fmt.Sprintf(cartItemsAPI, cartID), nil)
	if err != nil {
		return domain.Quote{}, 0, fmt.Errorf("read cart: %w", err)
	}
	var items []cartEntry
	if err := json.Unmarshal(raw, &items); err != nil {
		return domain.Quote{}, 0, fmt.Errorf("read cart: %w", err)
	}
	total, months, err := firstInvoice(findEntry(items, productID))
	if err != nil {
		return domain.Quote{}, 0, err
	}
	quote.Subtotal = domain.Money{Cents: total, Currency: defaultCurrency}
	quote.Discount = domain.Money{Currency: defaultCurrency}
	quote.Total = quote.Subtotal
	if quote.Message == "" {
		quote.Message = fmt.Sprintf("first invoice %d months, net excl. VAT%s", months, voucherNote)
	}
	return quote, productID, nil
}

// findProduct 重新抓目录找商品（库存与各周期商品号以最新页面为准）。
func (p *Provider) findProduct(ctx context.Context, env provider.Env, productID string) (domain.Product, error) {
	catalog, err := p.Catalog(ctx, env)
	if err != nil {
		return domain.Product{}, err
	}
	for _, product := range catalog.Products {
		if product.ID == productID {
			if product.Stock.Status != domain.StockIn {
				return domain.Product{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, cmp.Or(product.Stock.Reason, string(product.Stock.Status)))
			}
			return product, nil
		}
	}
	return domain.Product{}, fmt.Errorf("%w: product %s not in catalog", provider.ErrOrderRejected, productID)
}

// shopProductID 商店页条目的 id 是内容系统（Strapi）页面 ID，购物车要的是商店商品号：读商品详情页的 __NUXT_DATA__，
// 按条目名（"VPS 1000 G12.5 iv 12M NUE"）找带 netPrice 的商品对象取其 id。
func (p *Provider) shopProductID(ctx context.Context, env provider.Env, product domain.Product, cycle domain.BillingCycle) (int64, error) {
	months := cycleMonths(cycle)
	i := strings.LastIndex(product.Name, " ")
	if months == 0 || i <= 0 {
		return 0, fmt.Errorf("netcup: cannot derive variant name from %q / %s", product.Name, cycle)
	}
	title := fmt.Sprintf("%s %dM %s", product.Name[:i], months, product.Name[i+1:])
	pageURL, _, _ := strings.Cut(product.URL, "#")
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return 0, fmt.Errorf("product page: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("product page: %w", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL})
	}
	root, err := extractNuxtData(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("product page: %w", err)
	}
	id, found := findShopProduct(root, title)
	if !found {
		return 0, fmt.Errorf("%w: variant %q not on %s", provider.ErrOrderRejected, title, pageURL)
	}
	return id, nil
}

// findShopProduct 深度遍历找 title 匹配、带 netPrice 的商店商品对象。
func findShopProduct(node any, title string) (int64, bool) {
	return findShopProductDepth(node, title, 0)
}

func findShopProductDepth(node any, title string, depth int) (int64, bool) {
	if depth > 64 {
		return 0, false
	}
	switch value := node.(type) {
	case map[string]any:
		if name, _ := value["title"].(string); strings.EqualFold(strings.TrimSpace(name), title) {
			if _, priced := value["netPrice"]; priced {
				if id, ok := value["id"].(float64); ok && id > 0 {
					return int64(id), true
				}
			}
		}
		for _, child := range value {
			if id, ok := findShopProductDepth(child, title, depth+1); ok {
				return id, true
			}
		}
	case []any:
		for _, child := range value {
			if id, ok := findShopProductDepth(child, title, depth+1); ok {
				return id, true
			}
		}
	}
	return 0, false
}

func classifyShopErr(err error) error {
	var rej *shopRejection
	if !errors.As(err, &rej) {
		return err
	}
	lower := strings.ToLower(rej.message)
	if strings.Contains(lower, "out of stock") || strings.Contains(lower, "sold out") || strings.Contains(lower, "not available") || strings.Contains(lower, "unavailable") {
		return fmt.Errorf("%w: %s", provider.ErrOutOfStock, rej.message)
	}
	return fmt.Errorf("%w: %s", provider.ErrOrderRejected, rej.message)
}

func cycleMonths(cycle domain.BillingCycle) int {
	for _, months := range []int{1, 3, 6, 12, 24, 36} {
		if termCycle(months) == cycle {
			return months
		}
	}
	return 0
}

// pickPrice 选周期；未指定时取页面上第一个（合约期最短）。
func pickPrice(product domain.Product, cycle domain.BillingCycle) (domain.Price, error) {
	var offered []string
	for _, price := range product.Prices {
		if cycle == "" || price.Cycle == cycle {
			return price, nil
		}
		offered = append(offered, string(price.Cycle))
	}
	return domain.Price{}, fmt.Errorf("%w: cycle %s not offered (have %s)", provider.ErrOrderRejected, cycle, strings.Join(offered, ", "))
}

func findEntry(entries []cartEntry, productID int64) *cartEntry {
	for i := range entries {
		if entries[i].Product != nil && entries[i].Product.ID == productID {
			return &entries[i]
		}
	}
	return nil
}

// firstInvoice 首期净额（分）= (netPrice + 所选网络选项价) × 计费月数 + 开通费。
func firstInvoice(entry *cartEntry) (int64, int, error) {
	if entry == nil || entry.Product == nil {
		return 0, 0, fmt.Errorf("read cart: product missing")
	}
	monthly := entry.Product.NetPrice
	option := ""
	for _, detail := range entry.Details {
		if detail.Type == "serverNetwork" {
			switch {
			case detail.ServerNetwork["ipv4"] > 0:
				option = "ipv4_ipv6"
			case detail.ServerNetwork["ipv6"] > 0:
				option = "ipv6_only"
			}
		}
	}
	for _, network := range entry.Product.NetworkingConfiguration {
		if network.Option == option {
			monthly += network.Price
		}
	}
	months := max(entry.Product.BillingPeriod, 1)
	amount := max(entry.Amount, 1)
	cents := int64(math.Round(monthly*100))*int64(months)*int64(amount) + int64(math.Round(entry.Product.NetSetupCosts*100))
	return cents, months, nil
}

func (p *Provider) cartID(env provider.Env) string {
	if env.Session == nil {
		return ""
	}
	return env.Session.Cookie("cartId")
}

// cartPost 加购（商品或优惠码），返回购物车条目。
func (p *Provider) cartPost(ctx context.Context, env provider.Env, payload any) ([]cartEntry, error) {
	raw, err := p.shopCall(ctx, env, http.MethodPost, cartAPI, payload)
	if err != nil {
		return nil, err
	}
	var entries []cartEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("decode cart: %w (%s)", err, snippet(raw))
	}
	return entries, nil
}

// shopRejection 商店 API 明确拒绝（4xx + errors）。
type shopRejection struct {
	status  int
	message string
}

func (e *shopRejection) Error() string { return fmt.Sprintf("http %d: %s", e.status, e.message) }

// shopCall 调用商店 API；成功时返回 result（加购接口直接返回数组，不带包装）。
func (p *Provider) shopCall(ctx context.Context, env provider.Env, method, path string, payload any) (json.RawMessage, error) {
	req := &fetch.Request{Method: method, URL: p.baseURL + path, Header: http.Header{"Accept": {"application/json"}}}
	if payload != nil {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req.JSON = body
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, err
	}
	body := resp.Body
	if resp.StatusCode >= http.StatusBadRequest {
		var wrapped shopResponse
		if json.Unmarshal(body, &wrapped) == nil && wrapped.errorText() != "" && resp.StatusCode < http.StatusInternalServerError {
			return nil, &shopRejection{status: resp.StatusCode, message: wrapped.errorText()}
		}
		return nil, fmt.Errorf("http %d at %s: %s", resp.StatusCode, path, snippet(body))
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		return json.RawMessage(trimmed), nil
	}
	var wrapped shopResponse
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("decode %s: %w (%s)", path, err, snippet(body))
	}
	if !wrapped.Success && wrapped.errorText() != "" {
		return nil, &shopRejection{status: resp.StatusCode, message: wrapped.errorText()}
	}
	return wrapped.Result, nil
}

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
