// Package v6vps 适配 V6VPS（my.v6vps.com）：自研客户中心，香港 IPv6 VPS；目录监控 + 账号密码登录（Turnstile）+ 锁单（见 login.go / order.go）。
//
//   - 目录：GET /store 一页列出全部套餐，不需要登录。2027-01-01 改版后按产品线分 tab（div.st-panel），
//     每条线一张规格表（table.st-t），同面板的 div.st-cards 是手机版重复内容。
//   - 库存：span.pill.warn「仅剩 N 台」为有货且给出数量；span.pill.bad「缺货」或购买按钮 disabled 为无货；
//     无标记且有 /order/<id> 购买链接视为有货（数量未知）。
//   - 价格：.st-m 月付、.st-y 年付，USD；不含优惠码折扣。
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
	numberPattern  = regexp.MustCompile(`(\d+(?:\.\d+)?)`)
	sizePattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(MB|GB|TB)`)
	ratePattern    = regexp.MustCompile(`(?i)(\d+)\s*(Mbps|Gbps|M|G)\b`)
)

// group 目录分组名，沿用改版前 /store 标题，保持已有监控的分组不变。
const group = "香港 IPv6 VPS"

// parseStore 解析 /store：每条产品线是一个 div.st-panel（对应 tab 按钮 aria-controls），
// 面板里 table.st-t 每行一个机型。同面板的 div.st-cards 是手机版重复内容，不读。
func (p *Provider) parseStore(body []byte) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	storeURL := p.baseURL + "/store"
	var products []domain.Product
	seen := map[string]bool{}
	doc.Find("div.st-panel").Each(func(_ int, panel *goquery.Selection) {
		lineLabel := ""
		if id := panel.AttrOr("id", ""); id != "" {
			lineLabel = htmlutil.CleanText(doc.Find(`[aria-controls="` + id + `"] .st-lt b`).First().Text())
		}
		head := htmlutil.CleanText(panel.Find(".st-head").First().Text())
		panel.Find("table.st-t tbody tr").Each(func(_ int, row *goquery.Selection) {
			cells := row.Children()
			if cells.Length() < 9 {
				return
			}
			model := htmlutil.CleanText(cells.Eq(0).Find("b").First().Text())
			if model == "" {
				return
			}
			note := htmlutil.CleanText(cells.Eq(0).Find("small").First().Text())
			ipText := htmlutil.CleanText(cells.Eq(6).Text())
			v4 := strings.Contains(lineLabel+ipText, "独立 IPv4")
			name := productName(v4, lineLabel, model)
			id := productID(name)
			if seen[id] {
				return
			}
			seen[id] = true
			product := domain.Product{
				ID:       id,
				Group:    group,
				Category: []string{group},
				Region:   cmp.Or(htmlutil.NormalizeRegion(name, note), "中国香港"),
				Line:     "原生 IPv6",
				Name:     name,
				URL:      storeURL,
				Specs:    rowSpecs(cells, virtualization(model, note, head), ipText),
				Stock:    rowStock(cells),
			}
			if v4 {
				product.Line = "独立 IPv4 中国优化"
			}
			if href := cells.Last().Find("a[href*='/order/']").First().AttrOr("href", ""); href != "" {
				if match := orderIDPattern.FindStringSubmatch(href); match != nil {
					product.Specs.Extra["order_id"] = match[1]
					product.URL = p.baseURL + "/order/" + match[1]
				}
			}
			price := cells.Eq(7)
			for _, entry := range []struct {
				sel   string
				cycle domain.BillingCycle
			}{{".st-m b", domain.CycleMonthly}, {".st-y b", domain.CycleAnnually}} {
				if amount, ok := htmlutil.ParseMoney(htmlutil.CleanText(price.Find(entry.sel).First().Text()), "USD"); ok {
					product.Prices = append(product.Prices, domain.Price{Cycle: entry.cycle, Amount: amount})
				}
			}
			products = append(products, product)
		})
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

// productName 沿用改版前的套餐名，商品 ID 由它生成，已有监控和历史才对得上：
// IPv6 线为「香港 V6 <机型>」；独立 IPv4 线为「HK 独立IPv4 中国优化[ <分区>][ <机型>]」，
// 分区取 tab 名「独立 IPv4 · A区」点号后的部分（「原版」省略），入门款 1C1G 省略机型。
func productName(v4 bool, lineLabel, model string) string {
	if !v4 {
		return "香港 V6 " + model
	}
	parts := []string{"HK 独立IPv4 中国优化"}
	if _, zone, ok := strings.Cut(lineLabel, "·"); ok {
		if zone = strings.TrimSpace(zone); zone != "" && zone != "原版" {
			parts = append(parts, zone)
		}
	}
	if !strings.EqualFold(model, "1C1G") {
		parts = append(parts, model)
	}
	return strings.Join(parts, " ")
}

// productID 用套餐名作 ID：空白折成 "-"。
func productID(name string) string {
	return strings.Join(strings.Fields(name), "-")
}

// rowStock 「仅剩 N 台」有货带数量；「缺货」或按钮禁用为无货；有购买链接视为有货（数量未知）。
func rowStock(cells *goquery.Selection) domain.Stock {
	pill := cells.Eq(0).Find(".pill").First()
	pillText := htmlutil.CleanText(pill.Text())
	buy := cells.Last().Find("a.btn, button.btn, .btn").First()
	_, disabled := buy.Attr("disabled")
	switch {
	case pill.HasClass("bad") || strings.Contains(pillText, "缺货") || strings.Contains(pillText, "售罄") || disabled:
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(pillText, "sold_out")}
	case qtyPattern.MatchString(pillText):
		qty, _ := strconv.Atoi(qtyPattern.FindStringSubmatch(pillText)[1])
		if qty <= 0 {
			zero := 0
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: pillText}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty, Reason: pillText}
	case strings.Contains(buy.AttrOr("href", ""), "/order/"):
		return domain.Stock{Status: domain.StockIn, Reason: pillText}
	default:
		return domain.Stock{Status: domain.StockUnknown, Reason: pillText}
	}
}

// rowSpecs 列顺序：机型、vCPU、内存、硬盘、月流量、带宽、IP、价格、购买。
func rowSpecs(cells *goquery.Selection, virt, ipText string) domain.Specs {
	cell := func(i int) string { return htmlutil.CleanText(cells.Eq(i).Text()) }
	out := domain.Specs{Extra: map[string]string{}}
	if cpu := cell(1); strings.HasSuffix(cpu, "%") {
		// LXC 标的是 CPU 上限（20%），按 1 核记，上限放 Extra。
		out.CPU = "1"
		out.Extra["cpu_limit"] = cpu
	} else if match := numberPattern.FindStringSubmatch(cpu); match != nil {
		out.CPU = match[1]
	}
	if match := sizePattern.FindStringSubmatch(cell(2)); match != nil {
		out.RAMMB = sizeIn(match[1], match[2], "MB")
	}
	if match := sizePattern.FindStringSubmatch(cell(3)); match != nil {
		out.DiskGB = sizeIn(match[1], match[2], "GB")
	}
	if match := sizePattern.FindStringSubmatch(cell(4)); match != nil {
		out.TrafficGB = sizeIn(match[1], match[2], "GB")
	}
	if match := ratePattern.FindStringSubmatch(cell(5)); match != nil {
		mbps, _ := strconv.Atoi(match[1])
		if strings.HasPrefix(strings.ToUpper(match[2]), "G") {
			mbps *= 1000
		}
		out.BandwidthMbps = mbps
	}
	switch {
	case strings.Contains(ipText, "独立 IPv4"):
		out.IPType = "独立 IPv4"
	case strings.Contains(ipText, "/64"):
		out.IPType = "/64 IPv6 + 共享 IPv4"
	case strings.Contains(ipText, "IPv6"):
		out.IPType = "IPv6 + 共享 IPv4"
	}
	if virt != "" {
		out.Extra["virtualization"] = virt
	}
	return out
}

// virtualization 先看机型和机型备注（「HK-V6 · KVM」「HK-V6 · Alpine 容器」），再看面板表头；
// 表头「KVM（LXC 为容器）」两个词都有，所以 LXC 只认机型自己的标注。
func virtualization(model, note, head string) string {
	switch {
	case strings.Contains(model+note, "LXC") || strings.Contains(note, "容器"):
		return "LXC"
	case strings.Contains(note+head, "KVM"):
		return "KVM"
	}
	return ""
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
