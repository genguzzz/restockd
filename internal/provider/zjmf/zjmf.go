// Package zjmf 适配智简魔方财务系统（ZJMF v8/v9 旧版前台，购物车 /cart?fid=<一级分组>&gid=<商品组>）。
//
//   - 目录：每个商品组一页 /cart?fid=&gid=，页面直接渲染该组全部商品卡片（名称、规格、库存徽标、起价）。
//     未配置 gids 时先访问 /cart，从「产品类型」导航（fid）与「选择区域」列表（gid）自动发现全部商品组；
//     配置 gids（如 "13,16" 或 "1:13, 5:16"）则只抓指定组。
//   - 选择器兼容云悠（yunyoo.cc）的 yy-cart-* 自定义主题，同时宽松匹配默认主题常见的 card-product / product-name /
//     price-amount 等 class；卡片上没有商品 PID 时以「组 ID + 名称」生成稳定的商品 ID（补货后出现购买链接也不变）。
//   - 登录（auth.go）：邮箱登录表单 /login?action=email，失败次数到阈值后站点开启图形验证码（交 Solver）。
//   - 下单（order.go）：配置表单加购 → 购物车（可能有 Cloudflare 质询，站点用 flaresolverr 抓取模式）→ 优惠码 → 结算，
//     生成未支付账单，不扣余额。
package zjmf

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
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
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "zjmf"

const (
	configGids        = "gids"
	configExcludeFids = "exclude_fids"
	configExcludeGids = "exclude_gids"
	configCurrency    = "currency"
	defaultCurrency   = "CNY"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "智简魔方 (ZJMF 旧版)",
		Description:     "智简魔方财务 v8/v9 旧版前台（/cart?fid=&gid=）：自动发现产品类型与区域商品组，监控库存与起价，邮箱登录与锁单（如云悠 yunyoo.cc）",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true},
		Captcha:         []solver.Kind{solver.KindImage},
		MinInterval:     60 * time.Second,
		DefaultInterval: 120 * time.Second,
		// 目录页直连即可；购物车页（云悠）有 Cloudflare 质询，锁单需要浏览器回落。
		DefaultFetch: domain.FetchFlareSolverr,
		ConfigFields: []provider.Field{
			{Key: configGids, Label: "只看这些商品组", Type: provider.FieldList, Placeholder: "13, 16 或 1:13, 5:16", Help: "购物车 URL 里的 gid（可写成 fid:gid）；留空自动发现全部产品类型与区域"},
			{Key: configExcludeFids, Label: "排除产品类型", Type: provider.FieldList, Placeholder: "7", Help: "自动发现时跳过的一级分组 fid（如独立服务器）"},
			{Key: configExcludeGids, Label: "排除商品组", Type: provider.FieldList, Placeholder: "34", Help: "自动发现时跳过的 gid"},
			{Key: configCurrency, Label: "默认货币", Type: provider.FieldText, Default: defaultCurrency, Help: "价格无法识别货币符号时使用"},
		},
	}
}

// groupRef 一个商品组：fid 可为空（ZJMF 只凭 gid 也能打开商品组）。
type groupRef struct {
	fid string
	gid string
}

// Provider ZJMF 旧版实现。
type Provider struct {
	baseURL     string
	currency    string
	gids        []groupRef
	excludeFids map[string]bool
	excludeGids map[string]bool
}

var _ provider.Provider = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(site.BaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("zjmf: base_url is required")
	}
	p := &Provider{
		baseURL:     baseURL,
		currency:    strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency)),
		excludeFids: map[string]bool{},
		excludeGids: map[string]bool{},
	}
	seen := map[string]bool{}
	for _, item := range provider.SplitList(site.Config[configGids]) {
		fid, gid, ok := strings.Cut(item, ":")
		if !ok {
			fid, gid = "", item
		}
		if !isID(gid) || (fid != "" && !isID(fid)) {
			return nil, fmt.Errorf("zjmf: invalid gid %q (want gid or fid:gid)", item)
		}
		if seen[gid] {
			continue
		}
		seen[gid] = true
		p.gids = append(p.gids, groupRef{fid: fid, gid: gid})
	}
	for _, fid := range provider.SplitList(site.Config[configExcludeFids]) {
		p.excludeFids[fid] = true
	}
	for _, gid := range provider.SplitList(site.Config[configExcludeGids]) {
		p.excludeGids[gid] = true
	}
	return p, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// GroupURL 商品组页面地址。
func (p *Provider) GroupURL(fid, gid string) string {
	query := url.Values{}
	if fid != "" {
		query.Set("fid", fid)
	}
	if gid != "" {
		query.Set("gid", gid)
	}
	if len(query) == 0 {
		return p.baseURL + "/cart"
	}
	// fid 在前与站点自身链接保持一致
	if fid != "" && gid != "" {
		return p.baseURL + "/cart?fid=" + url.QueryEscape(fid) + "&gid=" + url.QueryEscape(gid)
	}
	return p.baseURL + "/cart?" + query.Encode()
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var products []domain.Product
	seenID := map[string]bool{}
	add := func(items []domain.Product) {
		for _, item := range items {
			if seenID[item.ID] {
				continue
			}
			seenID[item.ID] = true
			products = append(products, item)
		}
	}
	if len(p.gids) > 0 {
		for _, ref := range p.gids {
			page, err := p.fetchPage(ctx, env, p.GroupURL(ref.fid, ref.gid))
			if err != nil {
				return domain.Catalog{}, fmt.Errorf("gid %s: %w", ref.gid, err)
			}
			add(page.products(ref.gid))
		}
		if len(products) == 0 {
			return domain.Catalog{}, fmt.Errorf("zjmf: no products found across %d configured groups", len(p.gids))
		}
		return domain.Catalog{Products: products}, nil
	}

	entry, err := p.fetchPage(ctx, env, p.baseURL+"/cart")
	if err != nil {
		return domain.Catalog{}, err
	}
	types := entry.types
	if len(types) == 0 {
		// 无产品类型导航：只按当前页的区域列表抓
		types = []typeLink{{fid: entry.fid}}
	}
	visited := map[string]bool{}
	for _, typ := range types {
		if p.excludeFids[typ.fid] {
			continue
		}
		page := entry
		if typ.fid != "" && typ.fid != entry.fid {
			if page, err = p.fetchPage(ctx, env, p.GroupURL(typ.fid, "")); err != nil {
				return domain.Catalog{}, fmt.Errorf("fid %s: %w", typ.fid, err)
			}
		}
		regions := page.regions
		if len(regions) == 0 && page.gid != "" {
			regions = []regionLink{{gid: page.gid}}
		}
		for _, region := range regions {
			if visited[region.gid] || p.excludeGids[region.gid] {
				continue
			}
			visited[region.gid] = true
			current := page
			if region.gid != page.gid {
				if current, err = p.fetchPage(ctx, env, p.GroupURL(typ.fid, region.gid)); err != nil {
					return domain.Catalog{}, fmt.Errorf("gid %s: %w", region.gid, err)
				}
			}
			add(current.products(region.gid))
		}
	}
	if len(products) == 0 {
		return domain.Catalog{}, fmt.Errorf("zjmf: no products discovered at %s/cart (%d groups visited)", p.baseURL, len(visited))
	}
	return domain.Catalog{Products: products}, nil
}

func (p *Provider) fetchPage(ctx context.Context, env provider.Env, pageURL string) (*cartPage, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	return p.ParsePage(resp.Body, cmp.Or(resp.URL, pageURL))
}

// typeLink 产品类型（一级分组）导航项。
type typeLink struct {
	fid  string
	name string
}

// regionLink 区域（商品组）列表项。
type regionLink struct {
	fid      string
	gid      string
	name     string
	subtitle string
}

// cartPage 一个购物车页面的解析结果。
type cartPage struct {
	p        *Provider
	pageURL  string
	fid      string
	gid      string
	typeName string
	title    string
	types    []typeLink
	regions  []regionLink
	doc      *goquery.Document
}

// ParsePage 解析一个 /cart 页面：产品类型导航、区域列表与当前商品组标识。
func (p *Provider) ParsePage(body []byte, pageURL string) (*cartPage, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	page := &cartPage{p: p, pageURL: pageURL, doc: doc}
	if parsed, err := url.Parse(pageURL); err == nil {
		page.fid = parsed.Query().Get("fid")
		page.gid = parsed.Query().Get("gid")
	}
	if root := doc.Find("[data-product-group-id]").First(); root.Length() > 0 {
		page.gid = cmp.Or(root.AttrOr("data-product-group-id", ""), page.gid)
		page.fid = cmp.Or(root.AttrOr("data-first-group-id", ""), page.fid)
	}

	// 优先购物车页自身的类型导航与区域列表；顶栏下拉菜单里也有全站 gid 链接（fid 常与实际不符），只在找不到时兜底
	links := doc.Find(`[data-cart-type-navigate], [data-cart-region-navigate], .cart-type-nav a, .yy-cart-region-item, .cart-region-flat-list a`)
	if links.Length() == 0 {
		links = doc.Find(`a[href*="cart?"], a[href*="cart.php?"]`).FilterFunction(func(_ int, a *goquery.Selection) bool {
			return a.Closest(".navbar, header, .dropdown-menu, footer").Length() == 0
		})
	}
	seenFid := map[string]bool{}
	seenGid := map[string]bool{}
	links.Each(func(_ int, a *goquery.Selection) {
		fid, gid := cartLinkIDs(a.AttrOr("href", ""))
		switch {
		case fid != "" && gid == "":
			if seenFid[fid] {
				return
			}
			seenFid[fid] = true
			name := htmlutil.CleanText(a.Text())
			page.types = append(page.types, typeLink{fid: fid, name: name})
			if a.HasClass("active") || a.AttrOr("aria-current", "") != "" {
				page.typeName = name
				page.fid = cmp.Or(page.fid, fid)
			}
		case gid != "":
			if seenGid[gid] {
				return
			}
			seenGid[gid] = true
			region := regionLink{fid: fid, gid: gid}
			region.name = htmlutil.CleanText(a.Find(".yy-cart-region-name, .cart-region-name").First().Text())
			region.subtitle = htmlutil.CleanText(a.Find(".yy-cart-region-subtitle, .cart-region-desc").First().Text())
			if region.name == "" {
				region.name = htmlutil.CleanText(a.Text())
			}
			page.regions = append(page.regions, region)
			if page.gid == "" && (a.HasClass("active") || a.AttrOr("aria-current", "") != "") {
				page.gid = gid
			}
		}
	})
	if page.typeName == "" {
		for _, typ := range page.types {
			if typ.fid == page.fid {
				page.typeName = typ.name
			}
		}
	}
	page.title = htmlutil.CleanText(doc.Find(".yy-cart-intro-title, .cart-intro-title").First().Text())
	return page, nil
}

// cartLinkIDs 从 /cart?fid=&gid= 链接取 fid 与 gid（只认纯数字）。
func cartLinkIDs(href string) (fid, gid string) {
	parsed, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", ""
	}
	if !strings.HasSuffix(parsed.Path, "cart") && !strings.HasSuffix(parsed.Path, "cart.php") {
		return "", ""
	}
	query := parsed.Query()
	if query.Get("action") != "" {
		return "", ""
	}
	if v := query.Get("fid"); isID(v) {
		fid = v
	}
	if v := query.Get("gid"); isID(v) {
		gid = v
	}
	return fid, gid
}

func isID(value string) bool {
	if value == "" {
		return false
	}
	_, err := strconv.Atoi(value)
	return err == nil
}

const productSelector = "article.yy-cart-product, .yy-cart-product-grid .card-product, .card-product, .product-item, .cart-product"

var (
	soldOutPattern = regexp.MustCompile(`售罄|缺货|缺貨|无货|無貨|已售完|停售|sold\s*out|out\s*of\s*stock`)
	qtyPattern     = regexp.MustCompile(`(\d+)`)
	pidPattern     = regexp.MustCompile(`[?&]pid=(\d+)`)
	sizePattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)(?:\s*-\s*\d+(?:\.\d+)?)?\s*(T|G|M)B?`)
	mbpsPattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(G|M)bps`)
	trafficPattern = regexp.MustCompile(`(?i)/\s*(\d+(?:\.\d+)?)\s*(T|G)B?`)
	codePattern    = regexp.MustCompile(`\(([A-Z]{2})\d*\)`)
	slugPattern    = regexp.MustCompile(`[a-z0-9]+`)
)

// products 解析本页商品卡片；gid 为抓取时的商品组（页面未标注时兜底）。
func (page *cartPage) products(gid string) []domain.Product {
	gid = cmp.Or(page.gid, gid)
	var region regionLink
	for _, r := range page.regions {
		if r.gid == gid {
			region = r
		}
	}
	regionName := cmp.Or(region.name, page.title)
	category := []string{}
	if page.typeName != "" {
		category = append(category, page.typeName)
	}
	if regionName != "" {
		category = append(category, regionName)
	}
	normRegion := htmlutil.NormalizeRegion(region.name, page.title, region.subtitle)
	if normRegion == "" {
		normRegion = regionFromCode(region.subtitle + " " + page.title)
	}
	line := cmp.Or(region.subtitle, htmlutil.InferLine(page.title))
	groupURL := page.p.GroupURL(cmp.Or(region.fid, page.fid), gid)
	now := time.Now().UTC()

	var out []domain.Product
	seen := map[string]bool{}
	page.doc.Find(productSelector).Each(func(_ int, card *goquery.Selection) {
		// 骨架屏占位卡片没有名称
		name := htmlutil.CleanText(card.Find(".yy-cart-product-name, .product-name, h3, h4, h5").First().Text())
		if name == "" {
			return
		}
		prod := domain.Product{
			ID:        productID(gid, name),
			Group:     gid,
			Category:  append([]string(nil), category...),
			Region:    normRegion,
			Line:      line,
			Name:      name,
			URL:       groupURL,
			Specs:     parseSpecs(card),
			FetchedAt: now,
		}
		if prod.Specs.Location == "" {
			prod.Specs.Location = regionName
		}
		if seen[prod.ID] {
			// 同组不同中文套餐共享相同 ASCII 片段时附加名称哈希避免碰撞丢商品。
			h := fnv.New32a()
			h.Write([]byte(name))
			prod.ID = fmt.Sprintf("%s-%08x", prod.ID, h.Sum32())
			if seen[prod.ID] {
				return
			}
		}
		seen[prod.ID] = true
		if href := buyLink(card); href != "" {
			prod.URL = htmlutil.Resolve(page.p.baseURL+"/", href)
		}
		prod.Stock = parseStock(card)
		if price, ok := parsePrice(card, page.p.currency); ok {
			prod.Prices = []domain.Price{price}
		}
		out = append(out, prod)
	})
	return out
}

// productID 「组 ID + 名称」生成稳定 ID：名称里的 ASCII 片段转 slug，全中文名称退回名称哈希。
func productID(gid, name string) string {
	slug := strings.Join(slugPattern.FindAllString(strings.ToLower(name), -1), "-")
	if slug == "" || len(slug) < 3 {
		h := fnv.New32a()
		h.Write([]byte(name))
		slug = fmt.Sprintf("%s%08x", slug, h.Sum32())
	}
	return gid + "-" + slug
}

func buyLink(card *goquery.Selection) string {
	var href string
	card.Find("a[href]").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		value := a.AttrOr("href", "")
		if pidPattern.MatchString(value) || strings.Contains(value, "configureproduct") {
			href = value
			return false
		}
		return true
	})
	return href
}

// parseStock 库存徽标：优先专用库存选择器，danger / 售罄 或按钮禁用 为无货；有数字时作为剩余数量；有可点击购买按钮视为有货。
func parseStock(card *goquery.Selection) domain.Stock {
	badge := card.Find(".yy-cart-stock, .stock, .product-stock").First()
	if badge.Length() == 0 {
		badge = card.Find(".badge").FilterFunction(func(_ int, s *goquery.Selection) bool {
			t := strings.ToLower(htmlutil.CleanText(s.Text()))
			return soldOutPattern.MatchString(t) || strings.Contains(t, "库存") || strings.Contains(t, "stock") || strings.Contains(t, "剩余") || strings.Contains(t, "available")
		}).First()
	}
	text := htmlutil.CleanText(badge.Text())
	buy := card.Find(".yy-cart-buy, .btn").Last()
	_, buyDisabled := buy.Attr("disabled")
	buyDisabled = buyDisabled || buy.HasClass("yy-cart-buy-disabled") || buy.HasClass("disabled")
	buyText := strings.ToLower(htmlutil.CleanText(buy.Text()))
	soldOut := badge.HasClass("yy-cart-stock-danger") || soldOutPattern.MatchString(strings.ToLower(text)) ||
		(buy.Length() > 0 && buyDisabled && (badge.Length() == 0 || soldOutPattern.MatchString(buyText)))
	if soldOut {
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(text, htmlutil.CleanText(buy.Text()))}
	}
	stock := domain.Stock{Status: domain.StockUnknown, Reason: text}
	if !buyDisabled && (text != "" || buy.Length() > 0) {
		stock.Status = domain.StockIn
	}
	if m := qtyPattern.FindStringSubmatch(text); m != nil {
		if qty, err := strconv.Atoi(m[1]); err == nil {
			stock.Qty = &qty
			if qty == 0 {
				stock.Status = domain.StockOut
			}
		}
	}
	return stock
}

// parsePrice 起价（如 "¥15.99" + "/月 起"）；周期识别不到按月付。
func parsePrice(card *goquery.Selection, currency string) (domain.Price, bool) {
	amountText := htmlutil.CleanText(card.Find(".yy-cart-price-current, .price-amount, .price").First().Text())
	if amountText == "" {
		return domain.Price{}, false
	}
	money, ok := htmlutil.ParseMoney(amountText, currency)
	if !ok {
		return domain.Price{}, false
	}
	cycleText := htmlutil.CleanText(card.Find(".yy-cart-price-cycle, .price-unit, .price-cycle").First().Text())
	cycle := cmp.Or(htmlutil.ParseCycle(cycleText), domain.CycleMonthly)
	return domain.Price{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}}, true
}

// parseSpecs 规格列表 <li><span>键</span><strong>值</strong></li>。
func parseSpecs(card *goquery.Selection) domain.Specs {
	var specs domain.Specs
	extra := map[string]string{}
	card.Find(".yy-cart-product-specs li, .product-specs li").Each(func(_ int, li *goquery.Selection) {
		key := htmlutil.CleanText(li.Find("span").First().Text())
		value := htmlutil.CleanText(li.Find("strong").First().Text())
		if value == "" {
			value = htmlutil.CleanText(li.Find("span").Last().Text())
		}
		if key == "" && value == "" {
			return
		}
		switch {
		case strings.Contains(strings.ToUpper(key), "CPU") || strings.Contains(key, "处理器"):
			specs.CPU = value
		case strings.Contains(key, "内存"):
			specs.RAMMB = sizeMB(value)
		case strings.Contains(key, "系统盘") || key == "硬盘" || key == "磁盘":
			specs.DiskGB = sizeMB(value) / 1024
		case strings.Contains(key, "带宽"):
			if m := mbpsPattern.FindStringSubmatch(value); m != nil {
				n, _ := strconv.ParseFloat(m[1], 64)
				if strings.EqualFold(m[2], "G") {
					n *= 1000
				}
				specs.BandwidthMbps = int(n)
			}
			if m := trafficPattern.FindStringSubmatch(value); m != nil {
				n, _ := strconv.ParseFloat(m[1], 64)
				if strings.EqualFold(m[2], "T") {
					n *= 1024
				}
				specs.TrafficGB = int(n)
			}
			extra[key] = value
		case strings.Contains(key+value, "IPv4") || strings.Contains(key+value, "IPv6"):
			specs.IPType = strings.TrimSpace(key + " " + value)
		default:
			extra[key] = value
		}
	})
	if len(extra) > 0 {
		specs.Extra = extra
	}
	return specs
}

// sizeMB 取范围下限（"2-4GB" → 2048、"512MB" → 512）。
func sizeMB(value string) int {
	m := sizePattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToUpper(m[2]) {
	case "T":
		n *= 1024 * 1024
	case "G":
		n *= 1024
	}
	return int(n)
}

// regionFromCode 区域副标题末尾的机房代号（如 "(US6)"、"(GB1)"）兜底推断国家。
func regionFromCode(text string) string {
	m := codePattern.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	switch m[1] {
	case "HK":
		return "中国香港"
	case "JP":
		return "日本"
	case "US":
		return "美国"
	case "GB", "UK":
		return "英国"
	case "TW":
		return "中国台湾"
	case "DE":
		return "德国"
	case "SG":
		return "新加坡"
	case "KR":
		return "韩国 首尔"
	default:
		return ""
	}
}
