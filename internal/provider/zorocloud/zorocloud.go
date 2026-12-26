// Package zorocloud 适配 ZoroCloud（my.zorocloud.com，WHMCS Lagom2）。
//
//   - 目录：官方库存接口 /stock.json（用户中心「API 服务 → 库存 API」，公开、不需要 Token），一次请求拿到全部
//     在售商品的库存与各周期价格，每 5 分钟更新一次。站点会封禁逐个抓商品组页的 IP，并在拒绝页要求改用这个接口。
//     站点的 Cloudflare 规则拒绝非浏览器请求（接口本身也返回 403），所以抓取方式默认 FlareSolverr。
//   - 登录 / 会话 / 锁单 / 取消：复用 WHMCS 适配器的标准购物车流程。
package zorocloud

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
const Kind = "zorocloud"

const (
	defaultBaseURL = "https://my.zorocloud.com"
	feedPath       = "/stock.json"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:        Kind,
		Name:        "ZoroCloud",
		Description: "my.zorocloud.com（WHMCS Lagom2）：读官方库存接口 /stock.json（每 5 分钟更新），锁单走 WHMCS 购物车流程",
		Caps:        provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, Cancel: true, PayQR: true},
		// 接口 5 分钟更新一次，更快没有意义。
		DefaultInterval: 5 * time.Minute,
		DefaultFetch:    domain.FetchFlareSolverr,
	}
}

// Provider ZoroCloud 实现。whmcs 不内嵌：它的单商品刷新会去抓商品组页，不能带出来。
type Provider struct {
	baseURL string
	whmcs   *whmcs.Provider
}

var (
	_ provider.Provider       = (*Provider)(nil)
	_ provider.Orderer        = (*Provider)(nil)
	_ provider.Canceler       = (*Provider)(nil)
	_ provider.PayQRResolver  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Authenticator  = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/")
	// 商品组只供 WHMCS 适配器抓目录用，这里不走那条路，填一个占位。
	inner, err := whmcs.New(domain.Site{ID: site.ID, Kind: whmcs.Kind, Name: site.Name, BaseURL: baseURL, Config: map[string]string{"groups": "hkcn2", "currency": "CNY"}})
	if err != nil {
		return nil, err
	}
	return &Provider{baseURL: baseURL, whmcs: inner.(*whmcs.Provider)}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// feed /stock.json 中用到的字段。
type feed struct {
	Currency string        `json:"currency"`
	Products []feedProduct `json:"products"`
}

type feedProduct struct {
	ID        int                `json:"id"`
	Group     string             `json:"group"`
	Name      string             `json:"name"`
	InStock   bool               `json:"in_stock"`
	Prices    map[string]float64 `json:"prices"`
	SetupFees map[string]float64 `json:"setup_fees"`
	Specs     struct {
		CPU             string  `json:"cpu"`
		RAMGB           float64 `json:"ram_gb"`
		DiskGB          float64 `json:"disk_gb"`
		TrafficGB       float64 `json:"traffic_gb"`
		Bandwidth       string  `json:"bandwidth"`
		BandwidthMbps   float64 `json:"bandwidth_mbps"`
		BandwidthUpMbps float64 `json:"bandwidth_up_mbps"`
		DDoS            string  `json:"ddos"`
	} `json:"specs"`
	Routes  map[string]feedRoute `json:"routes"`
	TestIPs []struct {
		IP string `json:"ip"`
	} `json:"test_ips"`
	OrderURL string `json:"order_url"`
}

type feedRoute struct {
	Direction string `json:"direction"`
	Line      string `json:"line"`
	Place     string `json:"place"`
}

func (r feedRoute) String() string {
	return strings.Join(strings.Fields(r.Direction+" "+r.Line+" "+r.Place), " ")
}

// feedCycles 接口的周期键，按付款周期从短到长输出。
var feedCycles = []struct {
	key   string
	cycle domain.BillingCycle
}{
	{"monthly", domain.CycleMonthly},
	{"quarterly", domain.CycleQuarterly},
	{"semiannually", domain.CycleSemiannually},
	{"annually", domain.CycleAnnually},
	{"biennially", domain.CycleBiennially},
	{"triennially", domain.CycleTriennially},
	{"onetime", domain.CycleOneTime},
	{"free", domain.CycleOneTime},
}

// feedCarriers 三网线路的键与显示名。
var feedCarriers = []struct{ key, label string }{{"telecom", "电信"}, {"unicom", "联通"}, {"mobile", "移动"}}

// Catalog 读官方库存接口。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	feedURL := p.baseURL + feedPath
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: feedURL, Header: http.Header{"Accept": {"application/json"}}})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: feedURL}
	}
	products, err := parseFeed(resp.Body, time.Now().UTC())
	if err != nil {
		return domain.Catalog{}, err
	}
	return domain.Catalog{Products: products}, nil
}

func parseFeed(body []byte, now time.Time) ([]domain.Product, error) {
	var data feed
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("zorocloud: stock feed: %w (got %q)", err, htmlutil.Title(body))
	}
	currency := cmp.Or(data.Currency, "CNY")
	var products []domain.Product
	for _, item := range data.Products {
		if item.ID != 0 && item.Name != "" {
			products = append(products, toProduct(item, currency, now))
		}
	}
	if len(products) == 0 {
		return nil, fmt.Errorf("zorocloud: no products in stock feed")
	}
	return products, nil
}

func toProduct(item feedProduct, currency string, now time.Time) domain.Product {
	group := strings.Join(strings.Fields(strings.ReplaceAll(item.Group, "✨", " ")), " ")
	extra := map[string]string{}
	set := func(key, value string) {
		if value != "" {
			extra[key] = value
		}
	}
	for _, carrier := range feedCarriers {
		set(carrier.label, item.Routes[carrier.key].String())
	}
	set("ddos", item.Specs.DDoS)
	if item.Specs.BandwidthMbps == 0 {
		set("bandwidth", item.Specs.Bandwidth) // 上下行不同或不是数字：保留原文
	}
	var ips []string
	for _, test := range item.TestIPs {
		ips = append(ips, test.IP)
	}
	set("test_ip", strings.Join(ips, " / "))

	product := domain.Product{
		ID:       strconv.Itoa(item.ID),
		Group:    group,
		Category: []string{group},
		Name:     item.Name,
		URL:      item.OrderURL,
		Specs: domain.Specs{
			CPU:           item.Specs.CPU,
			RAMMB:         int(math.Round(item.Specs.RAMGB * 1024)),
			DiskGB:        int(math.Round(item.Specs.DiskGB)),
			BandwidthMbps: int(cmp.Or(item.Specs.BandwidthMbps, item.Specs.BandwidthUpMbps)),
			TrafficGB:     int(math.Round(item.Specs.TrafficGB)),
			Location:      item.Routes["telecom"].Place,
			Extra:         extra,
		},
		Stock:     domain.Stock{Status: domain.StockIn},
		FetchedAt: now,
	}
	if !item.InStock {
		zero := 0
		product.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "sold out"}
	}
	product.Region = htmlutil.NormalizeRegion(group, product.Specs.Location, item.Name)
	product.Line = htmlutil.InferLine(item.Name, group)
	money := func(amount float64) domain.Money {
		return domain.Money{Cents: int64(math.Round(amount * 100)), Currency: currency}
	}
	for _, entry := range feedCycles {
		if amount, ok := item.Prices[entry.key]; ok {
			product.Prices = append(product.Prices, domain.Price{Cycle: entry.cycle, Amount: money(amount), Setup: money(item.SetupFees[entry.key])})
		}
	}
	return product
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
