// Package v6vps 适配 V6VPS（my.v6vps.com）：自研客户中心，香港 IPv6 VPS；目录监控 + 账号密码登录（Turnstile）+ 锁单（见 login.go / order.go）。
//
//   - 目录：GET /store 一页列出全部套餐（div.card.prod），不需要登录。
//   - 库存：span.pill.warn「仅剩 N 台」为有货且给出数量；span.pill.bad「缺货」或购买按钮 disabled 为无货；
//     无标记且有 /order/<id> 购买链接视为有货（数量未知）。
//   - 价格：span.due「$3.00 起 / 月」，USD 月付；其它周期要登录后在下单页才看得到。
//   - 缺货套餐没有 /order/<id> 链接，所以商品 ID 用套餐名（保证补货前后 ID 不变）。
package v6vps

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "v6vps"

const defaultBaseURL = "https://my.v6vps.com"

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "V6VPS",
		Description:     "my.v6vps.com（自研客户中心）：公开 /store 页监控香港 IPv6 / 独立 IPv4 VPS 库存与月付价（USD）",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Coupon: true, Login: true, SessionCheck: true},
		Captcha:         []solver.Kind{solver.KindTurnstile},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
	}
}

// Provider V6VPS 实现。
type Provider struct {
	baseURL string

	mu sync.Mutex
	// pids 商品 ID（套餐名）-> 下单页 pid，目录解析时记下，锁单直接用。
	pids map[string]string
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	return &Provider{baseURL: cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL), pids: map[string]string{}}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	storeURL := p.baseURL + "/store"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: storeURL})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: storeURL}
	}
	products, err := p.parseStore(resp.Body)
	if err != nil {
		return domain.Catalog{}, err
	}
	return domain.Catalog{Products: products}, nil
}

var (
	qtyPattern     = regexp.MustCompile(`(\d+)\s*台`)
	orderIDPattern = regexp.MustCompile(`/order/(\d+)`)
	cpuPattern     = regexp.MustCompile(`(?i)(\d+)\s*vCPU`)
	ramPattern     = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(MB|GB)\s*内存`)
	diskPattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB)\s*(?:SSD|NVMe|硬盘)`)
	trafficPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB)\s*月流量`)
	portPattern    = regexp.MustCompile(`(?i)(\d+)\s*(Mbps|Gbps)\s*端口`)
)

func (p *Provider) parseStore(body []byte) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	group := htmlutil.CleanText(doc.Find("main h1").First().Text())
	var products []domain.Product
	seen := map[string]bool{}
	doc.Find("div.card.prod").Each(func(_ int, card *goquery.Selection) {
		name := htmlutil.CleanText(card.Find(".m-name").First().Text())
		if name == "" {
			return
		}
		id := productID(name)
		if seen[id] {
			return
		}
		seen[id] = true
		desc := htmlutil.CleanText(card.Find(".desc").Text())
		product := domain.Product{
			ID:       id,
			Group:    group,
			Category: nonEmpty(group),
			Region:   cmp.Or(htmlutil.NormalizeRegion(name, desc), "中国香港"),
			Line:     line(name, desc),
			Name:     name,
			URL:      p.baseURL + "/store",
			Specs:    specs(desc),
			Stock:    stock(card),
		}
		if href := card.Find("a.btn[href*='/order/']").First().AttrOr("href", ""); href != "" {
			product.URL = htmlutil.Resolve(p.baseURL+"/store", href)
			if match := orderIDPattern.FindStringSubmatch(href); match != nil {
				product.Specs.Extra["order_id"] = match[1]
			}
		}
		due := htmlutil.CleanText(card.Find(".due").First().Text())
		if amount, ok := htmlutil.ParseMoney(due, "USD"); ok {
			product.Prices = append(product.Prices, domain.Price{Cycle: cmp.Or(htmlutil.ParseCycle(due), domain.CycleMonthly), Amount: amount})
		}
		products = append(products, product)
	})
	if len(products) == 0 {
		return nil, errors.New("store: no products found (page layout changed?)")
	}
	p.mu.Lock()
	for _, product := range products {
		if pid := product.Specs.Extra["order_id"]; pid != "" {
			p.pids[product.ID] = pid
		} else {
			delete(p.pids, product.ID)
		}
	}
	p.mu.Unlock()
	return products, nil
}

// productID 用套餐名作 ID：空白折成 "-"。
func productID(name string) string {
	return strings.Join(strings.Fields(name), "-")
}

// stock 「仅剩 N 台」有货带数量；「缺货」或按钮禁用为无货；有购买链接视为有货。
func stock(card *goquery.Selection) domain.Stock {
	pill := card.Find(".m-head .pill").First()
	pillText := htmlutil.CleanText(pill.Text())
	buy := card.Find(".m-foot .btn").First()
	_, disabled := buy.Attr("disabled")
	switch {
	case pill.HasClass("bad") || strings.Contains(pillText, "缺货") || strings.Contains(pillText, "售罄") || disabled:
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(pillText, "sold_out")}
	case qtyPattern.MatchString(pillText):
		qty, _ := strconv.Atoi(qtyPattern.FindStringSubmatch(pillText)[1])
		if qty <= 0 {
			zero := 0
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(pillText, "sold_out")}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty, Reason: pillText}
	case strings.Contains(buy.AttrOr("href", ""), "/order/"):
		return domain.Stock{Status: domain.StockIn, Reason: pillText}
	default:
		return domain.Stock{Status: domain.StockUnknown, Reason: pillText}
	}
}

// line 独立 IPv4 套餐走中国优化线路，其余为原生 IPv6 + 共享 IPv4。
func line(name, desc string) string {
	switch {
	case strings.Contains(name, "IPv4") || strings.Contains(desc, "独立 IPv4"):
		return "独立 IPv4 中国优化"
	case strings.Contains(strings.ToLower(name), "v6") || strings.Contains(desc, "IPv6"):
		return "原生 IPv6"
	default:
		return htmlutil.InferLine(name, desc)
	}
}

func specs(desc string) domain.Specs {
	out := domain.Specs{Extra: map[string]string{}}
	if match := cpuPattern.FindStringSubmatch(desc); match != nil {
		out.CPU = match[1]
	}
	if match := ramPattern.FindStringSubmatch(desc); match != nil {
		out.RAMMB = sizeIn(match[1], match[2], "MB")
	}
	if match := diskPattern.FindStringSubmatch(desc); match != nil {
		out.DiskGB = sizeIn(match[1], match[2], "GB")
	}
	if match := trafficPattern.FindStringSubmatch(desc); match != nil {
		out.TrafficGB = sizeIn(match[1], match[2], "GB")
	}
	if match := portPattern.FindStringSubmatch(desc); match != nil {
		mbps, _ := strconv.Atoi(match[1])
		if strings.EqualFold(match[2], "Gbps") {
			mbps *= 1000
		}
		out.BandwidthMbps = mbps
	}
	switch {
	case strings.Contains(desc, "独立 IPv4"):
		out.IPType = "独立 IPv4"
	case strings.Contains(desc, "/64"):
		out.IPType = "/64 IPv6 + 共享 IPv4"
	case strings.Contains(desc, "IPv6"):
		out.IPType = "IPv6 + 共享 IPv4"
	}
	if strings.Contains(desc, "HKCOLO") {
		out.Location = "香港 HKCOLO"
	}
	for _, virt := range []string{"LXC", "KVM"} {
		if strings.Contains(desc, virt) {
			out.Extra["virtualization"] = virt
			break
		}
	}
	return out
}

// sizeIn 把 "512 MB" / "2 TB" 换算到目标单位（MB 或 GB，按 1024 进位）。
func sizeIn(number, unit, target string) int {
	value, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0
	}
	scale := map[string]float64{"MB": 1, "GB": 1024, "TB": 1024 * 1024}
	return int(value * scale[strings.ToUpper(unit)] / scale[target])
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
