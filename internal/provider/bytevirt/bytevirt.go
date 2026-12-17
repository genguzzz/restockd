// Package bytevirt 适配 ByteVirt（bytevirt.com，WHMCS Lagom2）。
//
//   - 目录：站点新版商店（index.php?m=bvstore）读取的整站目录 /feeds/catalog.json，一次请求拿到全部
//     商品的库存数、各周期价格、规格与地区，不必逐个抓 20 多个商品组页（逐组抓取会很快触发 Cloudflare 质询与 429）。
//     只收 public_vps 与 nat 两类 VPS；others（WHMCS 模块等软件）跳过。
//   - 登录 / 会话 / 锁单 / 取消：复用 WHMCS 适配器的标准购物车流程（结算页在 Cloudflare 托管质询后）。
package bytevirt

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/provider/whmcs"
)

// Kind 注册名。
const Kind = "bytevirt"

const (
	defaultBaseURL = "https://bytevirt.com"
	feedPath       = "/feeds/catalog.json"
	configGroups   = "groups"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "ByteVirt",
		Description:     "bytevirt.com（WHMCS Lagom2）：一次读取整站目录 JSON 监控全部 VPS 的库存数与价格，锁单走 WHMCS 购物车流程",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, Cancel: true, PayQR: true, ProductRefresh: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configGroups, Label: "只看这些商品组", Type: provider.FieldList, Placeholder: "vps-jp-kvm, nat-kvm", Help: "store/<组名> 的 slug；留空监控全部 VPS 商品组"},
		},
	}
}

// Provider ByteVirt 实现。
type Provider struct {
	baseURL string
	groups  map[string]bool
	whmcs   *whmcs.Provider
}

var (
	_ provider.Provider         = (*Provider)(nil)
	_ provider.ProductRefresher = (*Provider)(nil)
	_ provider.Orderer          = (*Provider)(nil)
	_ provider.Canceler         = (*Provider)(nil)
	_ provider.PayQRResolver    = (*Provider)(nil)
	_ provider.SessionChecker   = (*Provider)(nil)
	_ provider.Authenticator    = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/")
	groups := map[string]bool{}
	for _, group := range provider.SplitList(site.Config[configGroups]) {
		groups[strings.ToLower(group)] = true
	}
	inner, err := whmcs.New(domain.Site{ID: site.ID, Kind: whmcs.Kind, Name: site.Name, BaseURL: baseURL, Config: map[string]string{"groups": "vps-jp-kvm", "currency": "USD"}})
	if err != nil {
		return nil, err
	}
	return &Provider{baseURL: baseURL, groups: groups, whmcs: inner.(*whmcs.Provider)}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// feed /feeds/catalog.json 中用到的字段。
type feed struct {
	Currency struct {
		Code string `json:"code"`
	} `json:"currency"`
	PublicVPS []feedProduct `json:"public_vps"`
	NAT       []feedProduct `json:"nat"`
}

type feedProduct struct {
	PID         int    `json:"pid"`
	Name        string `json:"name"`
	GroupName   string `json:"group_name"`
	GroupSlug   string `json:"group_slug"`
	RegionLabel string `json:"region_label"`
	LineLabel   string `json:"line_label"`
	Stock       struct {
		Available bool `json:"available"`
		Qty       *int `json:"qty"`
	} `json:"stock"`
	Locations []struct {
		Name      string `json:"name"`
		Available bool   `json:"available"`
	} `json:"locations"`
	Notes []string `json:"notes"`
	Spec  struct {
		VCPU      int    `json:"vcpu"`
		RAMMB     int    `json:"ram_mb"`
		DiskGB    int    `json:"disk_gb"`
		TrafficGB int    `json:"traffic_gb"`
		PortMbps  int    `json:"port_mbps"`
		IPv4      string `json:"ipv4"`
		IPv6      string `json:"ipv6"`
		Virt      string `json:"virt"`
	} `json:"spec"`
	Prices []struct {
		Cycle  string  `json:"cycle"`
		Amount float64 `json:"amount"`
	} `json:"prices"`
	StoreURL string `json:"store_url"`
}

// Catalog 抓取整站目录 JSON。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	products, err := p.fetchFeed(ctx, env)
	if err != nil {
		return domain.Catalog{}, err
	}
	return domain.Catalog{Products: products}, nil
}

// RefreshProduct 实现 provider.ProductRefresher：目录只有一个请求，直接重取后挑出该商品。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	products, err := p.fetchFeed(ctx, env)
	if err != nil {
		return domain.Product{}, err
	}
	for _, product := range products {
		if product.ID == current.ID {
			return product, nil
		}
	}
	return domain.Product{}, provider.ErrNotSupported
}

func (p *Provider) fetchFeed(ctx context.Context, env provider.Env) ([]domain.Product, error) {
	feedURL := p.baseURL + feedPath
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: feedURL, Header: http.Header{"Accept": {"application/json"}}})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: feedURL}
	}
	return p.ParseFeed(resp.Body, time.Now().UTC())
}

// ParseFeed 解析整站目录 JSON。
func (p *Provider) ParseFeed(body []byte, now time.Time) ([]domain.Product, error) {
	var data feed
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("bytevirt: catalog feed: %w (got %q)", err, htmlutil.Title(body))
	}
	currency := cmp.Or(data.Currency.Code, "USD")
	var products []domain.Product
	for _, item := range append(data.PublicVPS, data.NAT...) {
		if item.PID == 0 || item.Name == "" {
			continue
		}
		if len(p.groups) > 0 && !p.groups[strings.ToLower(item.GroupSlug)] {
			continue
		}
		products = append(products, toProduct(item, currency, now))
	}
	if len(products) == 0 {
		return nil, fmt.Errorf("bytevirt: no products in catalog feed")
	}
	return products, nil
}

func toProduct(item feedProduct, currency string, now time.Time) domain.Product {
	specs := domain.Specs{
		RAMMB:         item.Spec.RAMMB,
		DiskGB:        item.Spec.DiskGB,
		TrafficGB:     item.Spec.TrafficGB,
		BandwidthMbps: item.Spec.PortMbps,
		IPType:        strings.TrimSpace(item.Spec.IPv4),
		Extra:         map[string]string{},
	}
	if item.Spec.VCPU > 0 {
		specs.CPU = strconv.Itoa(item.Spec.VCPU)
	}
	if _, err := strconv.Atoi(specs.IPType); err == nil {
		specs.IPType += " IPv4" // 独立 IP 只写数量，如 "1"；NAT 机为 "NAT 共享"
	}
	var available []string
	for _, location := range item.Locations {
		if location.Available {
			available = append(available, location.Name)
		}
	}
	if len(item.Locations) == 1 {
		specs.Location = item.Locations[0].Name
	} else if len(available) > 0 {
		specs.Extra["locations"] = strings.Join(available, " / ")
	}
	if item.Spec.IPv6 != "" {
		specs.Extra["ipv6"] = item.Spec.IPv6
	}
	if item.Spec.Virt != "" {
		specs.Extra["virt"] = item.Spec.Virt
	}
	for i, note := range item.Notes {
		specs.Extra["note"+strconv.Itoa(i+1)] = note
	}
	if len(specs.Extra) == 0 {
		specs.Extra = nil
	}

	product := domain.Product{
		ID:        strconv.Itoa(item.PID),
		Group:     item.GroupSlug,
		Category:  []string{cmp.Or(item.GroupName, item.GroupSlug)},
		Name:      item.Name,
		URL:       item.StoreURL,
		Specs:     specs,
		Stock:     toStock(item),
		FetchedAt: now,
	}
	product.Region = htmlutil.NormalizeRegion(item.RegionLabel, specs.Location, item.Name, item.GroupName)
	product.Line = cmp.Or(htmlutil.InferLine(item.Name, item.GroupName, specs.IPType, specs.Location), item.LineLabel)
	for _, price := range item.Prices {
		cycle := htmlutil.ParseCycle(price.Cycle)
		if cycle == "" {
			continue
		}
		amount := domain.Money{Cents: int64(math.Round(price.Amount * 100)), Currency: currency}
		product.Prices = append(product.Prices, domain.Price{Cycle: cycle, Amount: amount, Setup: domain.Money{Currency: currency}})
	}
	return product
}

// toStock available=false 为缺货（Qty=0）；有货时 qty 为空表示未开库存控制（数量未知）。
func toStock(item feedProduct) domain.Stock {
	if !item.Stock.Available {
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "sold out"}
	}
	if item.Stock.Qty != nil && *item.Stock.Qty <= 0 {
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "0 available"}
	}
	return domain.Stock{Status: domain.StockIn, Qty: item.Stock.Qty}
}

// CheckSession 实现 provider.SessionChecker。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	return p.whmcs.CheckSession(ctx, env)
}

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	return p.whmcs.Login(ctx, env, creds)
}

// Quote 实现 provider.Orderer。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	return p.whmcs.Quote(ctx, env, spec)
}

// PlaceOrder 实现 provider.Orderer。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	return p.whmcs.PlaceOrder(ctx, env, spec)
}

// CancelOrder 实现 provider.Canceler。
func (p *Provider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	return p.whmcs.CancelOrder(ctx, env, result)
}

// ResolvePayQRs 实现 provider.PayQRResolver。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	return p.whmcs.ResolvePayQRs(ctx, env, req)
}
