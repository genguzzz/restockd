// Package dmit 适配 DMIT（dmit.io）：基于定制 WHMCS 购物车主题 dmit_cart_2020。
//
//   - 目录：单次 GET /cart.php?language=english 返回全部机房（LAX / HKG / TYO）、代际（AS3 / AN4 / AN5）与线路
//     （Pro / EB / T1）的商品、价格、规格与库存状态；可选通过 extra_pids 探测未列在 cart.php 的特价 PID。
//   - 登录：GET /clientarea.php → POST /dologin.php（无验证码），会话保存在 WHMCS Cookie 中。
//   - 锁单：标准 WHMCS 购物车流程，配置页需填 #dmitSshKey（OpenSSH 公钥），结算页带 Cloudflare Turnstile。
//   - 站点受 Cloudflare 托管质询保护，默认抓取方式为 FlareSolverr。
package dmit

import (
	"cmp"
	"context"
	"fmt"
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
const Kind = "dmit"

const (
	defaultBaseURL = "https://www.dmit.io"
	configRegions  = "regions"
	configNetworks = "networks"
	configExtraPID = "extra_pids"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "DMIT",
		Description:     "dmit.io（定制 WHMCS 购物车 dmit_cart_2020）：单次抓取全量机房 / 线路库存与规格，支持额外特价 PID、账号密码登录与自动锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, Cancel: true, PayQR: true, ProductRefresh: true},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchFlareSolverr,
		Captcha:         []solver.Kind{solver.KindTurnstile},
		ConfigFields: []provider.Field{
			{Key: configRegions, Label: "只看这些机房", Type: provider.FieldList, Placeholder: "LAX, HKG, TYO", Help: "按城市名或简称过滤（如 Los Angeles / LAX、Hong Kong / HKG、Tokyo / TYO），留空表示全部"},
			{Key: configNetworks, Label: "只看这些线路", Type: provider.FieldList, Placeholder: "Pro, EB, T1", Help: "按线路过滤（Pro / Premium、EB / Eyeball、T1 / Tier 1），留空表示全部"},
			{Key: configExtraPID, Label: "额外特价 PID", Type: provider.FieldList, Placeholder: "183:LAX.Pro.WEE, 186:LAX.Pro.MALIBU, 188:LAX.EB.WEE, 218:LAX.EB.CORONA", Help: "已内置 183:LAX.Pro.WEE / 186:LAX.Pro.MALIBU / 188:LAX.EB.WEE / 218:LAX.EB.CORONA；此处可追加其它未列在 cart.php 的隐藏特价 PID（格式 pid 或 pid:名称），每个额外 PID 会多一次请求"},
		},
	}
}

type extraPID struct {
	id   string
	name string
}

// 内置常见未列在 cart.php 的 DMIT 隐藏特价 PID；与站点配置 extra_pids 合并去重（站点配置可追加或覆盖名称）。
var builtinExtraPIDs = []extraPID{
	{id: "183", name: "LAX.Pro.WEE"},
	{id: "186", name: "LAX.Pro.MALIBU"},
	{id: "188", name: "LAX.EB.WEE"},
	{id: "218", name: "LAX.EB.CORONA"},
}

// Provider DMIT 实现。
type Provider struct {
	baseURL   string
	regions   map[string]bool
	networks  map[string]bool
	extraPIDs []extraPID

	mu              sync.Mutex
	checkoutSiteKey string
}

var _ provider.ProductRefresher = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/")
	regions := map[string]bool{}
	for _, r := range provider.SplitList(site.Config[configRegions]) {
		regions[normalizeRegion(r)] = true
	}
	networks := map[string]bool{}
	for _, n := range provider.SplitList(site.Config[configNetworks]) {
		networks[normalizeNetwork(n)] = true
	}
	extras := make([]extraPID, 0, len(builtinExtraPIDs))
	extraIndex := make(map[string]int, len(builtinExtraPIDs))
	for _, b := range builtinExtraPIDs {
		extraIndex[b.id] = len(extras)
		extras = append(extras, b)
	}
	for _, item := range provider.SplitList(site.Config[configExtraPID]) {
		pid, name, _ := strings.Cut(item, ":")
		pid = strings.TrimSpace(pid)
		name = strings.TrimSpace(name)
		if pid == "" {
			continue
		}
		if _, err := strconv.Atoi(pid); err != nil {
			return nil, fmt.Errorf("dmit: invalid extra pid %q", item)
		}
		if idx, exists := extraIndex[pid]; exists {
			if name != "" {
				extras[idx].name = name
			}
			continue
		}
		extraIndex[pid] = len(extras)
		extras = append(extras, extraPID{id: pid, name: name})
	}
	return &Provider{baseURL: baseURL, regions: regions, networks: networks, extraPIDs: extras}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 抓取 DMIT 全量商品目录；如配置了 extra_pids 则逐个探测未出现在目录里的特价 PID。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	pageURL := p.baseURL + "/cart.php?language=english"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	title := htmlutil.Title(resp.Body)
	if err := maintenanceError(title); err != nil {
		return domain.Catalog{}, err
	}
	products, err := p.ParseCart(resp.Body, pageURL)
	if err != nil {
		return domain.Catalog{}, fmt.Errorf("cart: %w (got %s, title %q)", err, resp.URL, title)
	}
	seen := make(map[string]bool, len(products))
	for _, prod := range products {
		seen[prod.ID] = true
	}
	for _, extra := range p.extraPIDs {
		if seen[extra.id] {
			continue
		}
		prod, err := p.probeExtraPID(ctx, env, extra)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("extra pid %s: %w", extra.id, err)
		}
		products = append(products, prod)
	}
	return domain.Catalog{Products: products, Gateways: []string{"stripe_next", "antom_alipay_cn", "banktransfer"}}, nil
}

type gidMeta struct {
	city       string
	country    string
	network    string
	networkLbl string
	generation string
}

// ParseCart 解析 DMIT dmit_cart_2020 购物车页面。
func (p *Provider) ParseCart(body []byte, pageURL string) ([]domain.Product, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	metas := parseGIDMeta(doc)
	now := time.Now().UTC()
	var products []domain.Product
	doc.Find(".cart-products-item").Each(func(_ int, item *goquery.Selection) {
		box := item.Find(".cart-products-box[pid]").First()
		if box.Length() == 0 {
			return
		}
		pid := strings.TrimSpace(box.AttrOr("pid", ""))
		if pid == "" {
			return
		}
		name := htmlutil.CleanText(box.Find(".cart-products-title").First().Text())
		if name == "" {
			return
		}
		gid := strings.TrimSpace(item.AttrOr("gid", ""))
		category := strings.TrimSpace(item.AttrOr("category", ""))
		gm := metas[gid]
		regionKey := normalizeRegion(cmp.Or(gm.city, regionPrefix(name)))
		networkKey := normalizeNetwork(cmp.Or(gm.network, networkFromName(name)))
		if len(p.regions) > 0 && !p.regions[regionKey] {
			return
		}
		if len(p.networks) > 0 && !p.networks[networkKey] {
			return
		}
		specs := parseCartSpecs(box, gm, gid, category)
		city := cmp.Or(gm.city, regionPrefix(name))
		netCode := cmp.Or(gm.network, networkFromName(name))
		product := domain.Product{
			ID:        pid,
			Group:     groupName(gm, name),
			Category:  categoryPath(city, netCode),
			Region:    htmlutil.NormalizeRegion(city, specs.Location, name),
			Line:      lineLabel(netCode, gm.networkLbl),
			Name:      name,
			URL:       p.baseURL + "/cart.php?a=add&pid=" + pid,
			Prices:    parseCartPrice(box),
			Specs:     specs,
			Stock:     parseCartStock(box),
			FetchedAt: now,
		}
		products = append(products, product)
	})
	if len(products) == 0 && doc.Find("#order-standard_cart").Length() == 0 {
		return nil, fmt.Errorf("no products found on page")
	}
	return products, nil
}

func parseGIDMeta(doc *goquery.Document) map[string]gidMeta {
	metas := map[string]gidMeta{}
	ensure := func(gid string) gidMeta {
		return metas[gid]
	}
	doc.Find(".server-region-box").Each(func(_ int, node *goquery.Selection) {
		city := strings.TrimSpace(cmp.Or(node.AttrOr("city", ""), htmlutil.CleanText(node.Find(".server-region-city").Text())))
		country := htmlutil.CleanText(node.Find(".server-region-country").Text())
		for _, gid := range splitGIDs(node.AttrOr("data-gids", node.AttrOr("gid", ""))) {
			m := ensure(gid)
			m.city, m.country = city, country
			metas[gid] = m
		}
	})
	doc.Find(".network-type-box").Each(func(_ int, node *goquery.Selection) {
		netCode := strings.TrimSpace(node.AttrOr("network", ""))
		netLabel := htmlutil.CleanText(node.Text())
		for _, gid := range splitGIDs(node.AttrOr("data-gids", node.AttrOr("gid", ""))) {
			m := ensure(gid)
			m.network, m.networkLbl = netCode, netLabel
			metas[gid] = m
		}
	})
	doc.Find(".server-generation-box").Each(func(_ int, node *goquery.Selection) {
		gen := strings.TrimSpace(node.AttrOr("generation", ""))
		for _, gid := range splitGIDs(node.AttrOr("data-gids", node.AttrOr("gid", ""))) {
			m := ensure(gid)
			m.generation = gen
			metas[gid] = m
		}
	})
	return metas
}

func splitGIDs(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func groupName(gm gidMeta, productName string) string {
	city := cmp.Or(gm.city, regionPrefix(productName))
	net := cmp.Or(gm.network, networkFromName(productName))
	switch {
	case city != "" && net != "":
		return city + " · " + net
	case city != "":
		return city
	default:
		return "DMIT"
	}
}

func categoryPath(city, net string) []string {
	var path []string
	if city != "" {
		path = append(path, city)
	}
	if net != "" {
		path = append(path, net)
	}
	return path
}

func lineLabel(netCode, netLabel string) string {
	switch strings.ToLower(strings.TrimSpace(netCode)) {
	case "pro":
		return "Premium (Pro)"
	case "eb":
		return "Eyeball (EB)"
	case "t1":
		return "Tier 1 (T1)"
	default:
		return cmp.Or(strings.TrimSpace(netLabel), strings.TrimSpace(netCode))
	}
}

func parseCartPrice(box *goquery.Selection) []domain.Price {
	prefix := htmlutil.CleanText(box.Find(".price-prefix").First().Text())
	num := htmlutil.CleanText(box.Find(".price-num").First().Text())
	suffix := htmlutil.CleanText(box.Find(".price-suffix").First().Text())
	moneyText := strings.TrimSpace(prefix + num + " " + suffix)
	if num == "" {
		moneyText = htmlutil.CleanText(box.Find(".cart-products-price").First().Text())
	}
	amount, ok := htmlutil.ParseMoney(moneyText, "USD")
	if !ok {
		return nil
	}
	cycleText := htmlutil.CleanText(box.Find(".billing-cycle-text").First().Text())
	cycle := htmlutil.ParseCycle(cycleText)
	if cycle == "" {
		cycle = domain.CycleMonthly
	}
	setup := domain.Money{Currency: amount.Currency}
	setupText := htmlutil.CleanText(box.Find(".cart-products-setup-fee").First().Text())
	if setupText != "" && !strings.Contains(strings.ToLower(setupText), "free") && !strings.Contains(setupText, "免") {
		if parsed, ok := htmlutil.ParseMoney(setupText, amount.Currency); ok {
			setup = parsed
		}
	}
	return []domain.Price{{Cycle: cycle, Amount: amount, Setup: setup}}
}

var (
	digitsPattern    = regexp.MustCompile(`(\d+(?:\.\d+)?)`)
	sizeUnitPattern  = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(MB|GB|TB|M|G|T)\b`)
	speedUnitPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(Mbps|Gbps)`)
	outOfStockText   = regexp.MustCompile(`(?i)out of stock|currently unavailable|sold out|缺货|缺貨|售罄`)
)

func parseCartSpecs(box *goquery.Selection, gm gidMeta, gid, category string) domain.Specs {
	specs := domain.Specs{Extra: map[string]string{}}
	if gm.city != "" && gm.country != "" {
		specs.Location = gm.city + ", " + gm.country
	} else if gm.city != "" {
		specs.Location = gm.city
	}
	if gm.generation != "" {
		specs.Extra["generation"] = gm.generation
	}
	if category != "" {
		specs.Extra["category"] = category
	}
	if gid != "" {
		specs.Extra["gid"] = gid
	}
	var ipv4, ipv6 string
	box.Find(".cart-products-desc .products-desc-item").Each(func(_ int, item *goquery.Selection) {
		key := strings.ToLower(htmlutil.CleanText(item.Find(".desc-item-title").First().Text()))
		val := htmlutil.CleanText(item.Find(".desc-item-value").First().Text())
		if key == "" || val == "" {
			return
		}
		switch {
		case strings.Contains(key, "vcpu") || strings.Contains(key, "cpu") || strings.Contains(key, "核心"):
			if m := digitsPattern.FindStringSubmatch(val); m != nil {
				specs.CPU = m[1]
			}
		case key == "ram" || strings.Contains(key, "memory") || strings.Contains(key, "記憶體") || strings.Contains(key, "内存"):
			if m := sizeUnitPattern.FindStringSubmatch(val); m != nil {
				specs.RAMMB = sizeMB(m[1], m[2])
			}
		case strings.Contains(key, "storage") || strings.Contains(key, "disk") || strings.Contains(key, "硬碟") || strings.Contains(key, "硬盘"):
			if m := sizeUnitPattern.FindStringSubmatch(val); m != nil {
				specs.DiskGB = sizeGB(m[1], m[2])
			}
		case strings.Contains(key, "ipv4"):
			ipv4 = val
		case strings.Contains(key, "ipv6"):
			ipv6 = val
		case strings.Contains(key, "routing") || strings.Contains(key, "路由"):
			specs.Extra["routing"] = val
		case strings.Contains(key, "ddos"):
			specs.Extra["ddos"] = val
		}
	})
	switch {
	case ipv4 != "" && ipv6 != "":
		specs.IPType = ipv4 + " / " + ipv6
	case ipv4 != "":
		specs.IPType = ipv4
	case ipv6 != "":
		specs.IPType = ipv6
	}
	if quota := htmlutil.CleanText(box.Find(".highspeed-quota").First().Text()); quota != "" {
		if m := sizeUnitPattern.FindStringSubmatch(quota); m != nil {
			specs.TrafficGB = sizeGB(m[1], m[2])
		}
	}
	if speed := htmlutil.CleanText(box.Find(".highspeed-text").First().Text()); speed != "" {
		if m := speedUnitPattern.FindStringSubmatch(speed); m != nil {
			v, _ := strconv.ParseFloat(m[1], 64)
			if strings.EqualFold(m[2], "Gbps") {
				v *= 1000
			}
			specs.BandwidthMbps = int(v)
		}
	}
	if dir := htmlutil.CleanText(box.Find(".transfer-area-text span").First().Text()); dir != "" {
		specs.Extra["transfer"] = dir
	}
	if len(specs.Extra) == 0 {
		specs.Extra = nil
	}
	return specs
}

func parseCartStock(box *goquery.Selection) domain.Stock {
	zero := 0
	qtyText := htmlutil.CleanText(box.Find(".cart-products-qty").First().Text())
	if box.HasClass("none-stock") || outOfStockText.MatchString(qtyText) {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(qtyText, "Out of Stock")}
	}
	return domain.Stock{Status: domain.StockIn}
}

// RefreshProduct 实现 provider.ProductRefresher：仅拉取单个商品加购页（~150 KB），
// 保留原商品的分类 / 地区 / 线路 / 规格元数据，仅更新实时库存、价格与 FetchedAt。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	if strings.TrimSpace(current.ID) == "" {
		return domain.Product{}, provider.ErrNotSupported
	}
	pageURL := p.baseURL + "/cart.php?a=add&pid=" + current.ID + "&language=english"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return domain.Product{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Product{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if err := maintenanceError(htmlutil.Title(resp.Body)); err != nil {
		return domain.Product{}, err
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return domain.Product{}, err
	}
	updated := current
	updated.FetchedAt = time.Now().UTC()
	form := doc.Find("#frmConfigureProduct").First()
	if form.Length() > 0 {
		updated.Stock = domain.Stock{Status: domain.StockIn}
		if parsed := parseConfigurePrices(form); len(parsed) > 0 {
			updated.Prices = mergeRefreshPrices(current.Prices, parsed)
		}
		return updated, nil
	}
	if outOfStockText.Match(resp.Body) {
		zero := 0
		updated.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Out of Stock"}
		return updated, nil
	}
	updated.Stock = domain.Stock{Status: domain.StockUnknown}
	return updated, nil
}

// mergeRefreshPrices 单品配置页通常列出全部周期，而目录页只展示主周期；
// 原商品已有价格时优先按原周期匹配更新，保持卡片高度与价格行数在单品刷新与整站轮询间稳定一致。
func mergeRefreshPrices(existing, parsed []domain.Price) []domain.Price {
	if len(existing) == 0 {
		return parsed
	}
	byCycle := make(map[domain.BillingCycle]domain.Price, len(parsed))
	for _, price := range parsed {
		byCycle[price.Cycle] = price
	}
	matched := make([]domain.Price, 0, len(existing))
	for _, old := range existing {
		if fresh, ok := byCycle[old.Cycle]; ok {
			fresh.Setup = old.Setup
			matched = append(matched, fresh)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	return parsed
}

// probeExtraPID 探测未列在 cart.php 的特价 PID（如 LAX.Pro.WEE / LAX.EB.WEE）。
func (p *Provider) probeExtraPID(ctx context.Context, env provider.Env, extra extraPID) (domain.Product, error) {
	pageURL := p.baseURL + "/cart.php?a=add&pid=" + extra.id + "&language=english"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return domain.Product{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Product{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if err := maintenanceError(htmlutil.Title(resp.Body)); err != nil {
		return domain.Product{}, err
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return domain.Product{}, err
	}
	now := time.Now().UTC()
	name := cmp.Or(extra.name, "PID "+extra.id)
	city := regionPrefix(name)
	netCode := networkFromName(name)
	cat := categoryPath(city, netCode)
	if len(cat) == 0 {
		cat = []string{"Specials"}
	}
	product := domain.Product{
		ID:        extra.id,
		Group:     cmp.Or(strings.Join(cat, " · "), "Specials"),
		Category:  cat,
		Region:    htmlutil.NormalizeRegion(city, name),
		Line:      lineLabel(netCode, ""),
		Name:      name,
		URL:       p.baseURL + "/cart.php?a=add&pid=" + extra.id,
		Prices:    []domain.Price{},
		FetchedAt: now,
	}
	form := doc.Find("#frmConfigureProduct").First()
	if form.Length() > 0 {
		if title := htmlutil.CleanText(doc.Find(".product-info .product-title, #order-standard_cart h1, .header-lined h1").First().Text()); title != "" && !strings.EqualFold(title, "Configure") {
			product.Name = cmp.Or(extra.name, title)
		}
		product.Prices = parseConfigurePrices(form)
		product.Stock = domain.Stock{Status: domain.StockIn}
		return product, nil
	}
	// 空号 PID 会重定向回 /cart.php 多商品货架页（含 .cart-products-box[pid]），不可把其它缺货卡片误判为本品缺货。
	if doc.Find(".cart-products-box[pid]").Length() == 0 && outOfStockText.Match(resp.Body) {
		zero := 0
		product.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Out of Stock"}
		return product, nil
	}
	product.Stock = domain.Stock{Status: domain.StockUnknown}
	return product, nil
}

func parseConfigurePrices(form *goquery.Selection) []domain.Price {
	prices := []domain.Price{}
	form.Find(`select[name="billingcycle"] option`).Each(func(_ int, opt *goquery.Selection) {
		val := strings.ToLower(strings.TrimSpace(opt.AttrOr("value", "")))
		cycle := htmlutil.ParseCycle(val)
		if cycle == "" {
			cycle = htmlutil.ParseCycle(opt.Text())
		}
		if cycle == "" {
			return
		}
		if money, ok := htmlutil.ParseMoney(opt.Text(), "USD"); ok {
			prices = append(prices, domain.Price{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}})
		}
	})
	return prices
}

func normalizeRegion(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "lax", "la", "los angeles", "los-angeles":
		return "lax"
	case "hkg", "hk", "hong kong", "hong-kong":
		return "hkg"
	case "tyo", "jp", "tokyo":
		return "tyo"
	case "sjc", "san jose", "san-jose":
		return "sjc"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeNetwork(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pro", "premium", "cn2":
		return "pro"
	case "eb", "eyeball", "cmin2":
		return "eb"
	case "t1", "tier1", "tier 1", "tier-1":
		return "t1"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func regionPrefix(name string) string {
	head, _, _ := strings.Cut(name, ".")
	switch strings.ToUpper(head) {
	case "LAX":
		return "Los Angeles"
	case "HKG":
		return "Hong Kong"
	case "TYO":
		return "Tokyo"
	case "SJC":
		return "San Jose"
	default:
		return ""
	}
}

func networkFromName(name string) string {
	for _, part := range strings.Split(name, ".") {
		switch strings.ToUpper(part) {
		case "PRO":
			return "Pro"
		case "EB":
			return "EB"
		case "T1":
			return "T1"
		}
	}
	return ""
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

func maintenanceError(title string) error {
	if strings.Contains(strings.ToLower(title), "down for maintenance") {
		return fmt.Errorf("%w: %s", provider.ErrSiteMaintenance, title)
	}
	return nil
}
