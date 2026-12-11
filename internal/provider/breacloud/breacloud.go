// Package breacloud 适配 BreaCloud 破云（brea.cloud）：自研 Vue 单页面板，商品目录走公开 JSON 接口，不需要登录。
//
//   - 商品：GET /api/v1/products?currency=HKD → data.products[]。每个商品带 pricing[]（cycle + 微单位价格，
//     14000000 = 14.00）、stock_limited / stock_count（限量库存）与 pve_pools[]（可开通的地区资源池，
//     available=false 时前端显示「该地区已满」）。
//   - 同一商品可在多个资源池开通，库存与价格都按池区分（pve_pools[].pricing 覆盖商品级 pricing），
//     所以按「商品 × 资源池」各出一个条目，ID 为 {product_id}-{pool_id}。
//   - 币种：/api/v1/meta/currencies 列出可选币种（目前只有 HKD）。
//   - 购买页：/products?mode=periodic|hourly&region={pool_id}&product={slug}（SPA 路由）。
//   - 登录与下单见 auth.go / order.go：Bearer token 登录（无验证码），下单 POST /api/v1/orders，
//     默认支付方式 invoice 只生成待付账单（锁单），不扣余额。
package breacloud

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "breacloud"

const (
	defaultBaseURL  = "https://brea.cloud"
	defaultCurrency = "HKD"
	// microPerCent 接口价格为微单位（1 元 = 1e6），换成分要除以 1e4。
	microPerCent = 10000
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "BreaCloud 破云",
		Description:     "brea.cloud（自研面板）：公开 /api/v1/products 监控各地区资源池库存与各周期价格",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Coupon: true, SessionCheck: true, Login: true},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: "groups", Label: "只看这些商品组", Type: provider.FieldList, Placeholder: "特惠主机", Help: "商品组名称（group_name）或组 ID，留空表示全部"},
			{Key: "currency", Label: "币种", Type: provider.FieldText, Default: defaultCurrency, Help: "接口 currency 参数，可选值见 /api/v1/meta/currencies"},
			{Key: "gateway", Label: "下单支付方式", Type: provider.FieldText, Default: defaultGateway, Help: "invoice 只生成待付账单（推荐）；也可填 alipay_page / usdt / stripe，同样只建单不付款。账号默认支付方式优先"},
		},
	}
}

// Provider BreaCloud 实现。
type Provider struct {
	baseURL  string
	currency string
	groups   map[string]bool
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	groups := map[string]bool{}
	for _, group := range provider.SplitList(site.Config["groups"]) {
		groups[strings.ToLower(group)] = true
	}
	return &Provider{
		baseURL:  cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL),
		currency: strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config["currency"]), defaultCurrency)),
		groups:   groups,
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

type rawProduct struct {
	ID           int          `json:"id"`
	GID          *int         `json:"gid"`
	GroupName    string       `json:"group_name"`
	Name         string       `json:"name"`
	Slug         string       `json:"slug"`
	Description  string       `json:"description"`
	Status       string       `json:"status"`
	ProductType  string       `json:"product_type"`
	BillingMode  string       `json:"billing_mode"`
	StockLimited bool         `json:"stock_limited"`
	StockCount   int          `json:"stock_count"`
	MaxPerClient int          `json:"max_per_client"`
	CPUCores     int          `json:"cpu_cores"`
	MemoryMB     int          `json:"memory_mb"`
	DiskGB       int          `json:"disk_gb"`
	Bandwidth    int          `json:"bandwidth_mbps"`
	TrafficGB    int          `json:"traffic_quota_gb"`
	TrafficUnltd bool         `json:"traffic_unlimited"`
	TrafficMode  string       `json:"traffic_mode"`
	FreeIPv4     int          `json:"free_ipv4_count"`
	FreeIPv6     int          `json:"free_ipv6_count"`
	Pricing      []rawPricing `json:"pricing"`
	Pools        []rawPool    `json:"pve_pools"`
}

type rawPricing struct {
	Cycle    string `json:"cycle"`
	Price    int64  `json:"price"`
	SetupFee int64  `json:"setup_fee"`
}

type rawPool struct {
	PoolID    int    `json:"pool_id"`
	Name      string `json:"name"`
	Location  string `json:"location"`
	Enabled   *bool  `json:"enabled"`
	Online    *bool  `json:"online"`
	Available *bool  `json:"available"`
	// BillingMode 池支持的计费方式，如 "periodic" 或 "hourly,periodic"。
	BillingMode string `json:"billing_mode"`
	// Pricing 该池的价格（各池不同）；缺省时用商品级 pricing。
	Pricing []rawPricing `json:"pricing"`
}

var cycles = map[string]domain.BillingCycle{
	"monthly":      domain.CycleMonthly,
	"quarterly":    domain.CycleQuarterly,
	"semiannually": domain.CycleSemiannually,
	"annually":     domain.CycleAnnually,
	"biennially":   domain.CycleBiennially,
	"triennially":  domain.CycleTriennially,
	"onetime":      domain.CycleOneTime,
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	products, err := p.loadProducts(ctx, env)
	if err != nil {
		return domain.Catalog{}, err
	}
	out := domain.Catalog{}
	for _, raw := range products {
		if !strings.EqualFold(cmp.Or(raw.Status, "active"), "active") || !p.wantGroup(raw) {
			continue
		}
		out.Products = append(out.Products, p.products(raw)...)
	}
	return out, nil
}

func (p *Provider) wantGroup(raw rawProduct) bool {
	if len(p.groups) == 0 {
		return true
	}
	if raw.GID != nil && p.groups[strconv.Itoa(*raw.GID)] {
		return true
	}
	return raw.GroupName != "" && p.groups[strings.ToLower(raw.GroupName)]
}

func (p *Provider) loadProducts(ctx context.Context, env provider.Env) ([]rawProduct, error) {
	reqURL := p.baseURL + "/api/v1/products?currency=" + url.QueryEscape(p.currency)
	req := &fetch.Request{Method: http.MethodGet, URL: reqURL, Header: http.Header{"Accept": {"application/json"}, "Referer": {p.baseURL + "/products"}}}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, fmt.Errorf("products: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("products: %w", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: reqURL})
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Products []rawProduct `json:"products"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return nil, fmt.Errorf("decode products: %w", err)
	}
	if payload.Code != "" && !strings.EqualFold(payload.Code, "OK") {
		return nil, fmt.Errorf("products: api code %s: %s", payload.Code, payload.Message)
	}
	if len(payload.Data.Products) == 0 {
		return nil, errors.New("products: empty response")
	}
	return payload.Data.Products, nil
}

// products 一个商品按可开通的资源池展开；没有资源池的商品出一个条目并标记无货。
func (p *Provider) products(raw rawProduct) []domain.Product {
	base := domain.Product{
		Group: cmp.Or(raw.GroupName, "其他"),
		Name:  raw.Name,
		Specs: domain.Specs{
			CPU:           strconv.Itoa(raw.CPUCores),
			RAMMB:         raw.MemoryMB,
			DiskGB:        raw.DiskGB,
			BandwidthMbps: raw.Bandwidth,
			TrafficGB:     raw.TrafficGB,
			IPType:        ipType(raw),
			Extra:         map[string]string{},
		},
	}
	if raw.CPUCores == 0 {
		base.Specs.CPU = ""
	}
	switch {
	case raw.TrafficUnltd:
		base.Specs.Extra["traffic"] = "不限量"
	case raw.TrafficMode == "overage" && raw.TrafficGB == 0:
		base.Specs.Extra["traffic"] = "按量计费"
	}
	if raw.BillingMode != "" {
		base.Specs.Extra["billing_mode"] = raw.BillingMode
	}
	base.Prices = p.prices(raw.Pricing)

	var pools []rawPool
	for _, pool := range raw.Pools {
		if pool.Enabled == nil || *pool.Enabled {
			pools = append(pools, pool)
		}
	}
	if len(pools) == 0 {
		product := base
		product.ID = strconv.Itoa(raw.ID)
		product.Category = nonEmpty(raw.GroupName)
		product.URL = p.productURL(raw, 0)
		product.Stock = domain.Stock{Status: domain.StockOut, Reason: "没有可开通的地区"}
		return []domain.Product{product}
	}
	out := make([]domain.Product, 0, len(pools))
	for _, pool := range pools {
		product := base
		product.Specs.Extra = maps.Clone(base.Specs.Extra)
		product.Prices = slices.Clone(base.Prices)
		product.ID = fmt.Sprintf("%d-%d", raw.ID, pool.PoolID)
		product.Category = nonEmpty(raw.GroupName, pool.Name)
		product.Region = cmp.Or(htmlutil.NormalizeRegion(pool.Location, pool.Name), pool.Location)
		product.Line = cmp.Or(htmlutil.InferLine(pool.Name, raw.Name), poolLine(pool))
		product.Name = raw.Name + " · " + cmp.Or(pool.Name, pool.Location)
		product.Specs.Location = pool.Location
		product.URL = p.productURL(raw, pool.PoolID)
		product.Stock = stock(raw, pool)
		if len(pool.Pricing) > 0 {
			product.Prices = p.prices(pool.Pricing)
		}
		out = append(out, product)
	}
	return out
}

// prices 站点周期价格 → domain.Price；同一周期重复出现时取第一条（池价格表里常见重复项）。
func (p *Provider) prices(list []rawPricing) []domain.Price {
	var out []domain.Price
	seen := map[domain.BillingCycle]bool{}
	for _, pricing := range list {
		cycle, ok := cycles[strings.ToLower(pricing.Cycle)]
		if !ok || seen[cycle] {
			continue
		}
		seen[cycle] = true
		out = append(out, domain.Price{Cycle: cycle, Amount: p.money(pricing.Price), Setup: p.money(pricing.SetupFee), RefID: pricing.Cycle})
	}
	product := domain.Product{Prices: out}
	product.SortPrices()
	return product.Prices
}

// stock 资源池可开通（available 且在线）且商品未限量或限量有余时有货；限量时给出剩余数。
func stock(raw rawProduct, pool rawPool) domain.Stock {
	var qty *int
	if raw.StockLimited {
		count := max(raw.StockCount, 0)
		qty = &count
	}
	switch {
	case pool.Online != nil && !*pool.Online:
		return domain.Stock{Status: domain.StockOut, Qty: qty, Reason: "地区离线"}
	case pool.Available != nil && !*pool.Available:
		return domain.Stock{Status: domain.StockOut, Qty: qty, Reason: "该地区已满"}
	case qty != nil && *qty == 0:
		return domain.Stock{Status: domain.StockOut, Qty: qty}
	}
	return domain.Stock{Status: domain.StockIn, Qty: qty}
}

// poolLine 资源池名去掉地名后的部分作为线路标签，如「洛杉矶 Pro 大陆优化」→「Pro 大陆优化」。
func poolLine(pool rawPool) string {
	line := strings.TrimSpace(strings.TrimPrefix(pool.Name, pool.Location))
	return cmp.Or(line, pool.Name)
}

func (p *Provider) productURL(raw rawProduct, poolID int) string {
	query := url.Values{}
	mode := "periodic"
	if strings.EqualFold(raw.BillingMode, "usage") || strings.EqualFold(raw.BillingMode, "hourly") {
		mode = "hourly"
	}
	query.Set("mode", mode)
	if poolID > 0 {
		query.Set("region", strconv.Itoa(poolID))
	}
	if raw.Slug != "" {
		query.Set("product", raw.Slug)
	}
	return p.baseURL + "/products?" + query.Encode()
}

func (p *Provider) money(micro int64) domain.Money {
	return domain.Money{Cents: (micro + microPerCent/2) / microPerCent, Currency: p.currency}
}

func ipType(raw rawProduct) string {
	var parts []string
	if raw.FreeIPv4 > 0 {
		parts = append(parts, fmt.Sprintf("IPv4 ×%d", raw.FreeIPv4))
	}
	if raw.FreeIPv6 > 0 {
		parts = append(parts, fmt.Sprintf("IPv6 ×%d", raw.FreeIPv6))
	}
	return strings.Join(parts, " + ")
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}
