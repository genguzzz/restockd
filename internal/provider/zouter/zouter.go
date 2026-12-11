// Package zouter 适配 Zouter（console.zouter.io）：自研控制台的云服务器商品接口，监控目录、自动登录与锁单（见 auth.go、order.go）。
//
//   - 目录：GET /api/console/v1/idc_product_management/cloud_server_products?country=XX&type_id=N&billing_method=M，
//     匿名可访问。每次响应带该国家可选的 types / billing_methods 与全部 countries：
//     先不带参数拿到国家列表与默认国家，再按「国家 × 机型 × 计费方式」补齐其余组合（全站约 10 个请求）。
//   - 商品：stock 为 0/1 有货标记（不披露数量）；price 为人民币月付起步价（最低配置，CPU / 内存 / 带宽可在下单页加配）。
//   - 站点受 Cloudflare 托管质询保护，默认抓取方式为 FlareSolverr：带 Accept: application/json 的请求遇到质询时
//     出口层先让浏览器过质询拿 cf_clearance，再用原客户端重发；浏览器直接返回的 JSON 包在 <pre> 里，这里也能解析。
package zouter

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "zouter"

const (
	defaultBaseURL  = "https://console.zouter.io"
	productsPath    = "/api/console/v1/idc_product_management/cloud_server_products"
	currency        = "CNY"
	configCountries = "countries"
	configTypes     = "types"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Zouter",
		Description:     "console.zouter.io（自研控制台 JSON 接口，Cloudflare 保护）：按国家 × 机型抓取云服务器的有货标记与人民币月付起步价",
		Caps:            provider.Capabilities{Catalog: true, ProductRefresh: true, Order: true, Coupon: true, SessionCheck: true, Login: true},
		Captcha:         []solver.Kind{solver.KindTurnstile, solver.KindImage},
		MinInterval:     60 * time.Second,
		DefaultInterval: 2 * time.Minute,
		DefaultFetch:    domain.FetchFlareSolverr,
		ConfigFields: []provider.Field{
			{Key: configCountries, Label: "只看这些国家", Type: provider.FieldList, Placeholder: "HK,JP", Help: "国家代码（HK / JP / DE / US / SG …）；留空为站点列出的全部国家"},
			{Key: configTypes, Label: "只看这些机型", Type: provider.FieldList, Placeholder: "1,3", Help: "机型 type_id（1 经典通用型、2 大盘存储型、3 高频性能型）或名称；留空为全部"},
		},
	}
}

// Provider Zouter 实现。
type Provider struct {
	baseURL   string
	countries []string
	types     map[string]bool
}

var (
	_ provider.ProductRefresher = (*Provider)(nil)
	_ provider.Orderer          = (*Provider)(nil)
	_ provider.SessionChecker   = (*Provider)(nil)
	_ provider.Authenticator    = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	var countries []string
	for _, code := range provider.SplitList(site.Config[configCountries]) {
		countries = append(countries, strings.ToUpper(code))
	}
	types := map[string]bool{}
	for _, item := range provider.SplitList(site.Config[configTypes]) {
		types[strings.ToLower(item)] = true
	}
	return &Provider{baseURL: strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/"), countries: countries, types: types}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- 接口结构 ----

type listing struct {
	Countries []struct {
		Code string `json:"code"`
		Name string `json:"name"`
	} `json:"countries"`
	Types []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"types"`
	BillingMethods []struct {
		Method string `json:"method"`
		Name   string `json:"name"`
	} `json:"billing_methods"`
	Selected struct {
		Country       string `json:"country"`
		TypeID        int    `json:"type_id"`
		BillingMethod string `json:"billing_method"`
	} `json:"selected"`
	Products []rawProduct `json:"products"`
}

type rawProduct struct {
	ID              int             `json:"id"`
	ProductID       int             `json:"product_id"`
	BillingMethod   string          `json:"billing_method"`
	ProductName     string          `json:"product_name"`
	Description     string          `json:"description"`
	RightBottomText string          `json:"right_bottom_text"`
	Bandwidth       *int            `json:"bandwidth"`
	Flow            int             `json:"flow"`
	MinDisk         int             `json:"min_disk_capacity"`
	Operator        any             `json:"operator"`
	Promotion       json.RawMessage `json:"promotion"`
	Location        struct {
		Name        string `json:"name"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
	} `json:"location"`
	CloudServerType struct {
		Name string `json:"name"`
	} `json:"cloudServerType"`
	CPU struct {
		Model   string `json:"cpu_model"`
		Cores   int    `json:"cores"`
		Threads int    `json:"threads"`
	} `json:"cpu"`
	BandwidthMapping []struct {
		DisplayBandwidth int `json:"display_bandwidth"`
	} `json:"bandwidthMapping"`
	Stock any    `json:"stock"`
	Price string `json:"price"`
}

// query 一次请求的筛选组合；空字段表示交给站点取默认值。
type query struct {
	country string
	typeID  int
	method  string
}

func (q query) values() url.Values {
	values := url.Values{}
	if q.country != "" {
		values.Set("country", q.country)
	}
	if q.typeID > 0 {
		values.Set("type_id", strconv.Itoa(q.typeID))
	}
	if q.method != "" {
		values.Set("billing_method", q.method)
	}
	return values
}

// ---- catalog ----

// Catalog 实现 provider.Provider：按国家 × 机型 × 计费方式逐一抓取。任一请求失败整体报错，避免误判下架。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	first := query{}
	if len(p.countries) > 0 {
		first.country = p.countries[0]
	}
	landing, err := p.fetch(ctx, env, first)
	if err != nil {
		return domain.Catalog{}, err
	}
	countries := p.countries
	if len(countries) == 0 {
		for _, country := range landing.Countries {
			countries = append(countries, strings.ToUpper(country.Code))
		}
	}
	if len(countries) == 0 {
		return domain.Catalog{}, fmt.Errorf("zouter: no countries listed")
	}
	var out domain.Catalog
	seen := map[string]bool{}
	for _, country := range countries {
		page := landing
		if !strings.EqualFold(landing.Selected.Country, country) {
			if page, err = p.fetch(ctx, env, query{country: country}); err != nil {
				return domain.Catalog{}, err
			}
		}
		methods := []string{page.Selected.BillingMethod}
		for _, method := range page.BillingMethods {
			if !slices.Contains(methods, method.Method) {
				methods = append(methods, method.Method)
			}
		}
		for _, kind := range page.Types {
			if !p.wantType(kind.ID, kind.Name) {
				continue
			}
			for _, method := range methods {
				current := page
				if kind.ID != page.Selected.TypeID || method != page.Selected.BillingMethod {
					if current, err = p.fetch(ctx, env, query{country: country, typeID: kind.ID, method: method}); err != nil {
						return domain.Catalog{}, err
					}
				}
				for _, raw := range current.Products {
					item := p.product(raw, query{country: country, typeID: kind.ID, method: cmp.Or(raw.BillingMethod, method)})
					if seen[item.ID] {
						continue
					}
					seen[item.ID] = true
					out.Products = append(out.Products, item)
				}
			}
		}
	}
	return out, nil
}

// RefreshProduct 实现 provider.ProductRefresher：只重拉商品所在的「国家 × 机型 × 计费方式」一页。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	typeID, _ := strconv.Atoi(current.Specs.Extra["type_id"])
	q := query{country: current.Specs.Extra["country_code"], typeID: typeID, method: current.Specs.Extra["billing_method"]}
	if q.country == "" || q.typeID == 0 {
		return domain.Product{}, provider.ErrNotSupported
	}
	page, err := p.fetch(ctx, env, q)
	if err != nil {
		return domain.Product{}, err
	}
	for _, raw := range page.Products {
		if item := p.product(raw, q); item.ID == current.ID {
			return item, nil
		}
	}
	return domain.Product{}, fmt.Errorf("zouter: product %s no longer listed for %s", current.ID, q.values().Encode())
}

func (p *Provider) wantType(id int, name string) bool {
	return len(p.types) == 0 || p.types[strconv.Itoa(id)] || p.types[strings.ToLower(name)]
}

func (p *Provider) product(raw rawProduct, q query) domain.Product {
	id := strconv.Itoa(cmp.Or(raw.ProductID, raw.ID))
	countryName := cmp.Or(raw.Location.Country, raw.Location.CountryCode, q.country)
	typeName := raw.CloudServerType.Name
	item := domain.Product{
		ID:       id,
		Group:    typeName,
		Category: nonEmpty(countryName, typeName),
		Region:   htmlutil.NormalizeRegion(raw.Location.Name, raw.ProductName, countryName),
		Line:     htmlutil.InferLine(raw.ProductName, raw.Description),
		Name:     raw.ProductName,
		URL:      p.baseURL + "/products/cvm?id=" + id,
		Specs: domain.Specs{
			TrafficGB: raw.Flow,
			Location:  strings.Join(nonEmpty(countryName, raw.Location.Name), " "),
			Extra: map[string]string{
				"country_code":   cmp.Or(raw.Location.CountryCode, q.country),
				"type_id":        strconv.Itoa(q.typeID),
				"billing_method": q.method,
			},
		},
		Stock: stock(raw.Stock),
	}
	if raw.CPU.Cores > 0 {
		item.Specs.CPU = strconv.Itoa(raw.CPU.Cores)
	}
	switch {
	case len(raw.BandwidthMapping) > 0 && raw.BandwidthMapping[0].DisplayBandwidth > 0:
		item.Specs.BandwidthMbps = raw.BandwidthMapping[0].DisplayBandwidth
	case raw.Bandwidth != nil:
		item.Specs.BandwidthMbps = *raw.Bandwidth
	}
	if raw.MinDisk > 0 {
		item.Specs.DiskGB = raw.MinDisk
	}
	for key, value := range map[string]string{
		"cpu_model": raw.CPU.Model, "description": raw.Description, "note": raw.RightBottomText, "promotion": promotion(raw.Promotion),
	} {
		if value = strings.TrimSpace(value); value != "" {
			item.Specs.Extra[key] = value
		}
	}
	if money, ok := htmlutil.ParseMoney(raw.Price, currency); ok && money.Cents > 0 {
		money.Currency = currency
		item.Prices = []domain.Price{{Cycle: domain.CycleMonthly, Amount: money}}
	}
	return item
}

// stock 站点的 stock 是 0/1 有货标记，不是数量。
func stock(value any) domain.Stock {
	var n float64
	switch v := value.(type) {
	case float64:
		n = v
	case string:
		n, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
	case bool:
		if v {
			n = 1
		}
	default:
		return domain.Stock{Status: domain.StockUnknown}
	}
	if n > 0 {
		return domain.Stock{Status: domain.StockIn}
	}
	return domain.Stock{Status: domain.StockOut, Reason: "sold_out"}
}

// promotion 站点促销字段（结构未公开）：非空时原样保留紧凑 JSON 供展示。
func promotion(raw json.RawMessage) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || text == "{}" || text == "[]" {
		return ""
	}
	return text
}

// ---- transport ----

type envelope struct {
	Status int             `json:"status"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
}

var preRe = regexp.MustCompile(`(?s)<pre[^>]*>(.*?)</pre>`)

func (p *Provider) fetch(ctx context.Context, env provider.Env, q query) (listing, error) {
	pageURL := p.baseURL + productsPath
	if encoded := q.values().Encode(); encoded != "" {
		pageURL += "?" + encoded
	}
	header := http.Header{"Accept": {"application/json, text/plain, */*"}, "Referer": {p.baseURL + "/products/cvm"}}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL, Header: header})
	if err != nil {
		return listing{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return listing{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	page, err := decode(resp.Body)
	if err != nil {
		return listing{}, fmt.Errorf("zouter %s: %w", q.values().Encode(), err)
	}
	return page, nil
}

// decode 解析接口响应；浏览器（FlareSolverr）直接打开 JSON 时返回的是包在 <pre> 里的 HTML。
func decode(body []byte) (listing, error) {
	text := strings.TrimSpace(string(body))
	if strings.HasPrefix(text, "<") {
		match := preRe.FindStringSubmatch(text)
		if match == nil {
			return listing{}, fmt.Errorf("unexpected html (title %q)", htmlutil.Title(body))
		}
		text = html.UnescapeString(match[1])
	}
	var env envelope
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		return listing{}, fmt.Errorf("decode: %w (body %q)", err, text[:min(len(text), 160)])
	}
	if env.Status != 0 && env.Status != http.StatusOK {
		return listing{}, fmt.Errorf("status %d: %s", env.Status, env.Msg)
	}
	var page listing
	if err := json.Unmarshal(env.Data, &page); err != nil {
		return listing{}, fmt.Errorf("decode data: %w", err)
	}
	return page, nil
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}
