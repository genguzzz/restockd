// Package netcup 适配 netcup（www.netcup.com）：自研 Nuxt 商店，目录监控 + 购物车干跑算价（order.go，不支持真实下单）。
//
//   - 目录：GET 商店页（默认 /en/server/vps，可加 /en/server/root-server 等），解析服务端渲染的
//     __NUXT_DATA__（devalue 格式）。每张套餐卡片的 productGroup.products 按「套餐 × 机房 × 合约期」
//     列出条目：{id, name:"VPS 500 G12.5 iv 12M AMS", price, minimumContractPeriod, fullUrl, availableToOrder, soldOut}。
//   - 同一套餐同一机房的不同合约期合并为一个商品（ID 如 vps-500-g12.5-iv-nue），各合约期作为价格周期；
//     页面价格是月单价，周期总价 = 月单价 × 合约月数（EUR，含税展示价）。
//   - 机房：NUE 纽伦堡、VIE 维也纳、AMS 阿姆斯特丹、MNZ 马纳萨斯、SIN 新加坡、EU（不指定机房，由 netcup 分配，价格更低）。
//   - 库存：任一合约期 availableToOrder 且未 soldOut 即有货；全部 soldOut 为缺货。站点不披露数量。
package netcup

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "netcup"

const (
	defaultBaseURL  = "https://www.netcup.com"
	defaultPages    = "/en/server/vps"
	defaultCurrency = "EUR"
	configPages     = "pages"
	configLocations = "locations"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "netcup",
		Description:     "www.netcup.com（Nuxt 商店）：解析商店页 __NUXT_DATA__，按套餐 × 机房监控库存与各合约期价格（EUR）；锁单只能干跑（加购物车、校验优惠码、算首期净价），真实下单需人工",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Coupon: true},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configPages, Label: "商店页面", Type: provider.FieldList, Default: defaultPages, Placeholder: "/en/server/vps, /en/server/root-server", Help: "要监控的商店页路径，逗号分隔；留空为 " + defaultPages},
			{Key: configLocations, Label: "只看这些机房", Type: provider.FieldList, Placeholder: "NUE, VIE, AMS, MNZ, SIN, EU", Help: "机房代码；留空表示全部"},
		},
	}
}

// Provider netcup 实现。
type Provider struct {
	baseURL   string
	pages     []string
	locations map[string]bool
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	pages := provider.SplitList(site.Config[configPages])
	if len(pages) == 0 {
		pages = []string{defaultPages}
	}
	for i, page := range pages {
		if !strings.HasPrefix(page, "/") && !strings.HasPrefix(page, "http") {
			pages[i] = "/" + page
		}
	}
	locations := map[string]bool{}
	for _, loc := range provider.SplitList(site.Config[configLocations]) {
		locations[strings.ToUpper(loc)] = true
	}
	return &Provider{
		baseURL:   strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/"),
		pages:     pages,
		locations: locations,
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 逐个商店页抓取并合并（同一商品出现在多个页面时只保留第一次）。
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
		items, err := p.ParsePage(resp.Body, page)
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

// variantPattern 拆分条目名 "VPS 500 G12.5 iv 12M AMS" → 套餐 "VPS 500 G12.5 iv"、合约 12 个月、机房 AMS。
var variantPattern = regexp.MustCompile(`^(.+?)\s+(\d+)M\s+([A-Z]{2,4})$`)

// rawEntry 一个「套餐 × 机房 × 合约期」条目。
type rawEntry struct {
	id        string
	base      string
	months    int
	location  string
	price     float64
	fullURL   string
	available bool
	soldOut   bool
}

// card 一张套餐卡片：标题、卖点（核数 / 内存 / 硬盘）与条目。
type card struct {
	title    string
	features []string
	entries  []rawEntry
}

// ParsePage 解析一个商店页面。page 为页面路径，用作商品组（如 /en/server/vps → vps）。
func (p *Provider) ParsePage(body []byte, page string) ([]domain.Product, error) {
	root, err := extractNuxtData(body)
	if err != nil {
		return nil, err
	}
	var cards []card
	collectCards(root, &cards)
	if len(cards) == 0 {
		return nil, fmt.Errorf("no product groups in __NUXT_DATA__")
	}
	group := pageGroup(page)
	groupLabel := groupTitle(group)
	now := time.Now().UTC()

	type key struct{ base, location string }
	index := map[key]int{}
	var products []domain.Product
	var entriesOf [][]rawEntry
	var cardOf []card
	seenEntry := map[string]bool{}
	for _, c := range cards {
		for _, entry := range c.entries {
			if seenEntry[entry.id] {
				continue
			}
			seenEntry[entry.id] = true
			if len(p.locations) > 0 && !p.locations[entry.location] {
				continue
			}
			k := key{entry.base, entry.location}
			i, ok := index[k]
			if !ok {
				i = len(products)
				index[k] = i
				products = append(products, domain.Product{})
				entriesOf = append(entriesOf, nil)
				cardOf = append(cardOf, c)
			} else if len(cardOf[i].features) == 0 && len(c.features) > 0 {
				cardOf[i] = c
			}
			entriesOf[i] = append(entriesOf[i], entry)
		}
	}
	for i := range products {
		products[i] = p.buildProduct(entriesOf[i], cardOf[i], group, groupLabel, now)
	}
	return products, nil
}

func (p *Provider) buildProduct(entries []rawEntry, c card, group, groupLabel string, now time.Time) domain.Product {
	sort.SliceStable(entries, func(a, b int) bool { return entries[a].months < entries[b].months })
	first := entries[0]
	city := locationCity(first.location)
	prod := domain.Product{
		ID:        productID(first.base, first.location),
		Group:     group,
		Category:  []string{groupLabel, cmp.Or(city, first.location)},
		Region:    locationRegion(first.location),
		Line:      groupLabel,
		Name:      first.base + " " + first.location,
		URL:       htmlutil.Resolve(p.baseURL+"/", first.fullURL),
		Specs:     parseFeatures(c.features),
		FetchedAt: now,
	}
	prod.Specs.Location = cmp.Or(city, first.location)

	var orderable, soldOut, closed []string
	seenCycle := map[domain.BillingCycle]bool{}
	for _, entry := range entries {
		term := strconv.Itoa(entry.months) + "M"
		switch {
		case entry.available && !entry.soldOut:
			orderable = append(orderable, term)
		case entry.soldOut:
			soldOut = append(soldOut, term)
		default:
			closed = append(closed, term)
		}
		cycle := termCycle(entry.months)
		if cycle == "" || seenCycle[cycle] || entry.price <= 0 {
			continue
		}
		seenCycle[cycle] = true
		cents := int64(math.Round(entry.price*100)) * int64(entry.months)
		prod.Prices = append(prod.Prices, domain.Price{
			Cycle:  cycle,
			Amount: domain.Money{Cents: cents, Currency: defaultCurrency},
			Setup:  domain.Money{Currency: defaultCurrency},
			RefID:  entry.id,
		})
	}
	switch {
	case len(orderable) > 0:
		prod.Stock = domain.Stock{Status: domain.StockIn}
		if len(soldOut) > 0 {
			prod.Stock.Reason = "sold out for " + strings.Join(soldOut, ", ")
		}
	case len(soldOut) > 0:
		zero := 0
		prod.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Sold out"}
	case len(closed) > 0:
		prod.Stock = domain.Stock{Status: domain.StockClosed, Reason: "not available to order"}
	default:
		prod.Stock = domain.Stock{Status: domain.StockUnknown}
	}
	return prod
}

// collectCards 深度遍历解码后的数据，找出所有带 productGroup.products 的节点（套餐卡片、对比表单元格）。
func collectCards(node any, out *[]card) {
	switch value := node.(type) {
	case map[string]any:
		if group, ok := value["productGroup"].(map[string]any); ok {
			if items, ok := group["products"].([]any); ok {
				c := card{title: stringField(value, "title")}
				if features, ok := value["features"].([]any); ok {
					for _, f := range features {
						if fm, ok := f.(map[string]any); ok {
							text := htmlutil.CleanText(stringField(fm, "highlightedText") + " " + stringField(fm, "description"))
							if text != "" {
								c.features = append(c.features, text)
							}
						}
					}
				}
				for _, item := range items {
					if entry, ok := parseEntry(item); ok {
						c.entries = append(c.entries, entry)
					}
				}
				if len(c.entries) > 0 {
					*out = append(*out, c)
				}
				return
			}
		}
		// map 遍历顺序不定：按键排序保证商品顺序稳定。
		keys := make([]string, 0, len(value))
		for k := range value {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			collectCards(value[k], out)
		}
	case []any:
		for _, item := range value {
			collectCards(item, out)
		}
	}
}

func parseEntry(node any) (rawEntry, bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return rawEntry{}, false
	}
	name := htmlutil.CleanText(stringField(m, "name"))
	match := variantPattern.FindStringSubmatch(name)
	if match == nil {
		return rawEntry{}, false
	}
	months, _ := strconv.Atoi(match[2])
	if period, ok := m["minimumContractPeriod"].(float64); ok && period > 0 {
		months = int(period)
	}
	price, _ := m["price"].(float64)
	available, _ := m["availableToOrder"].(bool)
	soldOut, _ := m["soldOut"].(bool)
	id := ""
	switch v := m["id"].(type) {
	case float64:
		id = strconv.FormatInt(int64(v), 10)
	case string:
		id = v
	}
	return rawEntry{
		id:        cmp.Or(id, name),
		base:      match[1],
		months:    months,
		location:  match[3],
		price:     price,
		fullURL:   stringField(m, "fullUrl"),
		available: available,
		soldOut:   soldOut,
	}, true
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

var (
	coresPattern = regexp.MustCompile(`(?i)(\d+)\s*(?:dedicated\s+)?v?cores?\b`)
	ramPattern   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB|MB)\s*(?:DDR\d\s*)?(?:ECC\s*)?RAM\b`)
	diskPattern  = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB)\s*(SSD|NVMe|HDD)\b`)
)

// parseFeatures 从卡片卖点（"2 vCore (x86)"、"4 GB RAM"、"64 GB SSD"、"2 dedicated cores"）提取规格。
func parseFeatures(features []string) domain.Specs {
	var specs domain.Specs
	for _, text := range features {
		switch {
		case coresPattern.MatchString(text) && specs.CPU == "":
			m := coresPattern.FindStringSubmatch(text)
			if strings.Contains(strings.ToLower(text), "dedicated") {
				specs.CPU = m[1] + " dedicated cores"
			} else {
				specs.CPU = m[1] + " vCore"
			}
		case ramPattern.MatchString(text) && specs.RAMMB == 0:
			m := ramPattern.FindStringSubmatch(text)
			specs.RAMMB = sizeMB(m[1], m[2])
		case diskPattern.MatchString(text) && specs.DiskGB == 0:
			m := diskPattern.FindStringSubmatch(text)
			specs.DiskGB = sizeMB(m[1], m[2]) / 1024
			if specs.Extra == nil {
				specs.Extra = map[string]string{}
			}
			specs.Extra["disk_type"] = m[3]
		case strings.Contains(strings.ToUpper(text), "EPYC") || strings.Contains(strings.ToUpper(text), "XEON"):
			if specs.Extra == nil {
				specs.Extra = map[string]string{}
			}
			specs.Extra["cpu_model"] = text
		}
	}
	return specs
}

func sizeMB(number, unit string) int {
	value, _ := strconv.ParseFloat(number, 64)
	switch strings.ToUpper(unit) {
	case "TB":
		return int(value * 1024 * 1024)
	case "GB":
		return int(value * 1024)
	default:
		return int(value)
	}
}

func termCycle(months int) domain.BillingCycle {
	switch months {
	case 1:
		return domain.CycleMonthly
	case 3:
		return domain.CycleQuarterly
	case 6:
		return domain.CycleSemiannually
	case 12:
		return domain.CycleAnnually
	case 24:
		return domain.CycleBiennially
	case 36:
		return domain.CycleTriennially
	default:
		return ""
	}
}

var locations = map[string]struct{ city, region string }{
	"NUE": {"Nuremberg", "德国 纽伦堡"},
	"VIE": {"Vienna", "奥地利 维也纳"},
	"AMS": {"Amsterdam", "荷兰 阿姆斯特丹"},
	"MNZ": {"Manassas", "美国 马纳萨斯"},
	"SIN": {"Singapore", "新加坡"},
	"EU":  {"EU (any)", "欧洲（不指定机房）"},
}

func locationCity(code string) string { return locations[code].city }

func locationRegion(code string) string {
	if loc, ok := locations[code]; ok {
		return loc.region
	}
	return code
}

var slugPattern = regexp.MustCompile(`[^a-z0-9.]+`)

func productID(base, location string) string {
	return strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(base+" "+location), "-"), "-")
}

// pageGroup 页面路径的最后一段作为商品组，如 /en/server/root-server → root-server。
func pageGroup(page string) string {
	page = strings.TrimRight(page, "/")
	if i := strings.IndexAny(page, "?#"); i >= 0 {
		page = page[:i]
	}
	if i := strings.LastIndex(page, "/"); i >= 0 {
		page = page[i+1:]
	}
	return cmp.Or(page, "server")
}

func groupTitle(group string) string {
	switch strings.ToLower(group) {
	case "vps":
		return "VPS"
	case "root-server":
		return "Root Server"
	}
	words := strings.Fields(strings.ReplaceAll(group, "-", " "))
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}
