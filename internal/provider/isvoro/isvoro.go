// Package isvoro 适配 Isvoro（isvoro.com）：自研 Vue 单页面板，商品目录走公开 JSON 接口，不需要登录。
//
//   - 商品：GET /api/v1/products?per_page=100&page=N（meta.total_pages 分页），每个商品带 stock（剩余台数，0 为售罄）、
//     所属二级分类 category、计费方案 plans[]（billing_period + billing_unit，prices[] 按币种给价）与 settings（规格）。
//   - 分类：GET /api/v1/categories 返回一级分类（地区，如「中国香港」）及其 children（线路，如「HK BGP」），
//     商品只带二级分类，地区要从一级分类反查；分类变化很少，缓存一段时间。
//   - 购买页：/buy/{二级分类 slug}（SPA 路由）。
//   - 登录与下单见 auth.go / order.go：Cookie 会话（pmt_access 15 分钟 + pmt_refresh 30 天滚动），登录要过 hCaptcha；
//     下单走购物车 → POST /api/v1/checkout，只生成待付账单。
package isvoro

import (
	"bytes"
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
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "isvoro"

const (
	defaultBaseURL  = "https://isvoro.com"
	defaultCurrency = "CNY"
	// defaultExclude 默认排除的分类：物理机为人工交付，stock 只是占位数，不反映真实库存。
	defaultExclude = "物理机"
	perPage        = 100
	maxPages       = 20
	categoryTTL    = 30 * time.Minute
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Isvoro",
		Description:     "isvoro.com（自研面板）：公开 /api/v1/products 监控库存（剩余台数）与各周期价格",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Coupon: true, SessionCheck: true, Login: true, Cancel: true},
		Captcha:         []solver.Kind{solver.KindHCaptcha},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: "categories", Label: "只看这些分类", Type: provider.FieldList, Placeholder: "中国香港,US9929", Help: "一级（地区）或二级（线路）分类的名称或 slug，留空表示全部"},
			{Key: "exclude_categories", Label: "排除分类", Type: provider.FieldList, Default: defaultExclude, Help: "分类名称或 slug；默认排除物理机（人工交付，库存数不可信）"},
			{Key: "currency", Label: "币种", Type: provider.FieldText, Default: defaultCurrency, Help: "取该币种的价格，站点未给该币种时用第一个币种"},
			{Key: "gateway", Label: "下单支付方式", Type: provider.FieldText, Placeholder: "支付宝", Help: "结算网关的 ID、名称或扩展名（如 65 / 支付宝 / USDT_TRC20），留空用站点列出的第一个；只建账单不付款。账号默认支付方式优先"},
		},
	}
}

// Provider Isvoro 实现。
type Provider struct {
	baseURL  string
	currency string
	include  map[string]bool
	exclude  map[string]bool

	mu         sync.Mutex
	categories map[int]rawCategory
	catFetched time.Time
	// slugs 商品 ID → slug（下单时按 slug 取商品详情），目录轮询时顺带更新。
	slugs map[int]string
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	exclude, ok := site.Config["exclude_categories"]
	if !ok {
		exclude = defaultExclude
	}
	return &Provider{
		baseURL:  cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL),
		currency: strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config["currency"]), defaultCurrency)),
		include:  keySet(site.Config["categories"]),
		exclude:  keySet(exclude),
	}, nil
}

func keySet(value string) map[string]bool {
	out := map[string]bool{}
	for _, item := range provider.SplitList(value) {
		out[strings.ToLower(item)] = true
	}
	return out
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- 接口结构 ----

type envelope[T any] struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    T      `json:"data"`
	Meta    *struct {
		Total      int `json:"total"`
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"meta"`
}

type rawCategory struct {
	ID       int           `json:"id"`
	Name     string        `json:"name"`
	Slug     string        `json:"slug"`
	ParentID *int          `json:"parent_id"`
	Hidden   bool          `json:"hidden"`
	Children []rawCategory `json:"children"`
}

type rawProduct struct {
	ID       int         `json:"id"`
	Name     string      `json:"name"`
	Slug     string      `json:"slug"`
	Hidden   bool        `json:"hidden"`
	Stock    *int        `json:"stock"`
	Category rawCategory `json:"category"`
	Plans    []rawPlan   `json:"plans"`
	Settings []struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	} `json:"settings"`
}

type rawPlan struct {
	ID            int    `json:"id"`
	Type          string `json:"type"`
	BillingPeriod int    `json:"billing_period"`
	BillingUnit   string `json:"billing_unit"`
	Hidden        bool   `json:"hidden"`
	Prices        []struct {
		CurrencyCode string     `json:"currency_code"`
		Price        flexNumber `json:"price"`
		SetupFee     flexNumber `json:"setup_fee"`
	} `json:"prices"`
}

// flexNumber 兼容数字、数字字符串与 null（setup_fee 常为 null）。
type flexNumber float64

func (n *flexNumber) UnmarshalJSON(data []byte) error {
	data = bytes.Trim(bytes.TrimSpace(data), `"`)
	if len(data) == 0 || string(data) == "null" {
		*n = 0
		return nil
	}
	value, err := strconv.ParseFloat(string(data), 64)
	if err != nil {
		return fmt.Errorf("number %q: %w", data, err)
	}
	*n = flexNumber(value)
	return nil
}

// ---- catalog ----

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	categories := p.loadCategories(ctx, env)
	products, err := p.listProducts(ctx, env)
	if err != nil {
		return domain.Catalog{}, err
	}
	out := domain.Catalog{}
	for _, raw := range products {
		if product, ok := p.product(raw, categories); ok {
			out.Products = append(out.Products, product)
		}
	}
	return out, nil
}

// listProducts 分页取全部商品，并更新 ID → slug 缓存。
func (p *Provider) listProducts(ctx context.Context, env provider.Env) ([]rawProduct, error) {
	var products []rawProduct
	for page := 1; page <= maxPages; page++ {
		var resp envelope[[]rawProduct]
		path := fmt.Sprintf("/api/v1/products?per_page=%d&page=%d", perPage, page)
		if err := p.get(ctx, env, path, &resp); err != nil {
			return nil, fmt.Errorf("products page %d: %w", page, err)
		}
		products = append(products, resp.Data...)
		if resp.Meta == nil || page >= resp.Meta.TotalPages {
			break
		}
	}
	if len(products) == 0 {
		return nil, errors.New("products: empty response")
	}
	slugs := make(map[int]string, len(products))
	for _, raw := range products {
		if raw.Slug != "" {
			slugs[raw.ID] = raw.Slug
		}
	}
	p.mu.Lock()
	p.slugs = slugs
	p.mu.Unlock()
	return products, nil
}

// loadCategories 取分类树（id → 分类，含父级），带缓存；失败时沿用旧缓存，再不行返回空表（地区退回从名称推断）。
func (p *Provider) loadCategories(ctx context.Context, env provider.Env) map[int]rawCategory {
	p.mu.Lock()
	cached := p.categories
	fresh := cached != nil && time.Since(p.catFetched) < categoryTTL
	p.mu.Unlock()
	if fresh {
		return cached
	}
	var resp envelope[[]rawCategory]
	if err := p.get(ctx, env, "/api/v1/categories", &resp); err != nil {
		env.Logger().Warn("isvoro categories", "err", err)
		if cached != nil {
			return cached
		}
		return map[int]rawCategory{}
	}
	next := flattenCategories(resp.Data)
	p.mu.Lock()
	p.categories = next
	p.catFetched = time.Now()
	p.mu.Unlock()
	return next
}

func flattenCategories(roots []rawCategory) map[int]rawCategory {
	out := map[int]rawCategory{}
	var walk func(list []rawCategory)
	walk = func(list []rawCategory) {
		for _, category := range list {
			out[category.ID] = category
			walk(category.Children)
		}
	}
	walk(roots)
	return out
}

func (p *Provider) product(raw rawProduct, categories map[int]rawCategory) (domain.Product, bool) {
	if raw.Hidden || raw.Category.Hidden {
		return domain.Product{}, false
	}
	child := raw.Category
	if known, ok := categories[child.ID]; ok {
		child.Name, child.Slug, child.Hidden = cmp.Or(known.Name, child.Name), cmp.Or(known.Slug, child.Slug), known.Hidden || child.Hidden
	}
	var parent rawCategory
	if child.ParentID != nil {
		parent = categories[*child.ParentID]
	}
	if child.Hidden || parent.Hidden || p.excluded(child, parent) {
		return domain.Product{}, false
	}

	settings := map[string]string{}
	for _, setting := range raw.Settings {
		if setting.Value != nil {
			settings[setting.Key] = strings.TrimSpace(fmt.Sprint(setting.Value))
		}
	}
	product := domain.Product{
		ID:       strconv.Itoa(raw.ID),
		Group:    child.Name,
		Category: nonEmpty(parent.Name, child.Name),
		Region:   cmp.Or(htmlutil.NormalizeRegion(parent.Name, child.Name, raw.Name), parent.Name),
		Line:     cmp.Or(htmlutil.InferLine(child.Name, raw.Name), child.Name),
		Name:     raw.Name,
		URL:      p.baseURL + "/buy/" + url.PathEscape(child.Slug),
		Specs:    specs(settings, parent.Name),
		Stock:    stock(raw.Stock),
	}
	if child.Slug == "" {
		product.URL = p.baseURL + "/buy"
	}
	for _, plan := range raw.Plans {
		if plan.Hidden {
			continue
		}
		cycle, ok := planCycle(plan)
		if !ok {
			continue
		}
		price, ok := p.pickPrice(plan)
		if !ok {
			continue
		}
		price.Cycle, price.RefID = cycle, strconv.Itoa(plan.ID)
		product.Prices = append(product.Prices, price)
	}
	product.SortPrices()
	return product, true
}

// excluded 按分类名称 / slug 过滤（一级、二级都匹配）。
func (p *Provider) excluded(child, parent rawCategory) bool {
	keys := []string{strings.ToLower(child.Name), strings.ToLower(child.Slug), strings.ToLower(parent.Name), strings.ToLower(parent.Slug)}
	match := func(set map[string]bool) bool {
		for _, key := range keys {
			if key != "" && set[key] {
				return true
			}
		}
		return false
	}
	if match(p.exclude) {
		return true
	}
	return len(p.include) > 0 && !match(p.include)
}

func (p *Provider) pickPrice(plan rawPlan) (domain.Price, bool) {
	if len(plan.Prices) == 0 {
		return domain.Price{}, false
	}
	chosen := plan.Prices[0]
	for _, candidate := range plan.Prices {
		if strings.EqualFold(candidate.CurrencyCode, p.currency) {
			chosen = candidate
			break
		}
	}
	currency := strings.ToUpper(cmp.Or(chosen.CurrencyCode, p.currency))
	return domain.Price{Amount: money(float64(chosen.Price), currency), Setup: money(float64(chosen.SetupFee), currency)}, true
}

// planCycle billing_period + billing_unit → 计费周期；非常规周期（如 2 个月）忽略。
func planCycle(plan rawPlan) (domain.BillingCycle, bool) {
	if strings.Contains(strings.ToLower(plan.Type), "one") {
		return domain.CycleOneTime, true
	}
	months := plan.BillingPeriod
	switch strings.ToLower(plan.BillingUnit) {
	case "month", "months":
	case "year", "years":
		months *= 12
	default:
		return "", false
	}
	switch months {
	case 1:
		return domain.CycleMonthly, true
	case 3:
		return domain.CycleQuarterly, true
	case 6:
		return domain.CycleSemiannually, true
	case 12:
		return domain.CycleAnnually, true
	case 24:
		return domain.CycleBiennially, true
	case 36:
		return domain.CycleTriennially, true
	}
	return "", false
}

// stock 站点给出剩余台数；缺失（null）时视为不限量在售。
func stock(qty *int) domain.Stock {
	if qty == nil {
		return domain.Stock{Status: domain.StockIn}
	}
	count := max(*qty, 0)
	if count == 0 {
		return domain.Stock{Status: domain.StockOut, Qty: &count}
	}
	return domain.Stock{Status: domain.StockIn, Qty: &count}
}

// specs 从 settings 取规格：memory 为 MB，disk 为 GB，bandwidth_limit 为月流量 GB，ratelimit 为限速 MB/s。
func specs(settings map[string]string, location string) domain.Specs {
	atoi := func(key string) int {
		value, _ := strconv.ParseFloat(settings[key], 64)
		return int(math.Round(value))
	}
	out := domain.Specs{
		CPU:       settings["cores"],
		RAMMB:     atoi("memory"),
		DiskGB:    atoi("disk"),
		TrafficGB: atoi("bandwidth_limit"),
		Location:  location,
	}
	if rate, err := strconv.ParseFloat(settings["ratelimit"], 64); err == nil && rate > 0 {
		out.BandwidthMbps = int(math.Round(rate * 8))
	}
	var ips []string
	if settings["include_ipv4"] == "1" {
		ips = append(ips, "IPv4")
	}
	if settings["include_ipv6"] == "1" {
		ips = append(ips, "IPv6")
	}
	if nat := atoi("nat_port_count"); nat > 0 {
		ips = append(ips, fmt.Sprintf("NAT %d 端口", nat))
	}
	out.IPType = strings.Join(ips, " + ")
	return out
}

func (p *Provider) get(ctx context.Context, env provider.Env, path string, out any) error {
	req := &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path, Header: http.Header{"Accept": {"application/json"}, "Referer": {p.baseURL + "/cloud-servers"}}}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: req.URL}
	}
	var head struct {
		Code    *int   `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(resp.Body, &head); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if head.Code != nil && *head.Code != 0 {
		return fmt.Errorf("%s: api code %d: %s", path, *head.Code, head.Message)
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func money(amount float64, currency string) domain.Money {
	return domain.Money{Cents: int64(math.Round(amount * 100)), Currency: currency}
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
