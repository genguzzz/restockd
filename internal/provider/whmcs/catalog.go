// Package whmcs 通用 WHMCS 适配器：解析商品组页面（Lagom / standard_cart / twenty-one 主题，以及 v5 时代的
// cartbox 旧版模板）获取库存与价格，
// 按标准购物车流程（add → confproduct → 优惠码 → checkout）锁单，生成未支付订单与账单。
package whmcs

import (
	"cmp"
	"context"
	"fmt"
	"html"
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
const Kind = "whmcs"

const (
	configGroups   = "groups"
	configCurrency = "currency"
	configLocation = "location"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "WHMCS",
		Description:     "通用 WHMCS 站点（Lagom / standard_cart / twenty-one 主题及旧版 cartbox 模板），按商品组页面监控，购物车流程锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, Cancel: true, PayQR: true, ProductRefresh: true, IsolatedSessions: true},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchFlareSolverr,
		Captcha:         []solver.Kind{solver.KindRecaptchaV2, solver.KindTurnstile, solver.KindImage},
		ConfigFields: []provider.Field{
			{Key: configGroups, Label: "商品组", Type: provider.FieldList, Required: true, Placeholder: "cox-isp-vps", Help: "store/<组名> 中的组名或 cart.php?gid=<数字>，逗号或换行分隔"},
			{Key: configCurrency, Label: "默认货币", Type: provider.FieldText, Default: "USD", Help: "价格只写 $ 时按此货币解析"},
			{Key: configLocation, Label: "机房位置", Type: provider.FieldText, Help: "页面未标注时显示的位置"},
			{Key: configProbeAddStock, Label: "加购探测库存", Type: provider.FieldBool, Default: "false", Help: "商品组页不显示库存时（旧版 cartbox 模板），逐个请求 cart.php?a=add&pid=N 判断有无货；只探测关注中的商品和下方固定列表，其余显示未知"},
			{Key: configProbeProducts, Label: "固定探测商品", Type: provider.FieldList, Placeholder: "46, 108", Help: "无论是否关注都探测的商品 ID（pid），逗号分隔"},
			{Key: configProbeDelay, Label: "探测间隔（秒）", Type: provider.FieldText, Default: "3", Help: "两次加购探测之间的等待，站点对频繁请求敏感时调大"},
		},
	}
}

// Provider WHMCS 实现。
type Provider struct {
	baseURL  string
	groups   []string
	currency string
	location string
	// probe 加购探测库存（页面不显示库存的旧版模板用）。
	probe probeConfig

	mu sync.Mutex
	// checkoutCaptcha 最近见到的结算页验证码，锁单时据此提前求解。
	checkoutCaptcha *pageCaptcha
	// routeParam 站点未开 WHMCS 短网址（/store/... 404），改用 index.php?rp=/store/...。
	routeParam bool
	// lastProbe 最近的加购探测结果（pid → 结果），见 applyRecentProbes。
	lastProbe map[string]probeResult
	// loginPath 最近一次找到登录表单的路径，避免未开短网址的站点每次登录与重试都先吃一次 /login 404。
	loginPath string
	// portal tells whether the site runs its own front end instead of the WHMCS pages (see portal_order.go).
	portal portalState
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	groups := provider.SplitList(site.Config[configGroups])
	if len(groups) == 0 {
		return nil, fmt.Errorf("whmcs: config %q required", configGroups)
	}
	currency := site.Config[configCurrency]
	if currency == "" {
		currency = "USD"
	}
	probe, err := parseProbeConfig(site.Config)
	if err != nil {
		return nil, err
	}
	return &Provider{baseURL: strings.TrimRight(site.BaseURL, "/"), groups: groups, currency: currency, location: site.Config[configLocation], probe: probe}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// GroupURL 商品组页面地址：数字为 gid；slug 默认走短网址 /store/{slug}，站点没开短网址时走 index.php?rp=。
func (p *Provider) GroupURL(group string) string {
	if _, err := strconv.Atoi(group); err == nil {
		return p.baseURL + "/cart.php?gid=" + group
	}
	p.mu.Lock()
	routeParam := p.routeParam
	p.mu.Unlock()
	if routeParam {
		return p.baseURL + "/index.php?rp=/store/" + group
	}
	return p.baseURL + "/store/" + group
}

// useRouteParam 短网址 404 时切到 index.php?rp= 形式；返回是否发生了切换（已切过返回 false）。
func (p *Provider) useRouteParam(group string) bool {
	if _, err := strconv.Atoi(group); err == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routeParam {
		return false
	}
	p.routeParam = true
	return true
}

// Catalog 逐组抓取并合并。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var catalog domain.Catalog
	for _, group := range p.groups {
		products, err := p.fetchGroup(ctx, env, group)
		if err != nil {
			return domain.Catalog{}, err
		}
		catalog.Products = append(catalog.Products, products...)
	}
	// 整站目录主题每个商品组页都列出全部商品；pid 全站唯一，按 ID 去重保留第一次出现。
	catalog.Products = dedupeProducts(catalog.Products)
	if p.probe.enabled {
		p.probeStocks(ctx, env, catalog.Products, p.probeTargets(catalog.Products, env.Watched))
	}
	return catalog, nil
}

var _ provider.ProductRefresher = (*Provider)(nil)

// RefreshProduct 实现 provider.ProductRefresher：仅抓取该商品所属分组页面，
// 多分组 WHMCS 站点可避免拉取其余分组，同时保留卡片上的精确库存数、价格与规格。
// 开了加购探测且页面看不出库存时，再对这一个商品做一次加购探测。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	group := strings.TrimSpace(current.Group)
	if group == "" && len(p.groups) == 1 {
		group = p.groups[0]
	}
	if group == "" {
		return domain.Product{}, provider.ErrNotSupported
	}
	products, err := p.fetchGroup(ctx, env, group)
	if err != nil {
		return domain.Product{}, err
	}
	for i, prod := range products {
		if prod.ID == current.ID {
			if p.probe.enabled && prod.Stock.Status == domain.StockUnknown {
				p.probeStocks(ctx, env, products, []int{i})
			}
			return products[i], nil
		}
	}
	return domain.Product{}, provider.ErrNotSupported
}

// fetchGroup reads one group page. With stock probing on, an order button without a quantity proves nothing: such
// themes (AkkoCloud) show it on sold-out products too, so those products go through the probe.
func (p *Provider) fetchGroup(ctx context.Context, env provider.Env, group string) ([]domain.Product, error) {
	products, err := p.loadGroup(ctx, env, group)
	if p.probe.enabled {
		for i := range products {
			if stock := products[i].Stock; stock.Status == domain.StockIn && stock.Qty == nil {
				products[i].Stock = domain.Stock{Status: domain.StockUnknown, Reason: "not probed"}
			}
		}
	}
	return products, err
}

func (p *Provider) loadGroup(ctx context.Context, env provider.Env, group string) ([]domain.Product, error) {
	pageURL := p.GroupURL(group)
	session := env.Session
	resp, err := env.Client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound && p.useRouteParam(group) {
		pageURL = p.GroupURL(group)
		if resp, err = env.Client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: pageURL}); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if captcha, _, ok := detectAddonCaptcha(resp.Body, captchaCheckout); ok {
		p.rememberCheckoutCaptcha(captcha)
	}
	title := htmlutil.Title(resp.Body)
	if err := maintenanceError(title); err != nil {
		return nil, err
	}
	products, err := p.ParseGroup(resp.Body, group, pageURL)
	if err != nil {
		// 部分 WHMCS 站点（如 VPSNerds）带着上次的匿名 WHMCS* 会话 Cookie 访问商品组会渲染空白主内容，
		// 匿名监控时先去掉 WHMCS*/PHPSESSID Cookie（保留 cf_clearance）重试当前地址。
		if env.Account == nil && hasWHMCSCookie(session) && !looksNotFound(title) {
			if clean, sErr := throwawaySession(p.baseURL, session); sErr == nil {
				if retryResp, rErr := env.Client.Do(ctx, clean, &fetch.Request{Method: http.MethodGet, URL: pageURL}); rErr == nil && retryResp.StatusCode == http.StatusOK {
					if retryProducts, pErr := p.ParseGroup(retryResp.Body, group, pageURL); pErr == nil {
						return retryProducts, nil
					}
				}
			}
		}
		// 部分站点（如 FlareSolverr 下的 RackNerd）对未开短网址的 /store/<group> 返回 HTTP 200 的 404 页，
		// 仅看状态码切不到 index.php?rp=/store/<group>；遇到 404 标题或空页时也尝试切一次 routeParam。
		if p.useRouteParam(group) {
			return p.fetchGroup(ctx, env, group)
		}
		// 带上实际落地页与标题：跳转到登录 / 首页、质询页或改版都能一眼看出。
		return nil, fmt.Errorf("group %s: %w (got %s, title %q)", group, err, resp.URL, title)
	}
	return products, nil
}

func dedupeProducts(products []domain.Product) []domain.Product {
	seen := make(map[string]bool, len(products))
	out := products[:0]
	for _, product := range products {
		if seen[product.ID] {
			continue
		}
		seen[product.ID] = true
		out = append(out, product)
	}
	return out
}

func looksNotFound(title string) bool {
	lower := strings.ToLower(title)
	return strings.Contains(lower, "404") || strings.Contains(lower, "not found")
}

func hasWHMCSCookie(session *fetch.Session) bool {
	if session == nil {
		return false
	}
	for _, cookie := range session.Cookies() {
		name := strings.ToLower(cookie.Name)
		if name == "phpsessid" || strings.HasPrefix(name, "whmcs") {
			return true
		}
	}
	return false
}

// productIDPattern 商品卡片 id：standard_cart / Lagom 为 product<pid>；
// 部分整站目录主题（如 MoonVM 的 hostify_cart）为 productg<gid>-p<pid>-b<N>，此时 match[1] 为 gid。
var productIDPattern = regexp.MustCompile(`^product(?:g(\d+)-p)?(\d+)(?:-b\d+)?$`)

// ParseGroup 解析一个商品组页面。
func (p *Provider) ParseGroup(body []byte, group, pageURL string) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	groupTitle := parseGroupTitle(doc, group)
	var products []domain.Product
	doc.Find(`[id^="product"]`).Each(func(_ int, node *goquery.Selection) {
		match := productIDPattern.FindStringSubmatch(node.AttrOr("id", ""))
		if match == nil {
			return
		}
		category := groupTitle
		if match[1] != "" {
			// 带 gid 的卡片所在页面通常列出全部商品组，分类取卡片所在分区的标题。
			category = cmp.Or(htmlutil.CleanText(node.Closest("section").Find("h2, h3").First().Text()), groupTitle)
		}
		product := domain.Product{ID: match[2], Group: group, Category: []string{category}, FetchedAt: now, URL: pageURL}
		orderButton := node.Find("a.btn-order-now, [id$='-order-button'], .nhb-plan-cta a").First()
		// 旧版 standard_cart 卡片 id 是序号（product1、product2…），真实 pid 只在 cart.php?a=add&pid=N 按钮里；
		// 有 pid 时以它为准，否则多个商品组的序号会撞 ID，锁单也会加错商品。
		if pid := legacyPIDPattern.FindStringSubmatch(orderButton.AttrOr("href", "")); pid != nil {
			product.ID = pid[1]
		}
		product.Name = htmlutil.CleanText(node.Find(".package-title, .product-title, .nhb-plan-name, .plan-name, [id$='-name'], header span, h3, h4").First().Text())
		product.Prices = p.parsePrices(node)
		product.Specs = parseSpecs(node)
		parsedLocation := product.Specs.Location
		if product.Specs.Location == "" {
			product.Specs.Location = p.location
		}
		// 组 slug 兜底（japan-yokohama-softbank-biz-vps 这类组名本身带地区，而组标题与商品名不带）。
		product.Region = htmlutil.NormalizeRegion(parsedLocation, product.Name, category, p.location, group)
		product.Line = htmlutil.InferLine(product.Name, category, product.Specs.IPType, parsedLocation, p.location, group)
		product.Stock = parseStock(node)
		if href := orderButton.AttrOr("href", ""); href != "" && !strings.HasPrefix(href, "#") {
			product.URL = htmlutil.Resolve(pageURL, href)
		}
		if product.Name != "" {
			products = append(products, product)
		}
	})
	if len(products) == 0 && hasLegacyCart(doc) {
		products = p.parseLegacyGroup(doc, group, pageURL, now)
	}
	p.notePortal(len(products) == 0 && doc.Find(portalBadge).Length() > 0)
	if len(products) == 0 {
		products = p.parsePortalGroup(doc, group, pageURL, now)
	}
	if len(products) == 0 && doc.Find("form#frmProductDomain, #order-standard_cart, .products, .packages").Length() == 0 {
		return nil, fmt.Errorf("no products found on page")
	}
	return products, nil
}

var genericGroupTitle = regexp.MustCompile(`(?i)^(?:shopping\s*cart|cart|store|order|products?|购物车|購物車|商店)$`)

// parseGroupTitle 从 WHMCS 商品组页提取人类可读分类名（优先页面主标题 h1，再试 <title> 前缀，兜底用组 slug）。
func parseGroupTitle(doc *goquery.Document, fallback string) string {
	for _, selector := range []string{"h1.main-header-title", ".header-lined h1", ".cart-body h1", "#order-standard_cart h1", ".nhb-hero h1", "h1"} {
		if text := htmlutil.CleanText(doc.Find(selector).First().Text()); text != "" && !genericGroupTitle.MatchString(text) {
			return text
		}
	}
	if title := htmlutil.CleanText(doc.Find("title").First().Text()); title != "" {
		for _, sep := range []string{" - ", " | ", " — "} {
			if head, _, ok := strings.Cut(title, sep); ok {
				head = strings.TrimSpace(head)
				if head != "" && !genericGroupTitle.MatchString(head) {
					return head
				}
			}
		}
	}
	return fallback
}

func (p *Provider) parsePrices(node *goquery.Selection) []domain.Price {
	if prices := p.parseCyclePrices(node); len(prices) > 0 {
		return prices
	}
	amountText := node.Find(".price-amount, .price span.price, .product-pricing .price, .nhb-plan-price, .plan-price, [id$='-price']").First().Text()
	if strings.TrimSpace(amountText) == "" {
		amountText = node.Find(".product-pricing, .price").First().Text()
	}
	amount, ok := htmlutil.ParseMoney(amountText, p.currency)
	if !ok {
		return nil
	}
	cycleNode := node.Find(".price-cycle, .billing-cycle")
	cycleText := cycleNode.First().Text()
	if strings.TrimSpace(cycleText) == "" {
		cycleText = node.Find(".product-pricing, .nhb-plan-price, .plan-price, [id$='-price']").First().Text()
	}
	cycle := htmlutil.ParseCycle(cycleText)
	if cycle == "" {
		if cycleNode.Length() == 0 && node.Find(".price-starting-from").Length() == 0 && node.Find(".price-amount").Length() > 0 {
			cycle = domain.CycleOneTime
		} else {
			cycle = domain.CycleMonthly
		}
	}
	return []domain.Price{{Cycle: cycle, Amount: amount, Setup: domain.Money{Currency: amount.Currency}}}
}

// parseCyclePrices 卡片上逐周期列出的价格（每个周期一个 [data-cycle] 按钮 / 选项，内含金额与周期名）。
func (p *Provider) parseCyclePrices(node *goquery.Selection) []domain.Price {
	var prices []domain.Price
	seen := map[domain.BillingCycle]bool{}
	node.Find("[data-cycle]").Each(func(_ int, option *goquery.Selection) {
		cycle := cmp.Or(htmlutil.ParseCycle(option.AttrOr("data-cycle", "")), htmlutil.ParseCycle(option.Find(".billing-cycle, .price-cycle").Text()))
		amountText := option.Find(".pricing-price, .price-amount, .price").First().Text()
		amount, ok := htmlutil.ParseMoney(cmp.Or(strings.TrimSpace(amountText), option.Text()), p.currency)
		if cycle == "" || !ok || seen[cycle] {
			return
		}
		seen[cycle] = true
		prices = append(prices, domain.Price{Cycle: cycle, Amount: amount, Setup: domain.Money{Currency: amount.Currency}})
	})
	return prices
}

var (
	// 中文关键词前不能用 \b（RE2 的 \b 只认 ASCII 单词字符，"2 GB 内存" 会匹配失败）。
	ramPattern       = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(MB|GB|G|M)\b.*(?:\bRAM|\bMemory|内存)`)
	ramBarePattern   = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(MB|GB)\s*$`)
	diskPattern      = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB|G|T)\b.*(?:Storage|Disk|SSD|NVMe|HDD|硬盘)`)
	cpuPattern       = regexp.MustCompile(`(?i)(?:^|[^0-9A-Za-z.])(\d{1,3})\s*x?\s*(?:vCPU|vCores?|CPU|Cores?|核)`)
	bandwidthPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(Mbps|Gbps)`)
	trafficPattern   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(GB|TB)\b.*(?:Traffic|Transfer|Bandwidth|流量)`)
	ipv4Pattern      = regexp.MustCompile(`(?i)^(.*ipv4.*)$`)
	unlimitedPattern = regexp.MustCompile(`(?i)^(.*(?:unlimited.*traffic|traffic.*unlimited).*)$`)
	// 「标签：数值」「标签 | 数值」或「标签 数值」写法（中文主题常见：内存：512MB、RAM | 1.5 GB、月流量 2T、线路 美国 AT&T 家宽）。
	ramLabelPattern      = regexp.MustCompile(`(?i)^(?:内存|v?RAM|Memory)\s*(?:[：:|｜]\s*|\s+)(\d+(?:\.\d+)?)\s*(MB|GB|G|M)\b`)
	trafficLabelPattern  = regexp.MustCompile(`(?i)^(?:月?流量|Traffic|Transfer|Bandwidth Quota)\s*(?:[：:|｜]\s*|\s+)(\d+(?:\.\d+)?)\s*(GB|TB|G|T)\b`)
	locationLabelPattern = regexp.MustCompile(`(?i)^(?:位置|机房|地区|线路|Location|Datacenter)\s*(?:[：:|｜]\s*|\s+)(.+)$`)
	ipLabelPattern       = regexp.MustCompile(`(?i)^(?:IPv4|IP)\s*[：:|｜]\s*(.+)$`)
	// 旧版模板「SSD: 40 GB RAID-10」「CPU: 3x Intel Xeon」「Link speed: 1 Gigabit」。
	diskLabelPattern      = regexp.MustCompile(`(?i)^(?:SSD|NVMe|HDD|Disk|Storage|硬盘|磁盘)\s*[：:|｜]\s*(\d+(?:\.\d+)?)\s*(GB|TB|G|T)\b`)
	cpuLabelPattern       = regexp.MustCompile(`(?i)^(?:CPU|vCPU|Cores?|处理器)\s*[：:|｜]\s*(\d{1,3})\s*(?:x\b|vCPU|v?cores?|核|$)`)
	bandwidthLabelPattern = regexp.MustCompile(`(?i)^(?:Link\s*speed|Port(?:\s*speed)?|Uplink|带宽|端口)\s*[：:|｜]\s*(\d+(?:\.\d+)?)\s*(Gigabit|Gbps|Gbit|G|Megabit|Mbps|Mbit|M)\b`)
)

// specRule 一个规格字段的识别规则：字段未设置时依次试 patterns，第一个命中的交给 set 写入。
type specRule struct {
	patterns []*regexp.Regexp
	unset    func(specs *domain.Specs) bool
	set      func(specs *domain.Specs, match []string)
}

var specRules = []specRule{
	{
		patterns: []*regexp.Regexp{locationLabelPattern},
		unset:    func(s *domain.Specs) bool { return s.Location == "" },
		set:      func(s *domain.Specs, m []string) { s.Location = strings.TrimSpace(m[1]) },
	},
	{
		patterns: []*regexp.Regexp{ipLabelPattern, ipv4Pattern},
		unset:    func(s *domain.Specs) bool { return s.IPType == "" },
		set:      func(s *domain.Specs, m []string) { s.IPType = strings.TrimSpace(m[1]) },
	},
	{
		patterns: []*regexp.Regexp{ramLabelPattern, ramPattern, ramBarePattern},
		unset:    func(s *domain.Specs) bool { return s.RAMMB == 0 },
		set:      func(s *domain.Specs, m []string) { s.RAMMB = sizeMB(m[1], m[2]) },
	},
	{
		patterns: []*regexp.Regexp{trafficLabelPattern, trafficPattern},
		unset:    func(s *domain.Specs) bool { return s.TrafficGB == 0 },
		set:      func(s *domain.Specs, m []string) { s.TrafficGB = sizeGB(m[1], m[2]) },
	},
	{
		patterns: []*regexp.Regexp{diskLabelPattern, diskPattern},
		unset:    func(s *domain.Specs) bool { return s.DiskGB == 0 },
		set:      func(s *domain.Specs, m []string) { s.DiskGB = sizeGB(m[1], m[2]) },
	},
	{
		patterns: []*regexp.Regexp{cpuLabelPattern, cpuPattern},
		unset:    func(s *domain.Specs) bool { return s.CPU == "" },
		set:      func(s *domain.Specs, m []string) { s.CPU = m[1] },
	},
	{
		patterns: []*regexp.Regexp{bandwidthLabelPattern, bandwidthPattern},
		unset:    func(s *domain.Specs) bool { return s.BandwidthMbps == 0 },
		set: func(s *domain.Specs, m []string) {
			value, _ := strconv.ParseFloat(m[1], 64)
			if strings.HasPrefix(strings.ToUpper(m[2]), "G") {
				value *= 1000
			}
			s.BandwidthMbps = int(value)
		},
	},
	{
		patterns: []*regexp.Regexp{unlimitedPattern},
		unset:    func(s *domain.Specs) bool { return s.Extra["traffic"] == "" },
		set:      func(s *domain.Specs, m []string) { s.Extra["traffic"] = m[1] },
	},
}

// parseSpecs 从特性列表逐行识别规格：每行跑一遍所有未设置字段的规则（一行可含多项），都没命中的行进入 Extra。
func parseSpecs(node *goquery.Selection) domain.Specs {
	content, _ := node.Find(".package-content, .product-desc, .package-body, .nhb-plan-specs, .plan-specs, [id$='-description']").First().Html()
	return parseSpecsHTML(content)
}

// parseSpecsHTML 按行识别一段特性 HTML（<br> / li / p 分行）。
func parseSpecsHTML(content string) domain.Specs {
	specs := domain.Specs{Extra: map[string]string{}}
	extraIndex := 0
	for _, block := range linePattern.Split(content, -1) {
		for _, line := range strings.Split(stripTags(block), "\n") {
			text := htmlutil.CleanText(line)
			if text == "" {
				continue
			}
			matched := false
			for _, rule := range specRules {
				if !rule.unset(&specs) {
					continue
				}
				for _, pattern := range rule.patterns {
					if match := pattern.FindStringSubmatch(text); match != nil {
						rule.set(&specs, match)
						matched = true
						break
					}
				}
			}
			if !matched {
				extraIndex++
				specs.Extra["note"+strconv.Itoa(extraIndex)] = text
			}
		}
	}
	if len(specs.Extra) == 0 {
		specs.Extra = nil
	}
	return specs
}

var (
	tagPattern  = regexp.MustCompile(`<[^>]*>`)
	linePattern = regexp.MustCompile(`(?i)<br\s*/?>|</?(?:li|p|div|tr)[^>]*>`)
)

func stripTags(fragment string) string {
	return html.UnescapeString(tagPattern.ReplaceAllString(fragment, " "))
}

func sizeMB(value, unit string) int {
	number, _ := strconv.ParseFloat(value, 64)
	if strings.HasPrefix(strings.ToUpper(unit), "G") {
		number *= 1024
	}
	return int(number)
}

func sizeGB(value, unit string) int {
	number, _ := strconv.ParseFloat(value, 64)
	if strings.HasPrefix(strings.ToUpper(unit), "T") {
		number *= 1000
	}
	return int(number)
}

var (
	availablePattern       = regexp.MustCompile(`(?i)(\d+)\s*(available|可用|剩余|剩餘|in stock)`)
	availablePrefixPattern = regexp.MustCompile(`(?i)(?:仅剩|僅剩|剩余|剩餘|库存|庫存)\s*(\d+)`)
	// outOfStockPattern 缺货文案：商品卡片、加购页与下单错误共用。
	outOfStockPattern = regexp.MustCompile(`(?i)out of stock|currently unavailable|sold out|缺货|缺貨|售罄|库存不足|庫存不足`)
)

// parseStock 库存判断顺序：数量文本 → 卡片上的缺货文案（徽标 / 按钮）→ 下单按钮可用性 → 补货提醒链接。
// 缺货一律 Qty=0，便于前端与关注规则统一判断。
func parseStock(node *goquery.Selection) domain.Stock {
	zero := 0
	qtyText := htmlutil.CleanText(node.Find(".package-qty, .qty, .product-qty, .nhb-plan-state").First().Text())
	if match := availablePattern.FindStringSubmatch(qtyText); match != nil {
		qty, _ := strconv.Atoi(match[1])
		if qty == 0 {
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: qtyText}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty}
	}
	if match := availablePrefixPattern.FindStringSubmatch(qtyText); match != nil {
		qty, _ := strconv.Atoi(match[1])
		if qty == 0 {
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: qtyText}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty}
	}
	if match := outOfStockPattern.FindString(htmlutil.CleanText(node.Text())); match != "" {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(qtyText, match)}
	}
	// 未开库存控制的商品没有数量标签，只能看下单按钮：standard_cart 的 id 为 product<N>-order-button，
	// 友好 URL 主题链接是 /store/<组>/<商品> 而非 cart.php?a=add。
	button := node.Find("[id$='-order-button'], a.btn-order-now, a[href*='a=add'], .nhb-plan-cta a").First()
	if button.Length() > 0 {
		if button.HasClass("disabled") || button.Is("[disabled]") {
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "order button disabled"}
		}
		return domain.Stock{Status: domain.StockIn}
	}
	if node.Find("a[href*='restock'], a[href*='notify']").Length() > 0 {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "restock notifier"}
	}
	return domain.Stock{Status: domain.StockUnknown}
}
