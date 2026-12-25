// Package akile 适配 Akile Cloud（akile.ai，原 akile.io）：自研 Vue 前端 + JSON 接口，监控与自动锁单（登录、下单见 order.go）。
//
//   - 目录：GET https://api.akile.ai/api/v1/store/GetVpsStoreV3，不需要登录，一次返回全部云服务器套餐：
//     areas（地区）→ nodes（节点，如 HKLite、JPIIJ）→ plans（套餐）。没有套餐的节点 plans 为 null。
//   - 库存：plan.stock 是精确剩余数量；is_pre_sale 为预售（有库存时可下单）。
//   - 金额：price_datas[].price 单位为分（CNY），cycle 为月数；与前端「price/100 元」一致。
//   - 流量：flow 单位 GB/月，0 表示不限；bandwidth 单位 Mbps。
//   - 购买页：https://akile.ai/shop/server?type=<tag>&areaId=&nodeId=&planId=（前端分享链接格式，tag 为 traffic / bandwidth / performance）。
package akile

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
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "akile"

const (
	configAPIURL   = "api_url"
	configAreas    = "areas"
	configNodes    = "nodes"
	defaultBaseURL = "https://akile.ai"
	defaultAPIURL  = "https://api.akile.ai"
	storePath      = "/api/v1/store/GetVpsStoreV3"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Akile Cloud",
		Description:     "akile.ai（自研面板）：公开商店接口一次拉全部云服务器套餐，含精确库存数量与 CNY 价格，支持自动锁单",
		Caps:            provider.Capabilities{Catalog: true, Order: true, SessionCheck: true, Login: true, Cancel: true, StatelessOrders: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configAPIURL, Label: "API 地址", Type: provider.FieldText, Default: defaultAPIURL, Placeholder: defaultAPIURL, Help: "商店接口所在域名（备用 https://api.akile.io、https://api.akilecloud.com），留空用默认"},
			{Key: configAreas, Label: "只看地区", Type: provider.FieldList, Placeholder: "日本, 中国香港", Help: "地区名或地区 ID，留空为全部"},
			{Key: configNodes, Label: "只看节点", Type: provider.FieldList, Placeholder: "HKLite, JPIIJ", Help: "节点名或节点 ID（不区分大小写），留空为全部"},
		},
	}
}

// Provider Akile 实现。
type Provider struct {
	baseURL string
	apiURL  string
	areas   map[string]bool
	nodes   map[string]bool

	mu    sync.Mutex
	plans map[string]storedPlan
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	return &Provider{
		baseURL: cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL),
		apiURL:  cmp.Or(strings.TrimRight(strings.TrimSpace(site.Config[configAPIURL]), "/"), defaultAPIURL),
		areas:   filterSet(site.Config[configAreas]),
		nodes:   filterSet(site.Config[configNodes]),
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- 接口结构 ----

type priceData struct {
	ID    int   `json:"id"`
	Price int64 `json:"price"`
	Cycle int   `json:"cycle"`
}

type plan struct {
	ID             int         `json:"id"`
	Name           string      `json:"plan_name"`
	CPU            int         `json:"cpu"`
	MemoryMB       int         `json:"memory"`
	DiskGB         int         `json:"disk"`
	IPv4           int         `json:"ipv4_num"`
	IPv6           int         `json:"ipv6_num"`
	Prices         []priceData `json:"price_datas"`
	Stock          int         `json:"stock"`
	FlowGB         int         `json:"flow"`
	BandwidthMbps  int         `json:"bandwidth"`
	PreSale        bool        `json:"is_pre_sale"`
	ResetFlowPrice int64       `json:"reset_flow_price"`
	Tag            string      `json:"tag"`
}

type node struct {
	ID     int    `json:"id"`
	Name   string `json:"group_name"`
	Detail string `json:"detail"`
	Plans  []plan `json:"plans"`
}

type area struct {
	ID    int    `json:"id"`
	Name  string `json:"area_name"`
	Nodes []node `json:"nodes"`
}

type storeResponse struct {
	StatusCode int    `json:"status_code"`
	StatusMsg  string `json:"status_msg"`
	Data       struct {
		Areas []area `json:"areas"`
	} `json:"data"`
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	storeURL := p.apiURL + storePath
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: storeURL, Header: http.Header{
		"Accept": {"application/json, text/plain, */*"}, "Origin": {p.baseURL}, "Referer": {p.baseURL + "/"},
	}})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: storeURL}
	}
	catalog, err := p.parseStore(resp.Body)
	if err != nil {
		return domain.Catalog{}, err
	}
	if err := p.rememberPlans(resp.Body); err != nil {
		return domain.Catalog{}, fmt.Errorf("decode plans: %w", err)
	}
	return catalog, nil
}

func (p *Provider) parseStore(body []byte) (domain.Catalog, error) {
	var payload storeResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return domain.Catalog{}, fmt.Errorf("decode store: %w", err)
	}
	if payload.StatusCode != 0 {
		return domain.Catalog{}, fmt.Errorf("store: status %d: %s", payload.StatusCode, payload.StatusMsg)
	}
	if len(payload.Data.Areas) == 0 {
		return domain.Catalog{}, errors.New("store: empty area list")
	}
	out := domain.Catalog{}
	for _, a := range payload.Data.Areas {
		if !matches(p.areas, a.ID, a.Name) {
			continue
		}
		for _, n := range a.Nodes {
			if !matches(p.nodes, n.ID, n.Name) {
				continue
			}
			for _, pl := range n.Plans {
				out.Products = append(out.Products, p.product(a, n, pl))
			}
		}
	}
	if len(out.Products) == 0 {
		return domain.Catalog{}, errors.New("store: no plans (check the area / node filter)")
	}
	return out, nil
}

func (p *Provider) product(a area, n node, pl plan) domain.Product {
	detail := cleanDetail(n.Detail)
	product := domain.Product{
		ID:       strconv.Itoa(pl.ID),
		Group:    n.Name,
		Category: []string{a.Name, n.Name},
		Region:   cmp.Or(htmlutil.NormalizeRegion(n.Name, a.Name), a.Name),
		// 线路只按节点名推断：说明里列的是混合上游（如 IIJ+SoftBank+GSL），会误判成家宽。
		Line: cmp.Or(htmlutil.InferLine(n.Name), n.Name),
		Name: pl.Name,
		URL:  p.planURL(a, n, pl),
		Specs: domain.Specs{
			CPU:           strconv.Itoa(pl.CPU),
			RAMMB:         pl.MemoryMB,
			DiskGB:        pl.DiskGB,
			BandwidthMbps: pl.BandwidthMbps,
			TrafficGB:     pl.FlowGB,
			Location:      a.Name,
			IPType:        fmt.Sprintf("IPv4 ×%d / IPv6 ×%d", pl.IPv4, pl.IPv6),
			Extra:         map[string]string{},
		},
		OSTemplates: osTemplates,
		Stock:       stock(pl),
	}
	if pl.FlowGB == 0 {
		product.Specs.Extra["traffic"] = "不限流量"
	}
	if detail != "" {
		product.Specs.Extra["description"] = detail
	}
	if pl.ResetFlowPrice > 0 && pl.FlowGB > 0 {
		product.Specs.Extra["reset_traffic"] = cny(pl.ResetFlowPrice).String()
	}
	for _, pd := range pl.Prices {
		cycle, ok := cycleOf(pd.Cycle)
		if !ok {
			continue
		}
		product.Prices = append(product.Prices, domain.Price{Cycle: cycle, Amount: cny(pd.Price), RefID: strconv.Itoa(pd.ID)})
	}
	return product
}

// planURL 与前端「复制购买链接」相同的深链，打开后直接选中该套餐。
func (p *Provider) planURL(a area, n node, pl plan) string {
	query := url.Values{}
	if pl.Tag != "" {
		query.Set("type", pl.Tag)
	}
	query.Set("areaId", strconv.Itoa(a.ID))
	query.Set("nodeId", strconv.Itoa(n.ID))
	query.Set("planId", strconv.Itoa(pl.ID))
	return p.baseURL + "/shop/server?" + query.Encode()
}

// stock 与前端一致：stock>0 可买（预售套餐记为预售），否则售罄。
func stock(pl plan) domain.Stock {
	if pl.Stock <= 0 {
		return domain.Stock{Status: domain.StockOut, Qty: intPtr(0)}
	}
	qty := pl.Stock
	if pl.PreSale {
		return domain.Stock{Status: domain.StockPreorder, Qty: &qty, Reason: "pre-sale"}
	}
	return domain.Stock{Status: domain.StockIn, Qty: &qty}
}

// cycleOf 按月数映射计费周期。
func cycleOf(months int) (domain.BillingCycle, bool) {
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

var breakTag = regexp.MustCompile(`(?i)<br\s*/?>`)

// cleanDetail 节点说明里夹着 <br> 与换行，压成一行。
func cleanDetail(detail string) string {
	return htmlutil.CleanText(breakTag.ReplaceAllString(detail, " "))
}

func cny(cents int64) domain.Money {
	return domain.Money{Cents: cents, Currency: "CNY"}
}

func intPtr(v int) *int { return &v }

// filterSet 配置的地区 / 节点过滤（名称或 ID，忽略大小写）；空表示不过滤。
func filterSet(value string) map[string]bool {
	items := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '，' })
	set := map[string]bool{}
	for _, item := range items {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			set[item] = true
		}
	}
	return set
}

func matches(set map[string]bool, id int, name string) bool {
	return len(set) == 0 || set[strconv.Itoa(id)] || set[strings.ToLower(strings.TrimSpace(name))]
}
