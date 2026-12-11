// Package ppflight 适配 PPFlight（www.ppflight.com，Glide / Lift 系列）：自研 Laravel 商店页。
//
//   - 目录：GET /buy?locale=en_US，每个套餐是一张 article.plan-card：data-region（region-N，对应地区筛选按钮
//     上的标签如 US.LAX02、SG.SG）、data-route（线路，如 CN2/CUGVIP/CMIN2）、data-prices（各周期价 JSON）、
//     data-currency；卡片内 h3 为套餐名，ul 为规格。
//   - 库存：button.plan-action-sold-out[disabled] 为售罄；a.plan-action-ready 指向 /?pid=N 为可下单。站点不披露数量。
//   - 商品 ID 用「地区标签 + 套餐名」生成（售罄卡片没有 pid，用 pid 会在补货时变 ID）。
//   - 站点受 Cloudflare 保护，默认抓取方式为 FlareSolverr。
//   - 登录（login.go）：/dashboard/login 表单 + 本地求解 ALTCHA 工作量证明（altcha.go）。
//   - 下单（order.go）：/buy/entry 确认商品须知 → 配置页结算表单 → POST /buy/checkout 生成未付账单。
package ppflight

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
const Kind = "ppflight"

const (
	defaultBaseURL  = "https://www.ppflight.com"
	defaultPages    = "/buy?locale=en_US"
	defaultCurrency = "USD"
	configPages     = "pages"
	configRegions   = "regions"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "PPFlight",
		Description:     "www.ppflight.com（Glide / Lift 自研商店）：解析套餐卡片的地区、线路、各周期价与售罄状态；账号密码登录（ALTCHA 本地求解）、优惠码校验与锁单（Stripe / USDT 未付账单）",
		Caps:            provider.Capabilities{Catalog: true, Login: true, SessionCheck: true, Order: true, Coupon: true},
		MinInterval:     60 * time.Second,
		DefaultInterval: 120 * time.Second,
		DefaultFetch:    domain.FetchFlareSolverr,
		ConfigFields: []provider.Field{
			{Key: configPages, Label: "商店页面", Type: provider.FieldList, Default: defaultPages, Placeholder: defaultPages, Help: "要监控的套餐页路径，逗号分隔；留空为 " + defaultPages},
			{Key: configRegions, Label: "只看这些地区", Type: provider.FieldList, Placeholder: "US.LAX02, SG.SG", Help: "地区筛选按钮上的标签；留空表示全部"},
		},
	}
}

// Provider PPFlight 实现。
type Provider struct {
	baseURL string
	pages   []string
	regions map[string]bool
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	pages := provider.SplitList(site.Config[configPages])
	if len(pages) == 0 {
		pages = []string{defaultPages}
	}
	regions := map[string]bool{}
	for _, region := range provider.SplitList(site.Config[configRegions]) {
		regions[strings.ToUpper(region)] = true
	}
	return &Provider{
		baseURL: strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/"),
		pages:   pages,
		regions: regions,
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 逐页抓取并合并。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var products []domain.Product
	seen := map[string]bool{}
	for _, page := range p.pages {
		pageURL := htmlutil.Resolve(p.baseURL+"/", page)
		resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
		if err != nil {
			return domain.Catalog{}, err
		}
		if resp.StatusCode != http.StatusOK {
			return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
		}
		items, err := p.ParsePage(resp.Body, cmp.Or(resp.URL, pageURL))
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("page %s: %w (title %q)", page, err, htmlutil.Title(resp.Body))
		}
		for _, item := range items {
			if seen[item.ID] {
				continue
			}
			seen[item.ID] = true
			products = append(products, item)
		}
	}
	return domain.Catalog{Products: products}, nil
}

// ParsePage 解析一个套餐页。页面上一张套餐卡片都没有视为异常（改版或被拦截），返回错误而不是空目录。
func (p *Provider) ParsePage(body []byte, pageURL string) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	cards := doc.Find("article.plan-card")
	if cards.Length() == 0 {
		return nil, fmt.Errorf("no plan cards found")
	}
	// 地区筛选按钮：data-value=region-N → 标签（US.LAX02）。
	regionLabels := map[string]string{}
	doc.Find(`[data-filter="region"] button[data-value]`).Each(func(_ int, btn *goquery.Selection) {
		if label := htmlutil.CleanText(btn.Text()); label != "" {
			regionLabels[btn.AttrOr("data-value", "")] = label
		}
	})

	now := time.Now().UTC()
	var products []domain.Product
	ids := map[string]bool{}
	cards.Each(func(_ int, card *goquery.Selection) {
		name := htmlutil.CleanText(card.Find(".plan-title h3, h3").First().Text())
		if name == "" {
			return
		}
		regionKey := card.AttrOr("data-region", "")
		label := cmp.Or(htmlutil.CleanText(card.Find(".plan-region-label").First().Text()), regionLabels[regionKey], regionKey)
		if len(p.regions) > 0 && !p.regions[strings.ToUpper(label)] {
			return
		}
		route := strings.TrimSpace(card.AttrOr("data-route", ""))
		currency := strings.ToUpper(cmp.Or(strings.TrimSpace(card.AttrOr("data-currency", "")), defaultCurrency))

		prod := domain.Product{
			ID:        slug(label + " " + name),
			Group:     slug(label),
			Category:  nonEmpty(label, route),
			Region:    regionOf(label),
			Line:      route,
			Name:      name,
			URL:       pageURL,
			Specs:     parseSpecs(card),
			Prices:    parsePrices(card.AttrOr("data-prices", ""), currency),
			FetchedAt: now,
		}
		prod.Specs.Location = label
		if arch := strings.TrimSpace(card.AttrOr("data-architecture", "")); arch != "" {
			if prod.Specs.Extra == nil {
				prod.Specs.Extra = map[string]string{}
			}
			prod.Specs.Extra["architecture"] = arch
		}

		action := card.Find("[data-plan-action], .plan-action").First()
		classes := action.AttrOr("class", "")
		_, disabled := action.Attr("disabled")
		switch {
		case strings.Contains(classes, "plan-action-sold-out"):
			zero := 0
			// 按钮文字随 FlareSolverr 浏览器语言变化（Sold out / 已售罄），原因统一写英文。
			prod.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Sold out"}
		case action.Is("a") && action.AttrOr("href", "") != "" && !disabled:
			prod.Stock = domain.Stock{Status: domain.StockIn}
			prod.URL = htmlutil.Resolve(pageURL, action.AttrOr("href", ""))
		case action.Length() == 0:
			prod.Stock = domain.Stock{Status: domain.StockUnknown}
		default:
			prod.Stock = domain.Stock{Status: domain.StockClosed, Reason: htmlutil.CleanText(action.Text())}
		}

		// 同地区重名套餐（不同线路）追加线路区分 ID。
		if ids[prod.ID] {
			prod.ID = slug(label + " " + route + " " + name)
			prod.Name = name + " (" + route + ")"
		}
		ids[prod.ID] = true
		products = append(products, prod)
	})
	if len(products) == 0 && len(p.regions) == 0 {
		return nil, fmt.Errorf("no named plan cards found")
	}
	return products, nil
}

// parsePrices 解析 data-prices，如 {"monthly":"5.35","quarterly":"16.05","annually":"51.40"}，按周期固定顺序输出。
func parsePrices(raw, currency string) []domain.Price {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	var prices []domain.Price
	for _, cycle := range []domain.BillingCycle{domain.CycleMonthly, domain.CycleQuarterly, domain.CycleSemiannually, domain.CycleAnnually, domain.CycleBiennially, domain.CycleTriennially} {
		value, ok := values[string(cycle)]
		if !ok {
			continue
		}
		text := strings.TrimSpace(fmt.Sprint(value))
		if text == "" || text == "<nil>" {
			continue
		}
		money, ok := htmlutil.ParseMoney(text, currency)
		if !ok || money.Cents <= 0 {
			continue
		}
		money.Currency = currency
		prices = append(prices, domain.Price{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: currency}})
	}
	return prices
}

var (
	cpuPattern     = regexp.MustCompile(`(?i)(\d+)\s*vCPU`)
	ramPattern     = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|GiB|MB|MiB)\s*memory`)
	diskPattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|GiB|TB|TiB)\s*(NVMe|SSD|HDD)`)
	trafficPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB)\s*transfer`)
	portPattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(Mbps|Gbps)`)
	ipPattern      = regexp.MustCompile(`(?i)(\d+)\s*IPv[46]|NAT`)
)

// parseSpecs 解析卡片规格列表："1 vCPU"、"768 MB memory"、"10 GiB NVMe · IO 500 MB/s"、"1 IPv4 · Two-way billing"、
// "500 GB transfer (throttled ...) · 500 Mbps"。
func parseSpecs(card *goquery.Selection) domain.Specs {
	var specs domain.Specs
	extra := map[string]string{}
	card.Find("ul > li").Each(func(_ int, li *goquery.Selection) {
		text := htmlutil.CleanText(li.Text())
		switch {
		case cpuPattern.MatchString(text) && specs.CPU == "":
			specs.CPU = cpuPattern.FindStringSubmatch(text)[1] + " vCPU"
		case ramPattern.MatchString(text) && specs.RAMMB == 0:
			m := ramPattern.FindStringSubmatch(text)
			specs.RAMMB = sizeMB(m[1], m[2])
		case diskPattern.MatchString(text) && specs.DiskGB == 0:
			m := diskPattern.FindStringSubmatch(text)
			specs.DiskGB = sizeMB(m[1], m[2]) / 1024
			extra["disk_type"] = m[3]
			if io := htmlutil.CleanText(li.Find("[data-plan-disk-io]").Text()); io != "" {
				extra["disk_io"] = io
			}
		case trafficPattern.MatchString(text):
			m := trafficPattern.FindStringSubmatch(text)
			specs.TrafficGB = sizeMB(m[1], m[2]) / 1024
			if port := htmlutil.CleanText(li.Find("[data-plan-port]").Text()); port != "" {
				if pm := portPattern.FindStringSubmatch(port); pm != nil {
					specs.BandwidthMbps = speedMbps(pm[1], pm[2])
				}
			}
			if strings.Contains(strings.ToLower(text), "throttled") {
				extra["over_quota"] = "throttled"
			}
		case ipPattern.MatchString(text) && specs.IPType == "":
			if addr := htmlutil.CleanText(li.Find("[data-plan-addresses]").Text()); addr != "" {
				specs.IPType = addr
			} else {
				specs.IPType = ipPattern.FindString(text)
			}
			if mode := htmlutil.CleanText(li.Find("[data-plan-counting-mode]").Text()); mode != "" {
				extra["traffic_counting"] = mode
			}
		}
	})
	if len(extra) > 0 {
		specs.Extra = extra
	}
	return specs
}

func sizeMB(number, unit string) int {
	value, _ := strconv.ParseFloat(number, 64)
	switch strings.ToUpper(unit) {
	case "TB", "TIB":
		return int(value * 1024 * 1024)
	case "GB", "GIB":
		return int(value * 1024)
	default:
		return int(value)
	}
}

func speedMbps(number, unit string) int {
	value, _ := strconv.ParseFloat(number, 64)
	if strings.EqualFold(unit, "Gbps") {
		value *= 1000
	}
	return int(value)
}

var countryRegions = map[string]string{
	"US": "美国",
	"SG": "新加坡",
	"JP": "日本",
	"HK": "中国香港",
	"TW": "中国台湾",
	"KR": "韩国 首尔",
	"DE": "德国",
	"NL": "荷兰 阿姆斯特丹",
	"GB": "英国 伦敦",
	"UK": "英国 伦敦",
}

var letterPrefix = regexp.MustCompile(`^[A-Za-z]+`)

// regionOf 把 "US.LAX02" / "SG.SG" 这类标签映射到规范化地区：先按机房城市代码（LAX → 美国 洛杉矶），再按国家代码。
func regionOf(label string) string {
	country, site, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(label)), ".")
	if city := letterPrefix.FindString(site); city != "" && city != country {
		if region := htmlutil.NormalizeRegion(city); region != "" && region != countryRegions["US"] {
			return region
		}
	}
	if region, ok := countryRegions[country]; ok {
		return region
	}
	return cmp.Or(htmlutil.NormalizeRegion(label), label)
}

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

// slug 生成稳定 ID；"+" 换成 "plus"，避免 "LIFT S3+" 与 "LIFT S3" 撞 ID。
func slug(text string) string {
	text = strings.ReplaceAll(strings.ToLower(text), "+", " plus")
	return strings.Trim(slugPattern.ReplaceAllString(text, "-"), "-")
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
