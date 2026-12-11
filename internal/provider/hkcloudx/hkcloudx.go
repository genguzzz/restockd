// Package hkcloudx 适配奔驰云 HKCloudX（my.hkcloudx.com）：自研客户中心，目录监控 + 账号密码登录 + 锁单（见 login.go / order.go）。
//
//   - 目录：GET /order 一页按分类（section.catsec，标题 h2.catsec__title）列出全部套餐（li.plan），不需要登录。
//   - 价格：p.plan__price「$4.00 / 月付」与 p.plan__alt「年付 $40.00」，USD。
//   - 库存：p.plan__stock「库存 N 台」有货带数量，「已售罄」（plan__stock--out）无货。
//   - 默认跳过独立服务器、站群服务器两类（价格高、交付慢），可在站点配置里改。
//   - 售罄套餐没有 /order/<id> 链接，所以商品 ID 用套餐名（保证补货前后 ID 不变）。
package hkcloudx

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
)

// Kind 注册名。
const Kind = "hkcloudx"

const (
	configCategories     = "categories"
	configSkipCategories = "skip_categories"
	defaultBaseURL       = "https://my.hkcloudx.com"
	defaultSkip          = "独立服务器,站群服务器"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "HKCloudX 奔驰云",
		Description:     "my.hkcloudx.com（自研客户中心）：公开 /order 页监控香港 / 美国 / CloudFlare 云主机库存与月付、年付价（USD）",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Login: true, SessionCheck: true},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configCategories, Label: "只看这些分类", Type: provider.FieldList, Placeholder: "香港云主机,美国云主机", Help: "页面上的分类标题，留空表示全部"},
			{Key: configSkipCategories, Label: "跳过这些分类", Type: provider.FieldList, Default: defaultSkip, Placeholder: defaultSkip, Help: "未设置时默认跳过独立服务器与站群服务器；设为空则不跳过"},
		},
	}
}

// Provider HKCloudX 实现。
type Provider struct {
	baseURL    string
	categories map[string]bool
	skip       map[string]bool

	mu sync.Mutex
	// pids 商品 ID（套餐名）-> 下单页 pid，目录解析时记下，锁单直接用。
	pids map[string]string
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	skipValue, ok := site.Config[configSkipCategories]
	if !ok {
		skipValue = defaultSkip
	}
	return &Provider{
		baseURL:    cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL),
		categories: listSet(site.Config[configCategories]),
		skip:       listSet(skipValue),
		pids:       map[string]string{},
	}, nil
}

func listSet(value string) map[string]bool {
	set := map[string]bool{}
	for _, item := range provider.SplitList(value) {
		set[categoryKey(item)] = true
	}
	return set
}

// categoryKey 分类名比较时忽略空白与大小写（"CloudFlare 云主机" 与 "cloudflare云主机" 相同）。
func categoryKey(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), ""))
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	orderURL := p.baseURL + "/order"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: orderURL})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: orderURL}
	}
	products, err := p.parseOrder(resp.Body)
	if err != nil {
		return domain.Catalog{}, err
	}
	return domain.Catalog{Products: products}, nil
}

var (
	qtyPattern     = regexp.MustCompile(`(\d+)\s*台`)
	cpuPattern     = regexp.MustCompile(`^(\d+)\s*核\s*(?:CPU)?\s*(.*)$`)
	dualCPUPattern = regexp.MustCompile(`^(\d+)\s*[×xX]\s*(.+)$`)
	ramPattern     = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(G|GB|T|TB|M|MB)\s*内存`)
	diskPattern    = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(G|GB|T|TB)\s*(?:SSD|NVMe|硬盘|U\.2)`)
	bwPattern      = regexp.MustCompile(`(?i)(\d+)\s*(M|Mbps|G|Gbps)\s*带宽`)
)

func (p *Provider) parseOrder(body []byte) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	var products []domain.Product
	seen := map[string]bool{}
	found := 0
	doc.Find("section.catsec").Each(func(_ int, section *goquery.Selection) {
		category := htmlutil.CleanText(section.Find(".catsec__title").First().Text())
		plans := section.Find("li.plan")
		found += plans.Length()
		p.rememberPIDs(plans)
		key := categoryKey(category)
		if p.skip[key] || (len(p.categories) > 0 && !p.categories[key]) {
			return
		}
		plans.Each(func(_ int, plan *goquery.Selection) {
			name := htmlutil.CleanText(plan.Find(".plan__name").First().Text())
			if name == "" {
				return
			}
			id := strings.Join(strings.Fields(name), "-")
			if seen[id] {
				return
			}
			seen[id] = true
			products = append(products, p.product(plan, category, name, id))
		})
	})
	if found == 0 {
		return nil, errors.New("order: no plans found (page layout changed?)")
	}
	return products, nil
}

// rememberPIDs 记下分类下各套餐的下单页 pid（含被跳过的分类，锁单按商品 ID 查）。
func (p *Provider) rememberPIDs(plans *goquery.Selection) {
	p.mu.Lock()
	defer p.mu.Unlock()
	plans.Each(func(_ int, plan *goquery.Selection) {
		name := htmlutil.CleanText(plan.Find(".plan__name").First().Text())
		match := pidPattern.FindStringSubmatch(plan.Find("a.plan__buy[href]").First().AttrOr("href", ""))
		if name == "" {
			return
		}
		id := strings.Join(strings.Fields(name), "-")
		if match == nil {
			delete(p.pids, id)
			return
		}
		p.pids[id] = match[1]
	})
}

func (p *Provider) product(plan *goquery.Selection, category, name, id string) domain.Product {
	tag := htmlutil.CleanText(plan.Find(".plan__tag").First().Text())
	product := domain.Product{
		ID:       id,
		Group:    category,
		Category: nonEmpty(category),
		Region:   htmlutil.NormalizeRegion(name, category),
		Line:     line(category, tag),
		Name:     name,
		URL:      p.baseURL + "/order",
		Specs:    specs(plan),
		Stock:    stock(plan),
	}
	if tag != "" {
		product.Specs.Extra["tag"] = tag
	}
	if href := plan.Find("a.plan__buy[href]").First().AttrOr("href", ""); href != "" {
		product.URL = htmlutil.Resolve(p.baseURL+"/order", href)
	}
	price := htmlutil.CleanText(plan.Find(".plan__price").First().Text())
	if amount, ok := htmlutil.ParseMoney(price, "USD"); ok {
		product.Prices = append(product.Prices, domain.Price{Cycle: cmp.Or(htmlutil.ParseCycle(price), domain.CycleMonthly), Amount: amount})
	}
	plan.Find(".plan__alt").Each(func(_ int, alt *goquery.Selection) {
		text := htmlutil.CleanText(strings.ReplaceAll(alt.Text(), " ", " "))
		cycle := htmlutil.ParseCycle(text)
		amount, ok := htmlutil.ParseMoney(text, "USD")
		if !ok || cycle == "" {
			return
		}
		if _, dup := product.PriceFor(cycle); !dup {
			product.Prices = append(product.Prices, domain.Price{Cycle: cycle, Amount: amount})
		}
	})
	return product
}

// stock 「库存 N 台」有货带数量；「已售罄」无货；没有库存文字时看购买按钮。
func stock(plan *goquery.Selection) domain.Stock {
	node := plan.Find(".plan__stock").First()
	text := htmlutil.CleanText(node.Text())
	buy := plan.Find(".plan__buy").First()
	switch {
	case node.HasClass("plan__stock--out") || strings.Contains(text, "售罄") || strings.Contains(text, "缺货"):
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(text, "sold_out")}
	case qtyPattern.MatchString(text):
		qty, _ := strconv.Atoi(qtyPattern.FindStringSubmatch(text)[1])
		if qty == 0 {
			return domain.Stock{Status: domain.StockOut, Qty: &qty, Reason: text}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty, Reason: text}
	case buy.HasClass("is-disabled"):
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(text, "sold_out")}
	case buy.AttrOr("href", "") != "":
		return domain.Stock{Status: domain.StockIn, Reason: text}
	default:
		return domain.Stock{Status: domain.StockUnknown, Reason: text}
	}
}

func line(category, tag string) string {
	hint := category + " " + tag
	switch {
	case strings.Contains(strings.ToLower(hint), "cloudflare"):
		return "CloudFlare 高防"
	case strings.Contains(hint, "独立服务器") || strings.Contains(hint, "站群"):
		return "独服 (Bare Metal)"
	default:
		return htmlutil.InferLine(category, tag)
	}
}

func specs(plan *goquery.Selection) domain.Specs {
	out := domain.Specs{Extra: map[string]string{}}
	var notes []string
	plan.Find(".plan__specs li").Each(func(_ int, li *goquery.Selection) {
		text := htmlutil.CleanText(li.Text())
		switch {
		case text == "":
		case cpuPattern.MatchString(text):
			match := cpuPattern.FindStringSubmatch(text)
			out.CPU = match[1]
			if model := strings.TrimSpace(match[2]); model != "" {
				out.Extra["cpu_model"] = model
			}
		case dualCPUPattern.MatchString(text) && out.CPU == "":
			out.CPU = text
		case ramPattern.MatchString(text):
			match := ramPattern.FindStringSubmatch(text)
			out.RAMMB = sizeMB(match[1], match[2])
		case diskPattern.MatchString(text):
			match := diskPattern.FindStringSubmatch(text)
			out.DiskGB = sizeMB(match[1], match[2]) / 1024
		case bwPattern.MatchString(text):
			match := bwPattern.FindStringSubmatch(text)
			mbps, _ := strconv.Atoi(match[1])
			if strings.HasPrefix(strings.ToUpper(match[2]), "G") {
				mbps *= 1000
			}
			out.BandwidthMbps = mbps
			if strings.Contains(text, "不限流量") {
				out.Extra["traffic"] = "不限"
			}
		case strings.Contains(text, "流量不限") || strings.Contains(text, "不限流量"):
			out.Extra["traffic"] = "不限"
		case strings.Contains(text, "IPv4"):
			out.IPType = text
		default:
			notes = append(notes, text)
		}
	})
	if len(notes) > 0 {
		out.Extra["notes"] = strings.Join(notes, "；")
	}
	return out
}

// sizeMB "1 G" / "8T" / "512 M" 换算为 MB（1024 进位）。
func sizeMB(number, unit string) int {
	value, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0
	}
	switch strings.ToUpper(unit)[:1] {
	case "T":
		return int(value * 1024 * 1024)
	case "G":
		return int(value * 1024)
	default:
		return int(value)
	}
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
