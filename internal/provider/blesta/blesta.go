// Package blesta 适配 Blesta 计费系统自带的 Order 插件（如 LowEndRack）：库存监控与自动锁单。
//
//   - 目录：GET /order/main/packages/<订单表单>/?group_id=N。未配置分组时先打开订单表单入口
//     （/order/main/index/<订单表单>，站点会跳到默认分组），再顺着页面上的 group_id 链接抓其它分组。
//   - 商品 ID：套餐第一个计费周期的 pricing_id（下拉框 option value，下单链接也用它）。
//   - 库存：套餐卡片带 sold-btn / 「Out of Stock」或计费周期下拉框被禁用即无货，否则有货；Blesta 不披露数量。
//   - 价格：下拉框 option 的 data-period（如 "1 Month @ "）与 data-display-price（如 "$3.99"）。
//   - 锁单（order.go）与登录（login.go）：支持托管账号密码自动登录（登录页带 reCAPTCHA v2 时走 Solver 或人工兜底），也兼容直接导入 Cookie。
//   - 订单页常有 Cloudflare 托管质询（LowEndRack 首页没有、/order/ 有），默认抓取方式为 FlareSolverr。
//     出口要设成直连：经代理（dmit）时 FlareSolverr 不带账号 Cookie，站点发的匿名会话会覆盖登录 Cookie（2026-12-10 实测）。
package blesta

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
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
const Kind = "blesta"

const (
	configOrderForm = "order_form"
	configGroups    = "groups"
	configCurrency  = "currency"
	configShortHost = "short_hostname"
	defaultForm     = "order"
	defaultCurrency = "USD"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "Blesta",
		Description:     "Blesta 计费系统自带 Order 插件（如 LowEndRack）：抓订单表单各分组的套餐、价格与有货状态，支持账号密码自动登录与自动锁单（登录页带 reCAPTCHA v2 时交给 Solver 或人工兜底）",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true},
		Captcha:         []solver.Kind{solver.KindRecaptchaV2},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchFlareSolverr,
		ConfigFields: []provider.Field{
			{Key: configOrderForm, Label: "订单表单", Type: provider.FieldText, Default: defaultForm, Placeholder: defaultForm, Help: "/order/main/packages/<订单表单>/ 中的名字，Blesta 默认是 order"},
			{Key: configGroups, Label: "只看这些分组", Type: provider.FieldList, Placeholder: "5", Help: "group_id 数字；留空则从订单表单入口自动发现全部分组"},
			{Key: configShortHost, Label: "短主机名", Type: provider.FieldBool, Default: "false", Help: "下单主机名不带域名（如 vps-1a2b3c）：VPS.Taxi 拒收带点的主机名；默认补成 xxx.example.com（LowEndRack 要完整域名）"},
			{Key: configCurrency, Label: "币种", Type: provider.FieldText, Default: defaultCurrency, Placeholder: defaultCurrency, Help: "价格没有币种标记时按这个币种记"},
		},
	}
}

// Provider Blesta 实现。
type Provider struct {
	baseURL  string
	form     string
	groups   []string
	currency string
	// shortHost 下单主机名用不带点的短名。
	shortHost bool

	mu sync.Mutex
	// groupByPricing pricing_id → group_id：下单要带 group_id，Catalog 时记下。
	groupByPricing map[string]string
	// idByName remembers "<group>/<name>" → product ID for templates that only show the ID while a plan is in stock.
	idByName map[string]string
}

var _ provider.Provider = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(site.BaseURL, "/")
	if baseURL == "" {
		return nil, fmt.Errorf("blesta: base_url is required")
	}
	groups := provider.SplitList(site.Config[configGroups])
	for _, group := range groups {
		if _, err := strconv.Atoi(group); err != nil {
			return nil, fmt.Errorf("blesta: group %q is not a numeric group_id", group)
		}
	}
	shortHost, _ := strconv.ParseBool(strings.TrimSpace(site.Config[configShortHost]))
	return &Provider{
		baseURL:   baseURL,
		shortHost: shortHost,
		form:      cmp.Or(strings.Trim(site.Config[configOrderForm], "/ "), defaultForm),
		groups:    groups,
		currency:  strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency)),

		groupByPricing: map[string]string{},
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// GroupURL 分组套餐页。
func (p *Provider) GroupURL(group string) string {
	return p.baseURL + "/order/main/packages/" + url.PathEscape(p.form) + "/?group_id=" + url.QueryEscape(group)
}

// Catalog 实现 provider.Provider：配置了分组就逐个抓；否则从订单表单入口开始，按页面上的 group_id 链接发现其余分组。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var products []domain.Product
	seen := map[string]bool{}
	add := func(items []domain.Product) {
		for _, item := range items {
			if item = p.identify(item); item.ID != "" && !seen[item.ID] {
				seen[item.ID] = true
				products = append(products, item)
			}
		}
	}
	queue := append([]string(nil), p.groups...)
	visited := map[string]bool{}
	if len(queue) == 0 {
		body, finalURL, err := p.fetchHTML(ctx, env, p.baseURL+"/order/main/index/"+url.PathEscape(p.form))
		if err != nil {
			return domain.Catalog{}, err
		}
		page, err := ParsePackages(body, finalURL, p.currency)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("order form %s: %w (got %s, title %q)", p.form, err, finalURL, htmlutil.Title(body))
		}
		visited[page.GroupID] = true
		add(page.Products)
		queue = page.Groups
	}
	for _, group := range queue {
		if visited[group] {
			continue
		}
		visited[group] = true
		pageURL := p.GroupURL(group)
		body, finalURL, err := p.fetchHTML(ctx, env, pageURL)
		if err != nil {
			return domain.Catalog{}, err
		}
		page, err := ParsePackages(body, finalURL, p.currency)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("group %s: %w (got %s, title %q)", group, err, finalURL, htmlutil.Title(body))
		}
		add(page.Products)
	}
	if len(products) == 0 {
		return domain.Catalog{}, fmt.Errorf("blesta: no packages found on order form %s", p.form)
	}
	p.rememberGroups(products)
	return domain.Catalog{Products: products}, nil
}

// identify completes a sold-out product that came without an ID, or remembers the ID of one that has it. An ID that was
// never seen stays empty: the product is left out until it is back in stock.
func (p *Provider) identify(product domain.Product) domain.Product {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := product.Group + "/" + product.Name
	if product.ID != "" {
		if p.idByName == nil {
			p.idByName = map[string]string{}
		}
		p.idByName[key] = product.ID
		return product
	}
	product.ID = p.idByName[key]
	for i := range product.Prices {
		product.Prices[i].RefID = product.ID
	}
	return product
}

func (p *Provider) fetchHTML(ctx context.Context, env provider.Env, pageURL string) ([]byte, string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	return resp.Body, cmp.Or(resp.URL, pageURL), nil
}

// PackagesPage 一个分组套餐页的解析结果。
type PackagesPage struct {
	GroupID  string
	Title    string
	Products []domain.Product
	// Groups 页面上链接到的其它分组 group_id（按出现顺序，不含当前分组）。
	Groups []string
}

var groupIDPattern = regexp.MustCompile(`[?&]group_id=(\d+)`)

// ParsePackages 解析分组套餐页；pageURL 为最终地址（跟随跳转后），用于取当前 group_id 与拼商品链接。
func ParsePackages(body []byte, pageURL, currency string) (PackagesPage, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return PackagesPage{}, err
	}
	var page PackagesPage
	if m := groupIDPattern.FindStringSubmatch(pageURL); m != nil {
		page.GroupID = m[1]
	}
	if page.GroupID == "" {
		page.GroupID = doc.Find(`input[name="group_id"]`).First().AttrOr("value", "")
	}
	page.Title = htmlutil.CleanText(doc.Find(".title h3, .section-title h3").First().Text())
	form := formLabel(pageURL)
	cards := doc.Find(".package-boxes .package")
	if plans := doc.Find("ul.vt-plans"); plans.Length() > 0 {
		cards = plans.Find("li.vt-plan")
		page.Title = htmlutil.CleanText(doc.Find("h1").First().Text())
	} else if cards.Length() == 0 {
		return PackagesPage{}, fmt.Errorf("no package cards")
	}
	cards.Each(func(_ int, card *goquery.Selection) {
		if card.Is("li.vt-plan") {
			if product, ok := parsePlan(card, page, pageURL, currency); ok {
				page.Products = append(page.Products, product)
			}
			return
		}
		if product, ok := parsePackage(card, page, pageURL, form, currency); ok {
			page.Products = append(page.Products, product)
		}
	})
	seen := map[string]bool{page.GroupID: true}
	doc.Find(`a[href*="group_id="]`).Each(func(_ int, a *goquery.Selection) {
		if m := groupIDPattern.FindStringSubmatch(a.AttrOr("href", "")); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			page.Groups = append(page.Groups, m[1])
		}
	})
	return page, nil
}

// formLabel 从 /order/main/packages/<form>/ 地址取订单表单名，取不到按默认值。
func formLabel(pageURL string) string {
	if u, err := url.Parse(pageURL); err == nil {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i, part := range parts {
			if part == "packages" && i+1 < len(parts) && parts[i+1] != "" {
				return parts[i+1]
			}
		}
	}
	return defaultForm
}

func parsePackage(card *goquery.Selection, page PackagesPage, pageURL, form, currency string) (domain.Product, bool) {
	name := htmlutil.CleanText(card.Find(".package-name h4, .card-header h4").First().Text())
	options := card.Find(`select[name="pricing_id"] option`)
	if name == "" || options.Length() == 0 {
		return domain.Product{}, false
	}
	var prices []domain.Price
	firstID := ""
	options.Each(func(_ int, option *goquery.Selection) {
		id := strings.TrimSpace(option.AttrOr("value", ""))
		if id == "" {
			return
		}
		if firstID == "" {
			firstID = id
		}
		period := cmp.Or(option.AttrOr("data-period", ""), option.Text())
		cycle := parseCycle(period)
		amount, ok := htmlutil.ParseMoney(cmp.Or(option.AttrOr("data-display-price", ""), option.Text()), currency)
		if cycle == "" || !ok {
			return
		}
		prices = append(prices, domain.Price{Cycle: cycle, Amount: amount, RefID: id})
	})
	if firstID == "" {
		return domain.Product{}, false
	}
	specs := parseSpecs(card)
	stock := domain.Stock{Status: domain.StockIn}
	if soldOut(card) {
		stock = domain.Stock{Status: domain.StockOut}
	}
	product := domain.Product{
		ID:       firstID,
		Group:    page.GroupID,
		Name:     name,
		URL:      htmlutil.Resolve(pageURL, "/order/config/index/"+url.PathEscape(form)+"/?group_id="+url.QueryEscape(page.GroupID)+"&pricing_id="+url.QueryEscape(firstID)),
		Specs:    specs,
		Prices:   prices,
		Stock:    stock,
		Region:   region(specs.Location),
		Category: nonEmpty(page.Title),
	}
	return product, true
}

var (
	pricingIDPattern = regexp.MustCompile(`[?&]pricing_id=(\d+)`)
	leftPattern      = regexp.MustCompile(`\d+`)
)

// parsePlan reads a card of VPS.Taxi's own template (since 2026-12): one price per card, the pricing ID only in the
// order link, and no link when sold out. Such a product comes back without an ID; Catalog fills in the one it
// remembers.
func parsePlan(card *goquery.Selection, page PackagesPage, pageURL, currency string) (domain.Product, bool) {
	name := htmlutil.CleanText(card.Find("h2, h3").First().Text())
	if name == "" {
		return domain.Product{}, false
	}
	specs := parseSpecs(card)
	product := domain.Product{Group: page.GroupID, Name: name, Specs: specs, Region: region(specs.Location), Category: nonEmpty(page.Title), URL: pageURL}
	if link := card.Find(`a[href*="pricing_id="]`).First(); link.Length() > 0 {
		href := link.AttrOr("href", "")
		product.ID = pricingIDPattern.FindStringSubmatch(href + "&pricing_id=0")[1]
		product.URL = htmlutil.Resolve(pageURL, href)
	}
	product.Stock = domain.Stock{Status: domain.StockIn}
	if card.HasClass("is-out") || product.ID == "" {
		zero := 0
		product.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero}
	} else if qty, err := strconv.Atoi(leftPattern.FindString(card.Find(".vt-stock").Text())); err == nil {
		product.Stock.Qty = &qty
	}
	price := htmlutil.CleanText(card.Find(".vt-plan-price").Text())
	amount, period, _ := strings.Cut(price, "/")
	if money, ok := htmlutil.ParseMoney(amount, currency); ok {
		if cycle := parseCycle("/" + period); cycle != "" {
			product.Prices = []domain.Price{{Cycle: cycle, Amount: money, RefID: product.ID}}
		}
	}
	return product, true
}

var periodPattern = regexp.MustCompile(`(?i)(\d+)\s*(month|year|个月|月|年)`)

// parseCycle Blesta 的计费周期写作「1 Month」「3 Months」「1 Year」（中文界面为「1 个月」「1 年」）；其它写法交给通用解析。
func parseCycle(period string) domain.BillingCycle {
	if m := periodPattern.FindStringSubmatch(period); m != nil {
		n, _ := strconv.Atoi(m[1])
		if strings.EqualFold(m[2], "year") || m[2] == "年" {
			n *= 12
		}
		switch n {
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
		}
		return ""
	}
	return htmlutil.ParseCycle(period)
}

// soldOut 卡片是否无货：Blesta 订单模板对无货套餐渲染 sold-btn「Out of Stock」并禁用计费周期下拉框。
func soldOut(card *goquery.Selection) bool {
	if card.Find(".sold-btn").Length() > 0 {
		return true
	}
	if _, disabled := card.Find(`select[name="pricing_id"]`).First().Attr("disabled"); disabled {
		return true
	}
	return strings.Contains(strings.ToLower(card.Text()), "out of stock")
}

var (
	numberPattern = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(TB|GB|MB|GBit|Gbit|Gbps|MBit|Mbit|Mbps)`)
	lineBreak     = regexp.MustCompile(`(?i)<br\s*/?>|\n`)
)

// parseSpecs 解析套餐卡片的配置：描述段落里「CPU: … / Memory: … / Hard Drive: … / Uplink: … / Location: …」形式的行，
// 以及定制模板常用的 <table> 行（<th>CPU</th><td>1 vCPU</td>）。都没有 Location 时，取描述段落里没有「标签:」的
// 一句（如「Los Angeles, USA · KVM VPS」）的第一段当地点。
func parseSpecs(card *goquery.Selection) domain.Specs {
	specs := domain.Specs{Extra: map[string]string{}}
	description := card.Find("p").First()
	html, _ := description.Html()
	for _, line := range lineBreak.Split(html, -1) {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(line))
		if err != nil {
			continue
		}
		if label, value, ok := strings.Cut(htmlutil.CleanText(doc.Text()), ":"); ok {
			addSpec(&specs, label, value)
		}
	}
	card.Find("table tr").Each(func(_ int, row *goquery.Selection) {
		addSpec(&specs, htmlutil.CleanText(row.Find("th").First().Text()), htmlutil.CleanText(row.Find("td").First().Text()))
	})
	if specs.Location == "" {
		if text := htmlutil.CleanText(description.Text()); text != "" && !strings.Contains(text, ":") {
			specs.Location = strings.TrimSpace(locationSeparator.Split(text, 2)[0])
		}
	}
	if len(specs.Extra) == 0 {
		specs.Extra = nil
	}
	return specs
}

var locationSeparator = regexp.MustCompile(`\s[·|•-]\s`)

// specKeys 配置标签（小写，含 Blesta 中文界面的译法）→ 配置项。
var specKeys = map[string]string{
	"cpu": "cpu", "处理器": "cpu",
	"memory": "ram", "ram": "ram", "内存": "ram",
	"hard drive": "disk", "disk": "disk", "storage": "disk", "ssd": "disk", "nvme": "disk", "hdd": "disk", "硬盘": "disk", "磁盘": "disk",
	"uplink": "bandwidth", "port": "bandwidth", "bandwidth": "bandwidth", "端口": "bandwidth", "带宽": "bandwidth",
	"traffic": "traffic", "transfer": "traffic", "流量": "traffic",
	"location": "location", "位置": "location", "地点": "location", "机房": "location",
}

// addSpec 把一条「标签: 值」配置写进 specs。
func addSpec(specs *domain.Specs, label, value string) {
	label, value = strings.TrimSpace(label), strings.TrimSpace(value)
	if label == "" || value == "" {
		return
	}
	key := specKeys[strings.ToLower(label)]
	if key == "" && strings.Contains(strings.ToLower(label), "drive") {
		key = "disk"
	}
	switch key {
	case "cpu":
		specs.CPU = value
	case "ram":
		specs.RAMMB = sizeMB(value)
	case "disk":
		specs.DiskGB = sizeMB(value) / 1024
	case "bandwidth":
		specs.BandwidthMbps = speedMbps(value)
	case "traffic":
		specs.TrafficGB = sizeMB(value) / 1024
	case "location":
		specs.Location = value
	}
	specs.Extra[label] = value
}

func sizeMB(value string) int {
	m := numberPattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToUpper(m[2]) {
	case "TB":
		return int(n * 1024 * 1024)
	case "GB":
		return int(n * 1024)
	case "MB":
		return int(n)
	}
	return 0
}

func speedMbps(value string) int {
	m := numberPattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	if strings.HasPrefix(strings.ToUpper(m[2]), "G") {
		return int(n * 1000)
	}
	if strings.HasPrefix(strings.ToUpper(m[2]), "M") {
		return int(n)
	}
	return 0
}

// usCities 规范化地区：Blesta 描述里的英文城市名 → 中文。未收录的原样保留英文。
var usCities = map[string]string{
	"houston": "休斯顿", "dallas": "达拉斯", "los angeles": "洛杉矶", "san jose": "圣何塞", "seattle": "西雅图",
	"new york": "纽约", "chicago": "芝加哥", "miami": "迈阿密", "atlanta": "亚特兰大", "kansas city": "堪萨斯城",
	"phoenix": "凤凰城", "las vegas": "拉斯维加斯", "ashburn": "阿什本", "buffalo": "布法罗",
}

var usStates = map[string]bool{
	"texas": true, "tx": true, "california": true, "ca": true, "washington": true, "wa": true, "new york": true, "ny": true,
	"illinois": true, "il": true, "florida": true, "fl": true, "georgia": true, "ga": true, "missouri": true, "mo": true,
	"arizona": true, "az": true, "nevada": true, "nv": true, "virginia": true, "va": true, "new jersey": true, "nj": true,
}

// region 美国「城市, 州」按 usCities 规范化；其它地点交给通用地区识别（如「Tokyo, Japan」→ 日本 东京）。
func region(location string) string {
	city, state, ok := strings.Cut(location, ",")
	if !ok {
		return htmlutil.NormalizeRegion(location)
	}
	city, state = strings.TrimSpace(city), strings.ToLower(strings.TrimSpace(state))
	if !usStates[state] && state != "usa" && state != "us" {
		return htmlutil.NormalizeRegion(location)
	}
	return "美国 " + cmp.Or(usCities[strings.ToLower(city)], city)
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}
