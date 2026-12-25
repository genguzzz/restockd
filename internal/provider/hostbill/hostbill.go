// Package hostbill 适配 HostBill 计费系统的购物车订单页（如 Cloudnium portal.cloudnium.net）：只做库存与价格监控。
//
//   - 目录：GET /cart/<分类 slug>/ 逐个分类抓商品卡片；未配置分类时先打开 /cart/，按页面上 cart/<slug>/ 链接自动发现。
//     站点没开友好网址（/cart/<slug>/ 404，如 ZgoVPS）时改走 index.php?/cart/<slug>/：base_url 写成 …/index.php? 直接启用，
//     或第一次 404 时自动切换。
//   - 商品卡片：.cart-product[data-value=<pid>]（2019 主题 onestep 订单页）；其它主题按 [data-value] / 单选框 name=id /
//     包住隐藏 input name=id 的加购表单（default 订单页，名称在 <strong>、价格在 select[name=cycle] 选项里）宽松识别。
//   - 库存：卡片带 outofstock class、.cart-product-outofstock-badge 或「Out of stock」文案即无货，否则有货；
//     页面写出「N available / N in stock」时记数量。HostBill 默认不披露数量。
//   - 价格：span.product-price.cycle-{m,q,s,a,b,t} 与同 class 的 span.product-cycle 周期名配对；
//     没有价格 span 时读 select[name=cycle] 的选项（value 为周期代码，文本如「$20.00 USD Quarterly」）。
//   - 商品链接：/?cmd=cart&action=add&id=<pid>（加入购物车入口，不登录不下单）。
//   - 登录与锁单见 login.go / order.go。
package hostbill

import (
	"cmp"
	"context"
	"errors"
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
const Kind = "hostbill"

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
		Name:            "HostBill",
		Description:     "HostBill 计费系统购物车（如 Cloudnium）：按 cart/<分类> 抓商品卡片的有货状态与各周期价格；账号密码登录，按默认配置加购物车、套优惠码并结算成未付款账单",
		Caps:            provider.Capabilities{Catalog: true, ProductRefresh: true, Order: true, Coupon: true, SessionCheck: true, Login: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		// 登录失败多次后 HostBill 加图片验证码（装了插件的站点换成 hCaptcha）。
		Captcha: []solver.Kind{solver.KindHCaptcha, solver.KindImage},
		ConfigFields: []provider.Field{
			{Key: configCategories, Label: "只看这些分类", Type: provider.FieldList, Placeholder: "los-angeles---kvm-vps, seattle-ipv6-vps", Help: "cart/<分类>/ 中的 slug；留空则从 /cart/ 页面上的分类链接自动发现全部分类（含托管 / 独服）"},
			{Key: configCurrency, Label: "币种", Type: provider.FieldText, Default: defaultCurrency, Placeholder: defaultCurrency, Help: "价格没有币种标记时按这个币种记"},
		},
	}
}

// Provider HostBill 实现。
type Provider struct {
	baseURL    string
	categories []string
	currency   string

	mu sync.Mutex
	// routeParam 站点没开友好网址：分类页走 index.php?/cart/<slug>/。
	routeParam bool
	// groups 商品 ID → 所在分类 slug（下单要在分类页上提交）。
	groups map[string]string
}

var (
	_ provider.Provider         = (*Provider)(nil)
	_ provider.ProductRefresher = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL, routeParam := splitRouteParam(site.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("hostbill: base_url is required")
	}
	var categories []string
	for _, item := range provider.SplitList(site.Config[configCategories]) {
		// 允许直接粘贴 cart/<slug>/ 或完整地址。
		if slug := categorySlug(item); slug != "" {
			categories = append(categories, slug)
		} else if slug := strings.Trim(item, "/ "); slug != "" {
			categories = append(categories, slug)
		}
	}
	return &Provider{
		baseURL:    baseURL,
		categories: categories,
		currency:   strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency)),
		groups:     map[string]string{},
		routeParam: routeParam,
	}, nil
}

// splitRouteParam base_url 以 index.php? / index.php 结尾时去掉它并启用 index.php?/ 路由。
func splitRouteParam(raw string) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	for _, suffix := range []string{"/index.php?", "/index.php"} {
		if trimmed, ok := strings.CutSuffix(base, suffix); ok {
			return strings.TrimRight(trimmed, "/"), true
		}
	}
	return base, false
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// CategoryURL 分类订单页；slug 为空时是 cart 首页。
func (p *Provider) CategoryURL(slug string) string {
	path := "/cart/"
	if slug != "" {
		path += url.PathEscape(slug) + "/"
	}
	return p.siteURL(path)
}

// siteURL applies the site's URL style to an absolute path.
func (p *Provider) siteURL(path string) string {
	p.mu.Lock()
	routeParam := p.routeParam
	p.mu.Unlock()
	if routeParam {
		return p.baseURL + "/index.php?" + path
	}
	return p.baseURL + path
}

// useRouteParam 友好网址 404 时切到 index.php?/ 路由；返回是否发生了切换（已切过返回 false）。
func (p *Provider) useRouteParam() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routeParam {
		return false
	}
	p.routeParam = true
	return true
}

// fetchCart 抓 cart 页；友好网址 404 时切到 index.php?/ 路由重试一次。
func (p *Provider) fetchCart(ctx context.Context, env provider.Env, slug string) ([]byte, string, error) {
	body, finalURL, err := p.fetchHTML(ctx, env, p.CategoryURL(slug))
	var httpErr *fetch.HTTPError
	if err != nil && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound && p.useRouteParam() {
		body, finalURL, err = p.fetchHTML(ctx, env, p.CategoryURL(slug))
	}
	return body, finalURL, err
}

// Catalog 实现 provider.Provider：配置了分类就逐个抓；否则先打开 /cart/ 发现全部分类。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	categories := p.categories
	var landing *Page
	if len(categories) == 0 {
		body, finalURL, err := p.fetchCart(ctx, env, "")
		if err != nil {
			return domain.Catalog{}, err
		}
		page, err := ParseCategory(body, categorySlug(finalURL), finalURL, p.currency)
		if err != nil {
			return domain.Catalog{}, err
		}
		landing = &page
		categories = page.Categories
		if len(categories) == 0 && page.Slug != "" {
			categories = []string{page.Slug}
		}
		if len(categories) == 0 {
			return domain.Catalog{}, fmt.Errorf("hostbill: no cart categories found at %s (title %q)", finalURL, htmlutil.Title(body))
		}
	}
	var products []domain.Product
	seen := map[string]bool{}
	for _, slug := range categories {
		var items []domain.Product
		if landing != nil && landing.Slug == slug && len(landing.Products) > 0 {
			items = landing.Products
		} else {
			page, err := p.fetchCategory(ctx, env, slug)
			if err != nil {
				// 自动发现分类时跳过没有商品卡片的空分类（如托管/联系页），避免中断整站轮询。
				if len(p.categories) == 0 && strings.Contains(err.Error(), "no product cards") {
					continue
				}
				return domain.Catalog{}, err
			}
			items = page.Products
		}
		for _, item := range items {
			if !seen[item.ID] {
				seen[item.ID] = true
				products = append(products, item)
			}
		}
	}
	if len(products) == 0 {
		return domain.Catalog{}, fmt.Errorf("hostbill: no products found in %d categories", len(categories))
	}
	p.rememberGroups(products)
	return domain.Catalog{Products: products}, nil
}

// RefreshProduct 实现 provider.ProductRefresher：只拉商品所在分类页。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	if strings.TrimSpace(current.Group) == "" {
		return domain.Product{}, provider.ErrNotSupported
	}
	page, err := p.fetchCategory(ctx, env, current.Group)
	if err != nil {
		return domain.Product{}, err
	}
	p.rememberGroups(page.Products)
	for _, item := range page.Products {
		if item.ID == current.ID {
			return item, nil
		}
	}
	return domain.Product{}, fmt.Errorf("hostbill: product %s no longer listed in category %s", current.ID, current.Group)
}

func (p *Provider) fetchCategory(ctx context.Context, env provider.Env, slug string) (Page, error) {
	body, finalURL, err := p.fetchCart(ctx, env, slug)
	if err != nil {
		return Page{}, err
	}
	page, err := ParseCategory(body, slug, finalURL, p.currency)
	if err != nil {
		return Page{}, fmt.Errorf("category %s: %w (got %s, title %q)", slug, err, finalURL, htmlutil.Title(body))
	}
	if len(page.Products) == 0 {
		return Page{}, fmt.Errorf("category %s: no product cards (got %s, title %q)", slug, finalURL, htmlutil.Title(body))
	}
	return page, nil
}

func (p *Provider) fetchHTML(ctx context.Context, env provider.Env, pageURL string) ([]byte, string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if title := strings.ToLower(htmlutil.Title(resp.Body)); strings.Contains(title, "maintenance") {
		return nil, "", fmt.Errorf("%w: %s", provider.ErrSiteMaintenance, htmlutil.Title(resp.Body))
	}
	return resp.Body, cmp.Or(resp.URL, pageURL), nil
}

// Page 一个分类订单页的解析结果。
type Page struct {
	Slug  string
	Title string
	// Categories 页面导航里链接到的全部分类 slug（按出现顺序去重，含当前分类）。
	Categories []string
	Products   []domain.Product
}

var categoryPathPattern = regexp.MustCompile(`(?:^|/)cart/([^/?#&]+)/?(?:$|[?#&])`)

// categorySlug 从 cart/<slug>/ 链接或地址取分类 slug；cart/ 本身、cart/default 等表单地址返回空。
func categorySlug(ref string) string {
	ref = strings.TrimSpace(ref)
	if u, err := url.Parse(ref); err == nil {
		ref = u.Path
		if u.RawQuery != "" {
			ref += "?" + u.RawQuery
		}
	}
	m := categoryPathPattern.FindStringSubmatch(ref)
	if m == nil {
		return ""
	}
	slug, err := url.PathUnescape(m[1])
	if err != nil || slug == "" || strings.EqualFold(slug, "default") {
		return ""
	}
	return slug
}

// ParseCategory 解析分类订单页；pageURL 为最终地址（跟随跳转后），用于拼商品链接（页面有 <base> 时以它为准）。
func ParseCategory(body []byte, slug, pageURL, currency string) (Page, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return Page{}, err
	}
	page := Page{Slug: slug}
	base := pageURL
	if href := strings.TrimSpace(doc.Find("base[href]").First().AttrOr("href", "")); href != "" {
		base = htmlutil.Resolve(pageURL, href)
	}

	labels := map[string]string{}
	seen := map[string]bool{}
	doc.Find(`a[href*="cart/"]`).Each(func(_ int, a *goquery.Selection) {
		s := categorySlug(a.AttrOr("href", ""))
		if s == "" {
			return
		}
		if label := htmlutil.CleanText(a.Text()); label != "" && labels[s] == "" {
			labels[s] = label
		}
		if !seen[s] {
			seen[s] = true
			page.Categories = append(page.Categories, s)
		}
	})
	heading := htmlutil.CleanText(doc.Find(".section-account-header h1, .orderpage h1, #orderpage h1").First().Text())
	page.Title = cmp.Or(labels[slug], selectedCategory(doc), heading, slug)

	cards := doc.Find(".cart-product[data-value]")
	if cards.Length() == 0 {
		// 其它主题：带 data-value 的商品块，或包住 name=id 单选框的商品块。
		cards = doc.Find(`[class*="product"][data-value]`)
	}
	if cards.Length() == 0 {
		doc.Find(`input[type="radio"][name="id"]`).Each(func(_ int, radio *goquery.Selection) {
			cards = cards.AddSelection(radio.Closest(`[class*="product"], .box, .card`))
		})
	}
	if cards.Length() == 0 {
		// default 订单页：每个商品一个加购表单（隐藏 input name=id + 周期下拉）。
		doc.Find(`form:has(input[type="hidden"][name="id"]):has(select[name="cycle"])`).Each(func(_ int, form *goquery.Selection) {
			cards = cards.AddSelection(form)
		})
	}
	cards.Each(func(_ int, card *goquery.Selection) {
		product, ok := parseCard(card, page, heading, base, currency)
		if ok {
			page.Products = append(page.Products, product)
		}
	})
	return page, nil
}

// selectedCategory 分类方块选择页（categories_boxes，如「Cloud KVM VPS → 东京 / 大阪…」）里当前选中的子分类：
// 方块上只有地点名，页面 <title> 提到它时（如「Amsterdam Mini KVM VPS」）用 <title>，否则用方块文字。
// 子分类页导航里没有指向自己的链接，页面大标题又是通用文案，不这样取分类名会全是「Setup your server…」。
func selectedCategory(doc *goquery.Document) string {
	label := htmlutil.CleanText(doc.Find(".cart-category.selected").First().Text())
	if label == "" {
		return ""
	}
	if title := htmlutil.CleanText(doc.Find("title").First().Text()); strings.Contains(strings.ToLower(title), strings.ToLower(label)) {
		return title
	}
	return label
}

func cardID(card *goquery.Selection) string {
	if id := strings.TrimSpace(card.AttrOr("data-value", "")); id != "" {
		return id
	}
	return strings.TrimSpace(card.Find(`input[name="id"]`).First().AttrOr("value", ""))
}

func parseCard(card *goquery.Selection, page Page, heading, base, currency string) (domain.Product, bool) {
	id := cardID(card)
	if _, err := strconv.Atoi(id); err != nil {
		return domain.Product{}, false
	}
	name := htmlutil.CleanText(card.Find("h4, h3, .product-name, .name, h5").First().Text())
	if name == "" {
		name = htmlutil.CleanText(card.Find("strong").First().Text())
	}
	if name == "" {
		return domain.Product{}, false
	}
	specs := parseSpecs(card)
	product := domain.Product{
		ID:        id,
		Group:     page.Slug,
		Category:  nonEmpty(page.Title),
		Name:      name,
		URL:       htmlutil.Resolve(base, "?cmd=cart&action=add&id="+url.QueryEscape(id)),
		Specs:     specs,
		Prices:    parsePrices(card, currency),
		Stock:     parseStock(card),
		FetchedAt: time.Now().UTC(),
	}
	product.Region = region(page.Title, page.Slug, heading, specs.Location, name)
	product.Line = htmlutil.InferLine(name, page.Title, heading)
	if product.Line == "" && (ipv6Pattern.MatchString(page.Slug+" "+page.Title+" "+name) || strings.EqualFold(specs.IPType, "IPv6")) {
		product.Line = "IPv6 Only"
	}
	return product, true
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// cycleCodes HostBill 周期代码（product-price / product-cycle 上的 cycle-X class）。
var cycleCodes = map[string]domain.BillingCycle{
	"m": domain.CycleMonthly, "q": domain.CycleQuarterly, "s": domain.CycleSemiannually,
	"a": domain.CycleAnnually, "b": domain.CycleBiennially, "t": domain.CycleTriennially,
}

func cycleClass(sel *goquery.Selection) string {
	for _, class := range strings.Fields(sel.AttrOr("class", "")) {
		if code, ok := strings.CutPrefix(class, "cycle-"); ok {
			return code
		}
	}
	return ""
}

// parsePrices 价格与周期按 cycle-X class 配对；没有周期代码时用同序的 product-cycle 文本识别。
func parsePrices(card *goquery.Selection, currency string) []domain.Price {
	labels := map[string]string{}
	var labelOrder []string
	card.Find(".product-cycle").Each(func(_ int, sel *goquery.Selection) {
		text := htmlutil.CleanText(sel.Text())
		labelOrder = append(labelOrder, text)
		if code := cycleClass(sel); code != "" {
			labels[code] = text
		}
	})
	var prices []domain.Price
	seen := map[domain.BillingCycle]bool{}
	card.Find(".product-price").Each(func(i int, sel *goquery.Selection) {
		amount, ok := htmlutil.ParseMoney(sel.Text(), currency)
		if !ok {
			return
		}
		code := cycleClass(sel)
		cycle := cycleCodes[code]
		if cycle == "" {
			label := labels[code]
			if label == "" && i < len(labelOrder) {
				label = labelOrder[i]
			}
			cycle = htmlutil.ParseCycle(label)
		}
		if cycle == "" || seen[cycle] {
			return
		}
		seen[cycle] = true
		prices = append(prices, domain.Price{Cycle: cycle, Amount: amount, RefID: code})
	})
	if len(prices) > 0 {
		return prices
	}
	// default 订单页：<select name="cycle"><option value="q">$20.00 USD Quarterly</option>…
	card.Find(`select[name="cycle"] option`).Each(func(_ int, option *goquery.Selection) {
		text := htmlutil.CleanText(option.Text())
		amount, ok := htmlutil.ParseMoney(text, currency)
		if !ok {
			return
		}
		code := strings.TrimSpace(option.AttrOr("value", ""))
		cycle := cycleCodes[code]
		if cycle == "" {
			cycle = htmlutil.ParseCycle(text)
		}
		if cycle == "" || seen[cycle] {
			return
		}
		seen[cycle] = true
		prices = append(prices, domain.Price{Cycle: cycle, Amount: amount, RefID: code})
	})
	return prices
}

var (
	qtyPattern        = regexp.MustCompile(`(?i)(\d+)\s*(?:available|in stock|left)`)
	outOfStockPattern = regexp.MustCompile(`(?i)out\s*of\s*stock|sold\s*out`)
)

// parseStock 无货优先看 outofstock class 与徽标，再看卡片文案；无货一律 Qty=0。
func parseStock(card *goquery.Selection) domain.Stock {
	zero := 0
	if card.HasClass("outofstock") || card.Find(".cart-product-outofstock-badge, .product-out-of-stock, .outofstock").Length() > 0 {
		return domain.Stock{Status: domain.StockOut, Qty: &zero}
	}
	text := htmlutil.CleanText(card.Text())
	if outOfStockPattern.MatchString(text) {
		return domain.Stock{Status: domain.StockOut, Qty: &zero}
	}
	if m := qtyPattern.FindStringSubmatch(text); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n == 0 {
			return domain.Stock{Status: domain.StockOut, Qty: &zero}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &n}
	}
	return domain.Stock{Status: domain.StockIn}
}

var (
	sizePattern  = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(TB|GB|MB)`)
	speedPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(G|M)(?:bps|bit|b/s)`)
	ipv6Pattern  = regexp.MustCompile(`(?i)ipv6`)
)

// parseSpecs 解析卡片里「标签 / 值」两列的规格行（2019 主题为 .row 下两个 .col-6）。
func parseSpecs(card *goquery.Selection) domain.Specs {
	specs := domain.Specs{Extra: map[string]string{}}
	card.Find(".row").Each(func(_ int, row *goquery.Selection) {
		cols := row.Children()
		if cols.Length() != 2 {
			return
		}
		label := htmlutil.CleanText(cols.Eq(0).Text())
		value := htmlutil.CleanText(cols.Eq(1).Text())
		if label == "" || value == "" {
			return
		}
		specs.Extra[label] = value
		key := strings.ToLower(label)
		switch {
		case strings.Contains(key, "processor") || key == "cpu model":
			specs.CPU = value
		case strings.Contains(key, "core") || key == "cpu" || key == "vcpu":
			specs.Extra["cores"] = value
		case strings.Contains(key, "memory") || key == "ram":
			specs.RAMMB = sizeMB(value)
		case strings.Contains(key, "storage") || strings.Contains(key, "disk"):
			specs.DiskGB = sizeMB(value) / 1000
		case strings.Contains(key, "bandwidth") || strings.Contains(key, "traffic") || strings.Contains(key, "transfer"):
			specs.TrafficGB = sizeMB(value) / 1000
		case strings.Contains(key, "uplink") || strings.Contains(key, "port"):
			specs.BandwidthMbps = speedMbps(value)
		case strings.Contains(key, "ip"):
			switch {
			case ipv6Pattern.MatchString(value) && !strings.Contains(strings.ToLower(value), "ipv4"):
				specs.IPType = "IPv6"
			case strings.Contains(strings.ToLower(value), "ipv4"):
				specs.IPType = "IPv4"
			}
		case strings.Contains(key, "location"):
			specs.Location = value
		}
	})
	if len(specs.Extra) == 0 {
		parseListSpecs(card, &specs)
	}
	// 处理器型号 + 核数合成 CPU 描述。
	if cores := specs.Extra["cores"]; cores != "" {
		delete(specs.Extra, "cores")
		specs.CPU = strings.TrimSpace(cores + " " + specs.CPU)
	}
	if len(specs.Extra) == 0 {
		specs.Extra = nil
	}
	return specs
}

var (
	// looseSizePattern 列表式规格里的容量（「10G NVMe SSD」「1.5T/Month」，单位可省略 B）。
	looseSizePattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(TB|GB|MB|T|G|M)\b`)
	corePattern      = regexp.MustCompile(`(?i)^\s*\d+\s*(?:v?cores?|vcpus?|cpus?)\b`)
	ramPattern       = regexp.MustCompile(`(?i)\bram\b|memory|内存`)
	diskPattern      = regexp.MustCompile(`(?i)ssd|nvme|hdd|disk|storage|硬盘`)
	trafficPattern   = regexp.MustCompile(`(?i)/\s*mo(?:nth)?\b|traffic|transfer|bandwidth|流量`)
	ipv4Pattern      = regexp.MustCompile(`(?i)ipv4`)
)

// parseListSpecs 解析 default 订单页描述里的 <li> 规格列表（「2 Cores Intel Xeon」「2 GB DDR4 RAM」「20G NVMe SSD」
// 「1 IPV4」「1T/Month/100Mbps」），每项按关键词归类，只填尚未识别的字段。
func parseListSpecs(card *goquery.Selection, specs *domain.Specs) {
	card.Find("li").Each(func(_ int, li *goquery.Selection) {
		text := htmlutil.CleanText(li.Text())
		switch {
		case text == "":
		case specs.CPU == "" && corePattern.MatchString(text):
			specs.CPU = text
		case specs.RAMMB == 0 && ramPattern.MatchString(text):
			specs.RAMMB = looseSizeMB(text)
		case specs.DiskGB == 0 && diskPattern.MatchString(text):
			specs.DiskGB = looseSizeMB(text) / 1000
		case specs.TrafficGB == 0 && trafficPattern.MatchString(text):
			specs.TrafficGB = looseSizeMB(text) / 1000
			if specs.BandwidthMbps == 0 {
				specs.BandwidthMbps = speedMbps(text)
			}
		case specs.IPType == "" && ipv6Pattern.MatchString(text) && !ipv4Pattern.MatchString(text):
			specs.IPType = "IPv6"
		case specs.IPType == "" && ipv4Pattern.MatchString(text):
			specs.IPType = "IPv4"
		}
	})
}

// looseSizeMB 同 sizeMB，但单位可省略 B（T/G/M）。
func looseSizeMB(value string) int {
	m := looseSizePattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToUpper(m[2][:1]) {
	case "T":
		return int(n * 1000 * 1000)
	case "G":
		return int(n * 1000)
	}
	return int(n)
}

// sizeMB 容量换算成 MB（十进制，与 whmcs 适配器一致：1 TB = 1000 GB）。
func sizeMB(value string) int {
	m := sizePattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToUpper(m[2]) {
	case "TB":
		return int(n * 1000 * 1000)
	case "GB":
		return int(n * 1000)
	}
	return int(n)
}

func speedMbps(value string) int {
	m := speedPattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	if strings.EqualFold(m[2], "G") {
		return int(n * 1000)
	}
	return int(n)
}

// extraRegions htmlutil.NormalizeRegion 未收录的城市（HostBill 商家多为北美小机房，xTom / V.PS 有欧洲与澳洲机房）。
var extraRegions = []struct {
	pattern *regexp.Regexp
	label   string
}{
	{regexp.MustCompile(`(?i)chicago|芝加哥`), "美国 芝加哥"},
	{regexp.MustCompile(`(?i)buffalo|布法罗`), "美国 布法罗"},
	{regexp.MustCompile(`(?i)phoenix|凤凰城`), "美国 凤凰城"},
	{regexp.MustCompile(`(?i)port[\s-]*edwards|wisconsin`), "美国 威斯康星"},
	{regexp.MustCompile(`(?i)irving`), "美国 得州"},
	{regexp.MustCompile(`(?i)toronto|多伦多`), "加拿大 多伦多"},
	{regexp.MustCompile(`(?i)montreal|蒙特利尔`), "加拿大 蒙特利尔"},
	{regexp.MustCompile(`(?i)d(?:ü|ue|u)sseldorf|杜塞尔多夫`), "德国 杜塞尔多夫"},
	{regexp.MustCompile(`(?i)warsaw|华沙`), "波兰 华沙"},
	{regexp.MustCompile(`(?i)tallinn|塔林`), "爱沙尼亚 塔林"},
	{regexp.MustCompile(`(?i)sydney|悉尼`), "澳大利亚 悉尼"},
}

// region 先用通用规则识别，未命中再查北美城市补充表；slug 里的连字符换成空格便于匹配。
func region(hints ...string) string {
	for i, hint := range hints {
		hints[i] = strings.ReplaceAll(hint, "-", " ")
	}
	for _, hint := range hints {
		for _, rule := range extraRegions {
			if rule.pattern.MatchString(hint) {
				return rule.label
			}
		}
		if label := htmlutil.NormalizeRegion(hint); label != "" {
			return label
		}
	}
	return ""
}
