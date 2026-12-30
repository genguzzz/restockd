// Package paymenter 适配 Paymenter（Laravel + Livewire）商店：/products/<分类> 页面。
//
//   - 分步选购商店（如 AetherCloud 的 aether-custom 扩展：商品组 → 国家 → 区域 → 套餐）：
//     GET 只渲染当前选中区域的套餐，其余区域经 Livewire 接口（POST <update uri>，带组件 snapshot 与 CSRF）
//     调用 setSelectedGroup / setSelectedCountry / setSelectedRegion 取得渲染结果；售罄区域同样可以调出套餐。
//     每个请求都基于 GET 拿到的初始 snapshot，互不依赖。
//   - 普通 Paymenter 分类页：按 /products/<分类>/<商品> 链接识别商品卡片，读取名称、价格与缺货提示。
//   - 登录（auth.go）：Livewire 组件 auth.login，登录页带 Turnstile（交 Solver 求解）。
//   - 下单（order.go）：普通商品页直接加购；分步商店清空购物车 → 选中套餐与系统 → 购物车改周期 / 优惠码 → checkout 生成未支付账单。
//     打开分步商店时站点会把默认套餐放进当前会话的购物车（匿名轮询不影响任何账号）。
package paymenter

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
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
		Description:     "Paymenter（Laravel/Livewire）商店分类页：支持分步选购商店（商品组 → 国家 → 区域 → 套餐，如 AetherCloud）与普通商品列表，监控库存与月付价格；均支持登录与锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true},
		Captcha:         []solver.Kind{solver.KindTurnstile},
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

	mu sync.Mutex
	// paths 分步商店里每个套餐所在的 商品组 / 国家 / 区域（Catalog 时记录，下单时据此选中套餐）。
	paths map[string]storePath
	// listed is the category of each product found on an ordinary category page.
	listed map[string]string
}

// storePath 分步商店里一个套餐的位置；ID 为空表示该层只有一个选项（无需选择）。
type storePath struct {
	category, group, country, region string
}

func (p *Provider) rememberPath(productID string, path storePath) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paths == nil {
		p.paths = map[string]storePath{}
	}
	p.paths[productID] = path
}

func (p *Provider) pathOf(productID string) (storePath, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	path, ok := p.paths[productID]
	return path, ok
}

func (p *Provider) rememberListed(productID, category string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listed == nil {
		p.listed = map[string]string{}
	}
	p.listed[productID] = category
}

func (p *Provider) categoryOf(productID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	category, ok := p.listed[productID]
	return category, ok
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
	products, hasCheckout := p.parseListing(doc, category, pageURL)
	if len(products) == 0 {
		return nil, fmt.Errorf("paymenter: no products found at %s (title %q)", pageURL, htmlutil.Title(resp.Body))
	}
	if !hasCheckout {
		// 页面上没有任何结账链接：可能整个分类售罄，也可能主题不显示结账按钮；逐个查看商品详情页的库存徽标
		for i := range products {
			if products[i].Stock.Reason != "" {
				continue
			}
			stock, err := p.fetchDetailStock(ctx, env, products[i].URL)
			if err != nil {
				return nil, fmt.Errorf("product %s: %w", products[i].ID, err)
			}
			products[i].Stock = stock
		}
	}
	return products, nil
}

// fetchDetailStock 读取商品详情页的库存徽标（"已售罄" / "Out of stock" / "有現貨" / "5 in stock"）。
func (p *Provider) fetchDetailStock(ctx context.Context, env provider.Env, pageURL string) (domain.Stock, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return domain.Stock{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Stock{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return domain.Stock{}, err
	}
	return parseDetailStock(doc.Selection), nil
}

// parseDetailStock 详情页里商品标题上方的库存徽标；没有售罄徽标即视为有货（不限库存的商品不显示徽标）。
func parseDetailStock(sel *goquery.Selection) domain.Stock {
	stock := domain.Stock{Status: domain.StockIn, Reason: "detail page"}
	sel.Find("main span").EachWithBreak(func(_ int, span *goquery.Selection) bool {
		text := htmlutil.CleanText(span.Text())
		if text == "" || len([]rune(text)) > 80 {
			return true
		}
		if soldOutPattern.MatchString(text) {
			zero := 0
			stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: text}
			return false
		}
		if m := qtyPattern.FindStringSubmatch(text); m != nil {
			if qty, err := strconv.Atoi(m[1]); err == nil {
				stock = domain.Stock{Status: domain.StockIn, Qty: &qty, Reason: text}
				if qty == 0 {
					stock.Status = domain.StockOut
				}
			}
		}
		return true
	})
	return stock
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

// livewireClient 基于 GET 页面里的分步商店组件 snapshot 调用 Livewire update 接口（每次都从初始 snapshot 出发）。
type livewireClient struct {
	page     livewirePage
	snapshot string
}

func (p *Provider) newLivewireClient(env provider.Env, doc *goquery.Document, body []byte, pageURL string) (*livewireClient, error) {
	snapshot := storeSnapshot(doc)
	if snapshot == "" {
		return nil, fmt.Errorf("paymenter: livewire store component snapshot not found")
	}
	return &livewireClient{page: p.livewirePageOf(env, doc, body, pageURL), snapshot: snapshot}, nil
}

// storeSnapshot 分步商店组件（最内层含区域 / 套餐卡片的 wire:snapshot 节点）的 snapshot。
func storeSnapshot(doc *goquery.Document) string {
	var snapshot string
	doc.Find("[wire\\:snapshot]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		if isStepStore(node) && node.Find("[wire\\:snapshot]").FilterFunction(func(_ int, child *goquery.Selection) bool { return isStepStore(child) }).Length() == 0 {
			snapshot = node.AttrOr("wire:snapshot", "")
			return false
		}
		return true
	})
	return snapshot
}

// call 以初始 snapshot 依次执行 calls，返回重新渲染的组件 HTML。
func (c *livewireClient) call(ctx context.Context, calls []livewireCall) (*goquery.Selection, error) {
	result, err := c.page.update(ctx, c.snapshot, nil, calls)
	if err != nil {
		return nil, err
	}
	if result.html == "" {
		return nil, fmt.Errorf("paymenter: livewire response without html")
	}
	doc, err := htmlutil.Parse([]byte(result.html))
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
					p.rememberPath(prod.ID, storePath{category: category, group: group.id, country: country.id, region: region.id})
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
	soldOutPattern = regexp.MustCompile(`(?i)sold\s*out|out\s*of\s*stock|unavailable|售罄|缺[货貨]|無貨|无货`)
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

// parsePlanStock 套餐状态徽标（Available / Low stock / Sold out）；先查售罄再查有货，避免特征标签（如 IPv6 Available）误判。
func parsePlanStock(card *goquery.Selection, regionSoldOut bool) domain.Stock {
	var soldText, inText string
	card.Find("span").Each(func(_ int, span *goquery.Selection) {
		text := htmlutil.CleanText(span.Text())
		if text == "" || len(text) >= 40 {
			return
		}
		if soldText == "" && soldOutPattern.MatchString(text) {
			soldText = text
		} else if inText == "" && inStockPattern.MatchString(text) {
			inText = text
		}
	})
	switch {
	case soldText != "":
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: soldText}
	case inText != "":
		stock := domain.Stock{Status: domain.StockIn, Reason: inText}
		if m := qtyPattern.FindStringSubmatch(inText); m != nil {
			if qty, err := strconv.Atoi(m[1]); err == nil {
				stock.Qty = &qty
				if qty == 0 {
					stock.Status = domain.StockOut
				}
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
// Paymenter 默认主题只给可购买的商品渲染 /products/<分类>/<商品>/checkout 链接：页面上只要出现过结账链接，
// 没有结账链接的卡片即视为售罄。hasCheckout 表示页面上是否出现过结账链接。
func (p *Provider) parseListing(doc *goquery.Document, category, pageURL string) (products []domain.Product, hasCheckout bool) {
	prefix := "/products/" + category + "/"
	now := time.Now().UTC()
	var out []domain.Product
	seen := map[string]bool{}
	checkout := map[string]bool{}
	doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		href := htmlutil.Resolve(p.baseURL+"/", a.AttrOr("href", ""))
		parsed, err := url.Parse(href)
		if err != nil || !strings.HasPrefix(parsed.Path, prefix) {
			return
		}
		slug := strings.Trim(strings.TrimPrefix(parsed.Path, prefix), "/")
		if base, ok := strings.CutSuffix(slug, "/checkout"); ok && base != "" && !strings.Contains(base, "/") {
			checkout[base] = true
			return
		}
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
				if qty == 0 {
					prod.Stock.Status = domain.StockOut
				}
			}
		}
		// 去掉商品名再找价格，避免名称里的数字（如 "Bromine 2445 £11.99"）被当成金额
		if priceText := moneyPattern.FindString(strings.Replace(text, name, "", 1)); priceText != "" {
			if money, ok := parseMoney(priceText, p.currency); ok {
				cycle := cmp.Or(htmlutil.ParseCycle(text), domain.CycleMonthly)
				prod.Prices = []domain.Price{{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}}}
			}
		}
		p.rememberListed(slug, category)
		out = append(out, prod)
	})
	out = append(out, p.parseUnlinkedSoldOut(doc, category, prefix, seen, now)...)
	if len(checkout) > 0 {
		for i := range out {
			if !checkout[out[i].ID] && out[i].Stock.Status != domain.StockOut {
				zero := 0
				out[i].Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "no checkout link"}
			}
		}
	}
	return out, len(checkout) > 0
}

// parseUnlinkedSoldOut 部分主题（BUG NET 的 BugMenter）给售罄商品渲染的卡片没有任何商品链接，只有标题、价格和售罄按钮。
// 卡片容器：从标题向上找到第一个带售罄字样的祖先，且标题是其中第一个标题、其中没有重复的同名标签（排除包住多张卡片的网格）、
// 也没有指向本分类商品的链接（有链接的卡片已由链接解析）。最后只保留最内层的卡片，避免分类标题把整个列表当成一张卡片。
// 商品 ID 按 Paymenter 的 Str::slug 规则由名称生成，与有链接时的 slug 一致。
func (p *Provider) parseUnlinkedSoldOut(doc *goquery.Document, category, prefix string, seen map[string]bool, now time.Time) []domain.Product {
	type candidate struct {
		card *goquery.Selection
		name string
	}
	var cands []candidate
	doc.Find("h1, h2, h3, h4").Each(func(_ int, h *goquery.Selection) {
		if h.Closest("nav, header, footer, aside").Length() > 0 {
			return
		}
		name := htmlutil.CleanText(h.Text())
		if name == "" {
			return
		}
		card := h.Parent()
		for card.Length() > 0 && goquery.NodeName(card) != "body" && !soldOutPattern.MatchString(card.Text()) {
			card = card.Parent()
		}
		if card.Length() == 0 || goquery.NodeName(card) == "body" {
			return
		}
		headings := card.Find("h1, h2, h3, h4")
		if headings.First().Get(0) != h.Get(0) {
			return
		}
		tags := map[string]bool{}
		dup := false
		headings.Each(func(_ int, x *goquery.Selection) {
			tag := goquery.NodeName(x)
			dup = dup || tags[tag]
			tags[tag] = true
		})
		if dup {
			return
		}
		linked := false
		card.Find("a[href]").EachWithBreak(func(_ int, a *goquery.Selection) bool {
			parsed, err := url.Parse(htmlutil.Resolve(p.baseURL+"/", a.AttrOr("href", "")))
			linked = err == nil && strings.HasPrefix(parsed.Path, prefix)
			return !linked
		})
		if linked {
			return
		}
		cands = append(cands, candidate{card: card, name: name})
	})
	var out []domain.Product
	for i, c := range cands {
		outer := false
		for j, other := range cands {
			if i != j && contains(c.card, other.card) {
				outer = true
				break
			}
		}
		slug := paymenterSlug(c.name)
		if outer || slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		text := htmlutil.CleanText(c.card.Text())
		zero := 0
		prod := domain.Product{
			ID:        slug,
			Group:     category,
			Category:  []string{category},
			Region:    htmlutil.NormalizeRegion(c.name),
			Line:      htmlutil.InferLine(c.name),
			Name:      c.name,
			URL:       p.baseURL + prefix + slug,
			FetchedAt: now,
			Stock:     domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Out of stock"},
		}
		// 价格优先取卡片里的价格标题（BugMenter 用 h3），描述里可能提到别的金额（"原 3.99 GBP 套餐"）
		priceText := ""
		c.card.Find("h1, h2, h3, h4").Slice(1, goquery.ToEnd).EachWithBreak(func(_ int, h *goquery.Selection) bool {
			priceText = moneyPattern.FindString(htmlutil.CleanText(h.Text()))
			return priceText == ""
		})
		if priceText == "" {
			priceText = moneyPattern.FindString(strings.Replace(text, c.name, "", 1))
		}
		if priceText != "" {
			if money, ok := parseMoney(priceText, p.currency); ok {
				cycle := cmp.Or(htmlutil.ParseCycle(text), domain.CycleMonthly)
				prod.Prices = []domain.Price{{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}}}
			}
		}
		p.rememberListed(slug, category)
		out = append(out, prod)
	}
	return out
}

// contains 判断 inner 是否是 outer 的后代。
func contains(outer, inner *goquery.Selection) bool {
	for n := inner.Nodes[0].Parent; n != nil; n = n.Parent {
		if n == outer.Nodes[0] {
			return true
		}
	}
	return false
}

// paymenterSlug 模仿 Laravel Str::slug：小写，下划线视作分隔符，去掉字母、数字、空白和连字符以外的字符（不补分隔符），
// 空白与连字符折叠成单个 "-"。例如 "Seattle VPS Mars(Billed Yearly)" → "seattle-vps-marsbilled-yearly"。
func paymenterSlug(name string) string {
	var b strings.Builder
	pendingSep := false
	for _, r := range strings.ToLower(strings.ReplaceAll(name, "@", " at ")) {
		switch {
		case r == '-' || r == '_' || unicode.IsSpace(r):
			pendingSep = b.Len() > 0
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			if pendingSep {
				b.WriteByte('-')
				pendingSep = false
			}
			b.WriteRune(r)
		}
	}
	return b.String()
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
