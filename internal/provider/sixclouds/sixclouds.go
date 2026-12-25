// Package sixclouds 适配六六云（666clouds.com）：自研 Next.js 商店，人民币计价。
//
//   - 目录：GET /shop 一页列出全部商品组（#g<组 ID> 只是前端锚点）。数据在页面内嵌的 Next.js RSC 流
//     （self.__next_f.push([1,"..."]) 脚本）里：{"groups":[{"id","name","products":[{"id","name","specs",
//     "stockNote","planOptions":{"plans":[{"subId","name","cpu","memMb",...,"stock","prices":{...}}]}}]}]}。
//   - 库存：按套餐（plan）给出，stock > 0 为剩余数量，-1 为不限量，0 为缺货；没有套餐的商品退回商品级 stockNote
//     （"现货" / "部分缺货" / "暂时缺货"）。
//   - 价格：prices 各周期字符串，"-1.00" 表示不提供该周期。
//   - 商品 ID：<商品 ID>-<套餐 subId>；套餐下单页为 /shop/<商品 ID>?planSubId=<subId>&cycle=<周期>（需登录，下单见 order.go）。
//   - 站点在 Cloudflare 后面，有时开启托管质询；fetch 层遇到质询会自动走 FlareSolverr。
package sixclouds

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "sixclouds"

const (
	defaultBaseURL = "https://666clouds.com"
	currency       = "CNY"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "六六云 666Clouds",
		Description:     "666clouds.com（自研 Next.js 商店）：解析 /shop 页内嵌的 RSC 数据，按套餐监控库存数量与各周期价格（CNY），支持自动锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, StatelessOrders: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
	}
}

// Provider 六六云实现。
type Provider struct {
	baseURL string
}

var _ provider.Provider = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	return &Provider{baseURL: cmp.Or(strings.TrimRight(strings.TrimSpace(site.BaseURL), "/"), defaultBaseURL)}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	shopURL := p.baseURL + "/shop"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: shopURL})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: shopURL}
	}
	products, err := p.parseShop(resp.Body)
	if err != nil {
		return domain.Catalog{}, fmt.Errorf("%w (title %q)", err, htmlutil.Title(resp.Body))
	}
	return domain.Catalog{Products: products}, nil
}

// ---- RSC 数据 ----

type shopData struct {
	Groups []shopGroup `json:"groups"`
}

type shopGroup struct {
	ID       int           `json:"id"`
	Name     string        `json:"name"`
	Products []shopProduct `json:"products"`
}

type shopProduct struct {
	ID          int        `json:"id"`
	Name        string     `json:"name"`
	Monthly     string     `json:"monthly"`
	Annually    string     `json:"annually"`
	Specs       [][]string `json:"specs"`
	StockNote   string     `json:"stockNote"`
	PlanOptions *struct {
		Plans []shopPlan `json:"plans"`
	} `json:"planOptions"`
}

type shopPlan struct {
	SubID     int               `json:"subId"`
	Name      string            `json:"name"`
	CPU       int               `json:"cpu"`
	MemMB     int               `json:"memMb"`
	SysDiskGB int               `json:"sysDiskGb"`
	BwMbps    int               `json:"bwMbps"`
	FlowGB    int               `json:"flowGb"`
	Stock     int               `json:"stock"`
	Prices    map[string]string `json:"prices"`
}

// cycles 站点周期键与统一周期的对应（按展示顺序）。
var cycles = []struct {
	key   string
	cycle domain.BillingCycle
}{
	{"monthly", domain.CycleMonthly},
	{"quarterly", domain.CycleQuarterly},
	{"semiannually", domain.CycleSemiannually},
	{"annually", domain.CycleAnnually},
	{"biennially", domain.CycleBiennially},
	{"triennially", domain.CycleTriennially},
}

var groupsMarker = []byte(`{"groups":[`)

// extractShopData 拼接页面里的 RSC 流片段，从 {"groups":[ 处解码出商店数据。
func extractShopData(body []byte) (shopData, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return shopData{}, err
	}
	var stream bytes.Buffer
	doc.Find("script").Each(func(_ int, script *goquery.Selection) {
		if chunk, ok := rscChunk(script.Text()); ok {
			stream.WriteString(chunk)
		}
	})
	raw := stream.Bytes()
	idx := bytes.Index(raw, groupsMarker)
	if idx < 0 {
		return shopData{}, errors.New("sixclouds: shop groups not found in page (layout changed or challenge page?)")
	}
	var data shopData
	if err := json.NewDecoder(bytes.NewReader(raw[idx:])).Decode(&data); err != nil {
		return shopData{}, fmt.Errorf("sixclouds: decode shop groups: %w", err)
	}
	return data, nil
}

var pushPattern = regexp.MustCompile(`(?s)^\s*self\.__next_f\.push\(\[1,("(?:[^"\\]|\\.)*")\]\)\s*;?\s*$`)

// rscChunk 解出 self.__next_f.push([1,"..."]) 里的字符串片段。
func rscChunk(script string) (string, bool) {
	m := pushPattern.FindStringSubmatch(script)
	if m == nil {
		return "", false
	}
	var chunk string
	if err := json.Unmarshal([]byte(m[1]), &chunk); err != nil {
		return "", false
	}
	return chunk, true
}

// ---- 映射为统一商品 ----

func (p *Provider) parseShop(body []byte) ([]domain.Product, error) {
	data, err := extractShopData(body)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var out []domain.Product
	seen := map[string]bool{}
	for _, group := range data.Groups {
		for _, item := range group.Products {
			for _, prod := range p.productsOf(group, item) {
				if seen[prod.ID] {
					continue // 同一商品可能同时出现在特价专区与地区分组
				}
				seen[prod.ID] = true
				prod.FetchedAt = now
				out = append(out, prod)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("sixclouds: no products in shop data")
	}
	return out, nil
}

// productsOf 一个商品按套餐展开；没有套餐时整个商品作为一条。
func (p *Provider) productsOf(group shopGroup, item shopProduct) []domain.Product {
	labels := map[string]string{}
	extra := map[string]string{}
	for _, pair := range item.Specs {
		if len(pair) == 2 {
			labels[pair[0]] = pair[1]
			extra[pair[0]] = pair[1]
		}
	}
	dc := labels["数据中心"]
	base := domain.Product{
		Group:    group.Name,
		Category: []string{group.Name, item.Name},
		Region:   htmlutil.NormalizeRegion(item.Name, dc, group.Name),
		Line:     htmlutil.InferLine(item.Name, dc),
		URL:      fmt.Sprintf("%s/shop#g%d", p.baseURL, group.ID),
	}
	if item.PlanOptions == nil || len(item.PlanOptions.Plans) == 0 {
		prod := base
		prod.ID = strconv.Itoa(item.ID)
		prod.Name = item.Name
		prod.Specs = domain.Specs{Location: dc, IPType: labels["IP"], Extra: extra}
		prod.Prices = prices(map[string]string{"monthly": item.Monthly, "annually": item.Annually})
		prod.Stock = noteStock(item.StockNote)
		return []domain.Product{prod}
	}
	var out []domain.Product
	for _, plan := range item.PlanOptions.Plans {
		prod := base
		prod.ID = fmt.Sprintf("%d-%d", item.ID, plan.SubID)
		prod.Name = item.Name + " · " + plan.Name
		prod.Specs = domain.Specs{
			RAMMB:         plan.MemMB,
			DiskGB:        plan.SysDiskGB,
			BandwidthMbps: plan.BwMbps,
			TrafficGB:     plan.FlowGB,
			Location:      dc,
			IPType:        labels["IP"],
			Extra:         extra,
		}
		if plan.CPU > 0 {
			prod.Specs.CPU = fmt.Sprintf("%d vCPU", plan.CPU)
		}
		prod.Prices = prices(plan.Prices)
		prod.Stock = planStock(plan.Stock)
		cycle := "monthly"
		if len(prod.Prices) > 0 {
			cycle = string(prod.Prices[0].Cycle)
		}
		prod.URL = fmt.Sprintf("%s/shop/%d?planSubId=%d&cycle=%s", p.baseURL, item.ID, plan.SubID, cycle)
		out = append(out, prod)
	}
	return out
}

// prices 各周期价格；空值与负数（"-1.00"）表示不提供。
func prices(raw map[string]string) []domain.Price {
	var out []domain.Price
	for _, c := range cycles {
		value, err := strconv.ParseFloat(strings.TrimSpace(raw[c.key]), 64)
		if err != nil || value <= 0 {
			continue
		}
		cents := int64(math.Round(value * 100))
		out = append(out, domain.Price{Cycle: c.cycle, Amount: domain.Money{Cents: cents, Currency: currency}, Setup: domain.Money{Currency: currency}})
	}
	return out
}

// planStock 套餐库存：> 0 为剩余数量，-1（负数）为不限量，0 为缺货。
func planStock(stock int) domain.Stock {
	switch {
	case stock > 0:
		qty := stock
		return domain.Stock{Status: domain.StockIn, Qty: &qty, Reason: fmt.Sprintf("库存 %d", stock)}
	case stock < 0:
		return domain.Stock{Status: domain.StockIn, Reason: "库存不限"}
	default:
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "缺货"}
	}
}

// noteStock 商品级库存说明："部分缺货" 仍可购买，"缺货" / "售罄" 为无货，"现货" 为有货。
func noteStock(note string) domain.Stock {
	switch {
	case strings.Contains(note, "部分"):
		return domain.Stock{Status: domain.StockIn, Reason: note}
	case strings.Contains(note, "缺货") || strings.Contains(note, "售罄"):
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: note}
	case strings.Contains(note, "现货") || strings.Contains(note, "有货"):
		return domain.Stock{Status: domain.StockIn, Reason: note}
	}
	return domain.Stock{Status: domain.StockUnknown, Reason: note}
}
