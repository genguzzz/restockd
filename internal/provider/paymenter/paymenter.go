// Package paymenter 适配 Paymenter（Laravel + Livewire）商店：/products/<分类> 页面。
//
//   - 分步选购商店（如 AetherCloud 的 aether-custom 扩展：商品组 → 国家 → 区域 → 套餐）：
//     GET 只渲染当前选中区域的套餐，其余区域经 Livewire 接口（POST <update uri>，带组件 snapshot 与 CSRF）
//     调用 setSelectedGroup / setSelectedCountry / setSelectedRegion 取得渲染结果；售罄区域同样可以调出套餐。
//     每个请求都基于 GET 拿到的初始 snapshot，互不依赖。
//   - 普通 Paymenter 分类页：按 /products/<分类>/<商品> 链接识别商品卡片，读取名称、价格与缺货提示。
//   - 只做库存与价格监控，不支持登录与下单（打开分步商店时站点会把默认套餐放进匿名购物车，不影响任何账号）。
package paymenter

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"net/http"
	"net/url"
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
const Kind = "paymenter"

const (
	configCategories = "categories"
	configCurrency   = "currency"
	defaultCurrency  = "USD"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Paymenter",
		Description:     "Paymenter（Laravel/Livewire）商店分类页：支持分步选购商店（商品组 → 国家 → 区域 → 套餐，如 AetherCloud）与普通商品列表，监控库存与月付价格",
		Caps:            provider.Capabilities{Catalog: true},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configCategories, Label: "商品分类", Type: provider.FieldList, Required: true, Placeholder: "global", Help: "/products/<分类> 的 slug，可填多个"},
			{Key: configCurrency, Label: "默认货币", Type: provider.FieldText, Default: defaultCurrency, Help: "价格无法识别货币时使用"},
		},
	}
}

// Provider Paymenter 实现。
type Provider struct {
	baseURL    string
	categories []string
	currency   string
}

var _ provider.Provider = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(site.BaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("paymenter: base_url is required")
	}
	categories := provider.SplitList(site.Config[configCategories])
	if len(categories) == 0 {
		return nil, fmt.Errorf("paymenter: config %q is required", configCategories)
	}
	for i, category := range categories {
		categories[i] = strings.Trim(category, "/")
	}
	return &Provider{
		baseURL:    baseURL,
		categories: categories,
		currency:   strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency)),
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// CategoryURL 分类页地址。
func (p *Provider) CategoryURL(category string) string {
	return p.baseURL + "/products/" + category
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var products []domain.Product
	seen := map[string]bool{}
	for _, category := range p.categories {
		items, err := p.fetchCategory(ctx, env, category)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("category %s: %w", category, err)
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

func (p *Provider) fetchCategory(ctx context.Context, env provider.Env, category string) ([]domain.Product, error) {
	pageURL := p.CategoryURL(category)
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	if isStepStore(doc.Selection) {
		return p.walkStepStore(ctx, env, category, pageURL, doc, resp.Body)
	}
	products := p.parseListing(doc, category, pageURL)
	if len(products) == 0 {
		return nil, fmt.Errorf("paymenter: no products found at %s (title %q)", pageURL, htmlutil.Title(resp.Body))
	}
	return products, nil
}

// ---- 分步选购商店（Livewire） ----

// choice 分步商店的一个可选项（商品组 / 国家 / 区域）。
type choice struct {
	id      string
	name    string
	active  bool
	soldOut bool
}

// stepView 一次渲染的分步商店状态。
type stepView struct {
	groups    []choice
	countries []choice
	regions   []choice
	sel       *goquery.Selection
}

var (
	wireKeyPattern = regexp.MustCompile(`^store-(group|country|region|product)-card-(?:\d+-)*(\d+)$`)
	clickIDPattern = regexp.MustCompile(`setSelected(?:Group|Country|Region)\((\d+)\)`)
)

func isStepStore(sel *goquery.Selection) bool {
	found := false
	sel.Find("[wire\\:key]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		if m := wireKeyPattern.FindStringSubmatch(node.AttrOr("wire:key", "")); m != nil && (m[1] == "region" || m[1] == "product") {
			found = true
			return false
		}
		return true
	})
	return found
}

func parseStepView(sel *goquery.Selection) stepView {
	view := stepView{sel: sel}
	seen := map[string]bool{}
	sel.Find("[wire\\:key]").Each(func(_ int, node *goquery.Selection) {
		m := wireKeyPattern.FindStringSubmatch(node.AttrOr("wire:key", ""))
		if m == nil || m[1] == "product" {
			return
		}
		kind, id := m[1], m[2]
		if c := clickIDPattern.FindStringSubmatch(node.AttrOr("wire:click", "")); c != nil {
			id = c[1]
		}
		if seen[kind+id] {
			return
		}
		seen[kind+id] = true
		item := choice{id: id, active: node.HasClass("is-active")}
		item.name = htmlutil.CleanText(node.Find(".store-location-name").First().Text())
		if item.name == "" {
			item.name = htmlutil.CleanText(node.Text())
		}
		meta := strings.ToLower(htmlutil.CleanText(node.Find(".store-location-meta").Text()))
		_, disabled := node.Attr("disabled")
		item.soldOut = strings.Contains(meta, "sold out") || strings.Contains(meta, "out of stock") || (disabled && node.HasClass("is-disabled"))
		switch kind {
		case "group":
			view.groups = append(view.groups, item)
		case "country":
			view.countries = append(view.countries, item)
		case "region":
			view.regions = append(view.regions, item)
		}
	})
	return view
}

// livewireCall 一次组件方法调用。
type livewireCall struct {
	Path   string `json:"path"`
	Method string `json:"method"`
	Params []any  `json:"params"`
}

// livewireClient 基于 GET 页面里的组件 snapshot 调用 Livewire update 接口。
type livewireClient struct {
	env      provider.Env
	endpoint string
	csrf     string
	snapshot string
	referer  string
	origin   string
}

var (
	livewireURIPattern  = regexp.MustCompile(`"uri"\s*:\s*"([^"]+)"`)
	livewireCSRFPattern = regexp.MustCompile(`"csrf"\s*:\s*"([^"]+)"`)
)

func (p *Provider) newLivewireClient(env provider.Env, doc *goquery.Document, body []byte, pageURL string) (*livewireClient, error) {
	var snapshot string
	doc.Find("[wire\\:snapshot]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		if isStepStore(node) && node.Find("[wire\\:snapshot]").FilterFunction(func(_ int, child *goquery.Selection) bool { return isStepStore(child) }).Length() == 0 {
			snapshot = node.AttrOr("wire:snapshot", "")
			return false
		}
		return true
	})
	if snapshot == "" {
		return nil, fmt.Errorf("paymenter: livewire store component snapshot not found")
	}
	client := &livewireClient{env: env, snapshot: snapshot, referer: pageURL, origin: p.baseURL}
	// window.livewireScriptConfig = {"csrf":"…","uri":"https:\/\/host\/paymenter\/update",…}
	if m := livewireURIPattern.FindSubmatch(body); m != nil {
		client.endpoint = strings.ReplaceAll(string(m[1]), `\/`, "/")
	}
	client.endpoint = htmlutil.Resolve(p.baseURL+"/", cmp.Or(client.endpoint, "/livewire/update"))
	if m := livewireCSRFPattern.FindSubmatch(body); m != nil {
		client.csrf = string(m[1])
	}
	client.csrf = cmp.Or(client.csrf, doc.Find(`meta[name="csrf-token"]`).AttrOr("content", ""))
	return client, nil
}

type livewireResponse struct {
	Components []struct {
		Snapshot string `json:"snapshot"`
		Effects  struct {
			HTML string `json:"html"`
		} `json:"effects"`
	} `json:"components"`
}

// call 以初始 snapshot 依次执行 calls，返回重新渲染的组件 HTML。
func (c *livewireClient) call(ctx context.Context, calls []livewireCall) (*goquery.Selection, error) {
	payload, err := json.Marshal(map[string]any{
		"_token": c.csrf,
		"components": []map[string]any{{
			"snapshot": c.snapshot,
			"updates":  map[string]any{},
			"calls":    calls,
		}},
	})
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("X-Livewire", "1")
	header.Set("Accept", "application/json")
	header.Set("Referer", c.referer)
	header.Set("Origin", c.origin)
	if c.csrf != "" {
		header.Set("X-CSRF-TOKEN", c.csrf)
	}
	resp, err := c.env.Client.Do(ctx, c.env.Session, &fetch.Request{Method: http.MethodPost, URL: c.endpoint, Header: header, JSON: payload})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: c.endpoint}
	}
	var decoded livewireResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return nil, fmt.Errorf("paymenter: livewire response: %w", err)
	}
	if len(decoded.Components) == 0 || decoded.Components[0].Effects.HTML == "" {
		return nil, fmt.Errorf("paymenter: livewire response without html")
	}
	doc, err := htmlutil.Parse([]byte(decoded.Components[0].Effects.HTML))
	if err != nil {
		return nil, err
	}
	return doc.Selection, nil
}

// walkStepStore 遍历 商品组 → 国家 → 区域；已在当前渲染里选中的项不再请求。
func (p *Provider) walkStepStore(ctx context.Context, env provider.Env, category, pageURL string, doc *goquery.Document, body []byte) ([]domain.Product, error) {
	client, err := p.newLivewireClient(env, doc, body, pageURL)
	if err != nil {
		return nil, err
	}
	root := parseStepView(doc.Selection)
	render := func(base stepView, prefix []livewireCall, method string, item choice) (stepView, []livewireCall, error) {
		if item.id == "" || item.active {
			return base, prefix, nil
		}
		id, _ := strconv.Atoi(item.id)
		calls := append(append([]livewireCall(nil), prefix...), livewireCall{Method: method, Params: []any{id}})
		sel, err := client.call(ctx, calls)
		if err != nil {
			return stepView{}, nil, fmt.Errorf("%s(%s): %w", method, item.id, err)
		}
		return parseStepView(sel), calls, nil
	}
	orSingle := func(items []choice) []choice {
		if len(items) == 0 {
			return []choice{{}}
		}
		return items
	}

	var products []domain.Product
	seen := map[string]bool{}
	for _, group := range orSingle(root.groups) {
		groupView, groupCalls, err := render(root, nil, "setSelectedGroup", group)
		if err != nil {
			return nil, err
		}
		for _, country := range orSingle(groupView.countries) {
			countryView, countryCalls, err := render(groupView, groupCalls, "setSelectedCountry", country)
			if err != nil {
				return nil, err
			}
			for _, region := range orSingle(countryView.regions) {
				regionView, _, err := render(countryView, countryCalls, "setSelectedRegion", region)
				if err != nil {
					return nil, err
				}
				loc := location{group: group.name, country: country.name, region: region.name, regionSoldOut: region.soldOut}
				for _, prod := range p.parsePlans(regionView.sel, category, pageURL, loc) {
					if seen[prod.ID] {
						continue
					}
					seen[prod.ID] = true
					products = append(products, prod)
				}
			}
		}
	}
	return products, nil
}

// location 套餐所属的商品组 / 国家 / 区域。
type location struct {
	group, country, region string
	regionSoldOut          bool
}

var (
	soldOutPattern = regexp.MustCompile(`(?i)sold\s*out|out\s*of\s*stock|unavailable`)
	inStockPattern = regexp.MustCompile(`(?i)available|in\s*stock|low\s*stock|left`)
	qtyPattern     = regexp.MustCompile(`(?i)(\d+)\s*(?:left|in\s*stock|available)`)
	sizePattern    = regexp.MustCompile(`(?i)(\d+(?:[.,]\d+)?)\s*(T|G|M)B?`)
	speedPattern   = regexp.MustCompile(`(?i)(\d+(?:[.,]\d+)?)\s*(G|M)(?:bps|bit)?`)
	coresPattern   = regexp.MustCompile(`(?i)(\d+)\s*(?:v?cores?|v?cpus?|核)`)
)

// parsePlans 解析分步商店里当前区域的套餐卡片（wire:key="store-product-card-<pid>"）。
func (p *Provider) parsePlans(sel *goquery.Selection, category, pageURL string, loc location) []domain.Product {
	region := htmlutil.NormalizeRegion(loc.region)
	if region == "" {
		region = strings.TrimSpace(htmlutil.NormalizeRegion(loc.country) + " " + loc.region)
	}
	var categoryPath []string
	for _, part := range []string{loc.country, loc.region} {
		if part != "" {
			categoryPath = append(categoryPath, part)
		}
	}
	now := time.Now().UTC()
	var out []domain.Product
	sel.Find("[wire\\:key]").Each(func(_ int, card *goquery.Selection) {
		m := wireKeyPattern.FindStringSubmatch(card.AttrOr("wire:key", ""))
		if m == nil || m[1] != "product" {
			return
		}
		name := htmlutil.CleanText(card.Find(".aether-plan-title, h4, h3, h2").First().Text())
		if name == "" {
			return
		}
		prod := domain.Product{
			ID:        m[2],
			Group:     category,
			Category:  append([]string(nil), categoryPath...),
			Region:    region,
			Line:      loc.group,
			Name:      name,
			URL:       pageURL,
			FetchedAt: now,
		}
		labels, values := specPairs(card)
		var priceText string
		for i, label := range labels {
			if strings.EqualFold(label, "price") {
				priceText = values[i]
			}
		}
		if priceText == "" {
			priceText = htmlutil.CleanText(card.Find(".aether-plan-price, .price").First().Text())
		}
		prod.Specs = specsFrom(labels, values)
		prod.Specs.Location = cmp.Or(loc.region, loc.country)
		if money, ok := parseMoney(priceText, p.currency); ok {
			cycle := cmp.Or(htmlutil.ParseCycle(priceText), domain.CycleMonthly)
			prod.Prices = []domain.Price{{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}}}
		}
		prod.Stock = parsePlanStock(card, loc.regionSoldOut)
		out = append(out, prod)
	})
	return out
}

// specPairs 规格网格：先列出全部标签再列出全部取值（aether-spec-label / aether-spec-value）。
func specPairs(card *goquery.Selection) (labels, values []string) {
	card.Find(".aether-spec-label").Each(func(_ int, node *goquery.Selection) {
		labels = append(labels, htmlutil.CleanText(node.Text()))
	})
	card.Find(".aether-spec-value").Each(func(_ int, node *goquery.Selection) {
		values = append(values, htmlutil.CleanText(node.Text()))
	})
	if len(values) < len(labels) {
		labels = labels[:len(values)]
	}
	return labels, values[:len(labels)]
}

func specsFrom(labels, values []string) domain.Specs {
	var specs domain.Specs
	extra := map[string]string{}
	for i, label := range labels {
		value := values[i]
		switch strings.ToLower(label) {
		case "price":
		case "cpu", "cores", "vcpu":
			specs.CPU = value
			if m := coresPattern.FindStringSubmatch(value); m != nil {
				specs.CPU = m[1] + " vCPU"
			}
		case "memory", "ram":
			specs.RAMMB = sizeMB(value)
		case "storage", "disk":
			specs.DiskGB = sizeMB(value) / 1024
		case "network", "port", "bandwidth":
			if m := speedPattern.FindStringSubmatch(value); m != nil {
				n, _ := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
				if strings.EqualFold(m[2], "G") {
					n *= 1000
				}
				specs.BandwidthMbps = int(n)
			}
			extra[label] = value
		case "traffic", "transfer":
			specs.TrafficGB = sizeMB(value) / 1024
			extra[label] = value
		case "ip", "ips", "ip address":
			specs.IPType = value
		default:
			extra[label] = value
		}
	}
	if len(extra) > 0 {
		specs.Extra = extra
	}
	return specs
}

func sizeMB(value string) int {
	m := sizePattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
	switch strings.ToUpper(m[2]) {
	case "T":
		n *= 1024 * 1024
	case "G":
		n *= 1024
	}
	return int(n)
}

// parsePlanStock 套餐状态徽标（Available / Low stock / Sold out）。
func parsePlanStock(card *goquery.Selection, regionSoldOut bool) domain.Stock {
	var status string
	card.Find("span").EachWithBreak(func(_ int, span *goquery.Selection) bool {
		text := htmlutil.CleanText(span.Text())
		if text != "" && len(text) < 40 && (soldOutPattern.MatchString(text) || inStockPattern.MatchString(text)) {
			status = text
			return false
		}
		return true
	})
	switch {
	case soldOutPattern.MatchString(status):
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: status}
	case inStockPattern.MatchString(status):
		stock := domain.Stock{Status: domain.StockIn, Reason: status}
		if m := qtyPattern.FindStringSubmatch(status); m != nil {
			if qty, err := strconv.Atoi(m[1]); err == nil {
				stock.Qty = &qty
			}
		}
		return stock
	case regionSoldOut:
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "region sold out"}
	}
	if _, clickable := card.Attr("wire:click"); clickable {
		return domain.Stock{Status: domain.StockIn}
	}
	return domain.Stock{Status: domain.StockUnknown}
}

// ---- 普通 Paymenter 分类页 ----

// parseListing 普通分类页：每个 /products/<分类>/<商品> 链接对应一张商品卡片。
func (p *Provider) parseListing(doc *goquery.Document, category, pageURL string) []domain.Product {
	prefix := "/products/" + category + "/"
	now := time.Now().UTC()
	var out []domain.Product
	seen := map[string]bool{}
	doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		href := htmlutil.Resolve(p.baseURL+"/", a.AttrOr("href", ""))
		parsed, err := url.Parse(href)
		if err != nil || !strings.HasPrefix(parsed.Path, prefix) {
			return
		}
		slug := strings.Trim(strings.TrimPrefix(parsed.Path, prefix), "/")
		if slug == "" || strings.Contains(slug, "/") || seen[slug] {
			return
		}
		// 向上找到包含标题的卡片容器
		card := a.Parent()
		for card.Length() > 0 && card.Find("h1, h2, h3, h4").Length() == 0 {
			card = card.Parent()
		}
		if card.Length() == 0 {
			return
		}
		name := htmlutil.CleanText(card.Find("h1, h2, h3, h4").First().Text())
		if name == "" {
			return
		}
		seen[slug] = true
		text := htmlutil.CleanText(card.Text())
		prod := domain.Product{
			ID:        slug,
			Group:     category,
			Category:  []string{category},
			Region:    htmlutil.NormalizeRegion(name),
			Line:      htmlutil.InferLine(name),
			Name:      name,
			URL:       href,
			FetchedAt: now,
			Stock:     domain.Stock{Status: domain.StockIn},
		}
		if soldOutPattern.MatchString(text) {
			zero := 0
			prod.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Out of stock"}
		} else if m := qtyPattern.FindStringSubmatch(text); m != nil {
			if qty, err := strconv.Atoi(m[1]); err == nil {
				prod.Stock.Qty = &qty
			}
		}
		if priceText := moneyPattern.FindString(text); priceText != "" {
			if money, ok := parseMoney(priceText, p.currency); ok {
				cycle := cmp.Or(htmlutil.ParseCycle(text), domain.CycleMonthly)
				prod.Prices = []domain.Price{{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}}}
			}
		}
		out = append(out, prod)
	})
	return out
}

var (
	moneyPattern  = regexp.MustCompile(`(?:[$€£¥]|\b(?:USD|EUR|GBP|CAD|AUD|CNY|HKD|JPY|SGD)\s?)\s?\d[\d.,]*|\d[\d.,]*\s?(?:[$€£¥]|(?:USD|EUR|GBP|CAD|AUD|CNY|HKD|JPY|SGD)\b)`)
	numberPattern = regexp.MustCompile(`\d[\d.,\s]*\d|\d`)
)

// parseMoney 兼容 Paymenter 的货币格式（"$4,00" 逗号小数、"1.000,00"、"$1,234.56"）。
func parseMoney(text, fallbackCurrency string) (domain.Money, bool) {
	text = html.UnescapeString(strings.TrimSpace(text))
	raw := numberPattern.FindString(text)
	if raw == "" {
		return domain.Money{}, false
	}
	raw = strings.ReplaceAll(raw, " ", "")
	lastComma, lastDot := strings.LastIndex(raw, ","), strings.LastIndex(raw, ".")
	decimalSep := ""
	switch {
	case lastComma > lastDot && len(raw)-lastComma-1 != 3:
		decimalSep = ","
	case lastDot > lastComma && len(raw)-lastDot-1 != 3:
		decimalSep = "."
	case lastComma >= 0 && lastDot >= 0:
		// 两种分隔符都有：靠后的是小数点
		if lastComma > lastDot {
			decimalSep = ","
		} else {
			decimalSep = "."
		}
	}
	intPart, fracPart := raw, ""
	if decimalSep != "" {
		idx := strings.LastIndex(raw, decimalSep)
		intPart, fracPart = raw[:idx], raw[idx+1:]
	}
	intPart = strings.NewReplacer(",", "", ".", "").Replace(intPart)
	number, err := strconv.ParseFloat(intPart+"."+cmp.Or(fracPart, "0"), 64)
	if err != nil {
		return domain.Money{}, false
	}
	currency := fallbackCurrency
	if detected, ok := htmlutil.ParseMoney(text, fallbackCurrency); ok {
		currency = detected.Currency
	}
	return domain.Money{Cents: int64(math.Round(number * 100)), Currency: currency}, true
}
