// Package vmiss 适配 VMISS（app.vmiss.com）：基于 WHMCS Lagom2 主题，自动发现全部商店分组与商品。
//
//   - 目录：GET /store?language=english 从侧边栏自动发现全部商品分组（无需手工维护分组列表，
//     服务端新增分组或新机型时自动识别并触发 new_product / restock），逐组抓取完整库存、规格与 CAD 价格；
//     支持可选 groups / exclude_groups 过滤与 extra_pids 隐藏特价探测。
//   - 登录 / 会话 / 锁单 / 取消：复用 WHMCS 适配器流程；结算页默认优先非信用卡的账单支付方式
//     （motionpayalipay / cryptomusgateway），避免被默认选中的 stripe 信用卡表单阻断。
//   - 站点受 Cloudflare 托管质询保护，默认抓取方式为 FlareSolverr。
package vmiss

import (
	"cmp"
	"context"
	"fmt"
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
	"github.com/genguzzz/restockd/internal/provider/whmcs"
)

// Kind 注册名。
const Kind = "vmiss"

const (
	defaultBaseURL      = "https://app.vmiss.com"
	defaultCurrency     = "CAD"
	configGroups        = "groups"
	configExcludeGroups = "exclude_groups"
	configExtraPIDs     = "extra_pids"
	specialsGroup       = "specials"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:              Kind,
		Name:              "VMISS",
		Description:       "app.vmiss.com（WHMCS Lagom2）：自动从商店侧边栏发现全部商品组与新上架机型，支持库存监控、账号密码登录与自动锁单",
		Caps:              provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, Cancel: true, PayQR: true, ProductRefresh: true},
		DefaultInterval:   60 * time.Second,
		SuggestedInterval: 180 * time.Second,
		IntervalNote:      "库存要逐个分组页抓取，站点按 IP 限流并封 24 小时；分组多时间隔别太短",
		DefaultFetch:      domain.FetchFlareSolverr,
		ConfigFields: []provider.Field{
			{Key: configGroups, Label: "只看这些商品组", Type: provider.FieldList, Placeholder: "cn-hong-kong-bgp, jp-tokyo-iij", Help: "store/<组名> 的 slug；留空自动发现全部商品组（含服务端后续新增分组与机型）"},
			{Key: configExcludeGroups, Label: "排除这些商品组", Type: provider.FieldList, Placeholder: "others", Help: "自动发现时跳过的商品组；留空表示全量监控不遗漏"},
			{Key: configExtraPIDs, Label: "额外特价 PID", Type: provider.FieldList, Placeholder: "123:US.LA.Special", Help: "未列在商店目录里的隐藏特价商品（格式 pid 或 pid:名称），留空不查"},
		},
	}
}

type extraPID struct {
	id   string
	name string
}

// Provider VMISS 实现。
type Provider struct {
	baseURL       string
	groups        []string
	excludeGroups map[string]bool
	extraPIDs     []extraPID
	whmcs         *whmcs.Provider
}

var (
	_ provider.Provider         = (*Provider)(nil)
	_ provider.ProductRefresher = (*Provider)(nil)
	_ provider.Orderer          = (*Provider)(nil)
	_ provider.Canceler         = (*Provider)(nil)
	_ provider.PayQRResolver    = (*Provider)(nil)
	_ provider.SessionChecker   = (*Provider)(nil)
	_ provider.Authenticator    = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/")
	groups := provider.SplitList(site.Config[configGroups])
	exclude := map[string]bool{}
	for _, g := range provider.SplitList(site.Config[configExcludeGroups]) {
		exclude[strings.ToLower(g)] = true
	}
	var extras []extraPID
	seenExtra := map[string]bool{}
	for _, item := range provider.SplitList(site.Config[configExtraPIDs]) {
		pid, name, _ := strings.Cut(item, ":")
		pid = strings.TrimSpace(pid)
		if pid == "" || seenExtra[pid] {
			continue
		}
		if _, err := strconv.Atoi(pid); err != nil {
			return nil, fmt.Errorf("vmiss: invalid extra pid %q", item)
		}
		seenExtra[pid] = true
		extras = append(extras, extraPID{id: pid, name: strings.TrimSpace(name)})
	}
	whmcsInst, err := whmcs.New(domain.Site{
		ID:      site.ID,
		Kind:    whmcs.Kind,
		Name:    site.Name,
		BaseURL: baseURL,
		Config:  map[string]string{"groups": "others", "currency": defaultCurrency},
	})
	if err != nil {
		return nil, err
	}
	return &Provider{
		baseURL:       baseURL,
		groups:        groups,
		excludeGroups: exclude,
		extraPIDs:     extras,
		whmcs:         whmcsInst.(*whmcs.Provider),
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// GroupURL 返回商品组页面 URL（带 language=english 保持解析稳定）。
func (p *Provider) GroupURL(group string) string {
	if _, err := strconv.Atoi(group); err == nil {
		return p.baseURL + "/cart.php?gid=" + group + "&language=english"
	}
	return p.baseURL + "/store/" + group + "?language=english"
}

// Catalog 自动发现全部商品组并逐组抓取合并；支持 groups 过滤、exclude_groups 排除与 extra_pids 探测。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var (
		products []domain.Product
		seenID   = map[string]bool{}
	)
	appendProducts := func(items []domain.Product) {
		for _, item := range items {
			if seenID[item.ID] {
				continue
			}
			seenID[item.ID] = true
			products = append(products, item)
		}
	}

	if len(p.groups) > 0 {
		for _, group := range p.groups {
			if p.excludeGroups[strings.ToLower(group)] {
				continue
			}
			items, err := p.fetchGroup(ctx, env, group)
			if err != nil {
				return domain.Catalog{}, err
			}
			appendProducts(items)
		}
	} else {
		// 访问 /store?language=english：同时拿到首页分组商品与侧边栏全部分组列表，省一次请求。
		entryURL := p.baseURL + "/store?language=english"
		body, finalURL, err := p.fetchHTML(ctx, env, entryURL)
		if err != nil {
			return domain.Catalog{}, err
		}
		doc, err := htmlutil.Parse(body)
		if err != nil {
			return domain.Catalog{}, err
		}
		discovered := discoverGroups(doc)
		landingSlug := currentGroupSlug(finalURL, doc)
		if len(discovered) == 0 && landingSlug != "" {
			discovered = []string{landingSlug}
		}
		if len(discovered) == 0 {
			return domain.Catalog{}, fmt.Errorf("vmiss: no store groups discovered at %s (title %q)", finalURL, htmlutil.Title(body))
		}
		for _, slug := range discovered {
			if p.excludeGroups[strings.ToLower(slug)] {
				continue
			}
			var (
				items []domain.Product
				err   error
			)
			if strings.EqualFold(slug, landingSlug) {
				items, err = p.ParseGroup(body, slug, finalURL)
			} else {
				items, err = p.fetchGroup(ctx, env, slug)
			}
			if err != nil {
				return domain.Catalog{}, err
			}
			appendProducts(items)
		}
	}

	for _, extra := range p.extraPIDs {
		if seenID[extra.id] {
			continue
		}
		prod, err := p.probeExtraPID(ctx, env, extra)
		if err != nil {
			return domain.Catalog{}, fmt.Errorf("extra pid %s: %w", extra.id, err)
		}
		appendProducts([]domain.Product{prod})
	}
	return domain.Catalog{
		Products: products,
		Gateways: []string{"motionpayalipay", "cryptomusgateway", "stripe"},
	}, nil
}

// RefreshProduct 实现 provider.ProductRefresher：仅拉取目标商品所属分组页面（单次请求）。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	group := strings.TrimSpace(current.Group)
	if group != "" && group != specialsGroup {
		items, err := p.fetchGroup(ctx, env, group)
		if err != nil {
			return domain.Product{}, err
		}
		for _, item := range items {
			if item.ID == current.ID {
				return item, nil
			}
		}
	}
	if strings.TrimSpace(current.ID) == "" {
		return domain.Product{}, provider.ErrNotSupported
	}
	return p.probeExtraPID(ctx, env, extraPID{id: current.ID, name: current.Name})
}

func (p *Provider) fetchGroup(ctx context.Context, env provider.Env, group string) ([]domain.Product, error) {
	pageURL := p.GroupURL(group)
	body, finalURL, err := p.fetchHTML(ctx, env, pageURL)
	if err != nil {
		return nil, err
	}
	items, err := p.ParseGroup(body, group, finalURL)
	if err != nil {
		return nil, fmt.Errorf("group %s: %w (got %s, title %q)", group, err, finalURL, htmlutil.Title(body))
	}
	return items, nil
}

func (p *Provider) fetchHTML(ctx context.Context, env provider.Env, pageURL string) ([]byte, string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if err := maintenanceError(htmlutil.Title(resp.Body)); err != nil {
		return nil, "", err
	}
	return resp.Body, cmp.Or(resp.URL, pageURL), nil
}

// discoverGroups 从 Lagom2 商店侧边栏（或导航栏）提取全部商品组 slug（或数字 gid），按页面顺序去重。
func discoverGroups(doc *goquery.Document) []string {
	var groups []string
	seen := map[string]bool{}
	collect := func(sel *goquery.Selection) {
		sel.Each(func(_ int, a *goquery.Selection) {
			slug := extractGroupSlug(a.AttrOr("href", ""))
			if slug == "" || seen[slug] {
				return
			}
			seen[slug] = true
			groups = append(groups, slug)
		})
	}
	collect(doc.Find(`a[id^="Secondary_Sidebar-Categories-"]`))
	if len(groups) == 0 {
		collect(doc.Find(`.sidebar a[href*="/store/"], .sidebar a[href*="gid="], nav a[href*="/store/"]`))
	}
	return groups
}

// currentGroupSlug 识别当前页面对应的商品组 slug（优先 URL 路径，其次侧边栏 active 项）。
func currentGroupSlug(pageURL string, doc *goquery.Document) string {
	if slug := extractGroupSlug(pageURL); slug != "" {
		return slug
	}
	if active := doc.Find(`a[id^="Secondary_Sidebar-Categories-"].active, .sidebar a.active[href*="/store/"]`).First(); active.Length() > 0 {
		return extractGroupSlug(active.AttrOr("href", ""))
	}
	return ""
}

// extractGroupSlug 从 /store/<slug> 或 cart.php?gid=<N> 提取分组标识；忽略 /store/<slug>/<product> 商品详情链接。
func extractGroupSlug(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	path := strings.Trim(parsed.Path, "/")
	if strings.HasPrefix(path, "store/") {
		rest := strings.TrimPrefix(path, "store/")
		if rest != "" && !strings.Contains(rest, "/") {
			return rest
		}
		return ""
	}
	if strings.HasSuffix(path, "cart.php") {
		if gid := strings.TrimSpace(parsed.Query().Get("gid")); gid != "" {
			if _, err := strconv.Atoi(gid); err == nil {
				return gid
			}
		}
	}
	return ""
}

var (
	digitsOnlyPattern = regexp.MustCompile(`^\d+$`)
	inboundPattern    = regexp.MustCompile(`(?i)^Inbound\s*[：:]\s*(.+)$`)
	outboundPattern   = regexp.MustCompile(`(?i)^Outbound\s*[：:]\s*(.+)$`)
	cpuModelPattern   = regexp.MustCompile(`(?i)^CPU\s*[：:]\s*(.+)$`)
	outOfStockText    = regexp.MustCompile(`(?i)out of stock|currently unavailable|sold out|缺货|缺貨|售罄`)
)

// ParseGroup 解析一个 VMISS 商品组页面：复用 WHMCS Lagom2 基础解析，再补齐 VMISS 分类 / 地区 / 线路 / 规格细节与重名区分。
func (p *Provider) ParseGroup(body []byte, group, pageURL string) ([]domain.Product, error) {
	products, err := p.whmcs.ParseGroup(body, group, pageURL)
	if err != nil {
		return nil, err
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return nil, err
	}
	groupTitle := parseGroupTitle(doc, group)
	cat, region, line := classifyGroup(groupTitle, group)

	for i := range products {
		prod := &products[i]
		prod.Group = group
		if len(cat) > 0 {
			prod.Category = append([]string(nil), cat...)
		}
		if region != "" {
			prod.Region = region
		} else {
			prod.Region = htmlutil.NormalizeRegion(prod.Specs.Location, prod.Name, groupTitle)
		}
		if line != "" {
			prod.Line = line
		} else {
			prod.Line = htmlutil.InferLine(prod.Name, groupTitle, prod.Specs.IPType, group)
		}
		refineSpecs(&prod.Specs, region)
	}
	disambiguateNames(products)
	return products, nil
}

func parseGroupTitle(doc *goquery.Document, fallback string) string {
	for _, selector := range []string{"h1.main-header-title", ".header-lined h1", ".cart-body h1", "h1"} {
		if text := htmlutil.CleanText(doc.Find(selector).First().Text()); text != "" {
			return text
		}
	}
	if title := htmlutil.CleanText(doc.Find("title").First().Text()); title != "" {
		if head, _, ok := strings.Cut(title, " - VMISS"); ok && strings.TrimSpace(head) != "" {
			return strings.TrimSpace(head)
		}
	}
	return fallback
}

// classifyGroup 将 VMISS 商品组标题（如 "CN - HongKong - BGP"、"Dedicated Server - LA - 9929"、
// "JP - Osaka - IIJ"、"Others"）解析为规范的 1~2 级分类路径、地区与线路标签。
// 服务端未来新增任意 "CC - City - Line" 分组时可自动识别。
func classifyGroup(groupTitle, slug string) (category []string, region, line string) {
	title := htmlutil.CleanText(groupTitle)
	lowerTitle := strings.ToLower(title)
	lowerSlug := strings.ToLower(slug)

	if strings.Contains(lowerTitle, "dedicated server") || strings.HasPrefix(lowerSlug, "dedicated-server") {
		city := ""
		parts := splitTitleParts(title)
		if len(parts) > 1 {
			for _, part := range parts[1:] {
				if c := normalizeVMISSCity(part); c != "" {
					city = c
					break
				}
			}
		}
		if city == "" {
			city = normalizeVMISSCity(title)
		}
		if city != "" {
			category = []string{"Dedicated Server", city}
			region = htmlutil.NormalizeRegion(city)
		} else {
			category = []string{"Dedicated Server"}
		}
		return category, region, "独服 (Bare Metal)"
	}

	if lowerSlug == "others" || strings.EqualFold(title, "Others") {
		return []string{"Others"}, "", ""
	}

	parts := splitTitleParts(title)
	if len(parts) >= 3 {
		city := cmp.Or(normalizeVMISSCity(parts[1]), parts[1])
		rawLine := strings.Join(parts[2:], " ")
		category = []string{city, rawLine}
		region = htmlutil.NormalizeRegion(city, parts[0]+" "+parts[1])
		line = normalizeVMISSLine(rawLine)
		return category, region, line
	}
	if len(parts) == 2 {
		city := cmp.Or(normalizeVMISSCity(parts[0]), normalizeVMISSCity(parts[1]))
		if city != "" {
			category = []string{city, parts[1]}
			region = htmlutil.NormalizeRegion(city)
			line = normalizeVMISSLine(parts[1])
			return category, region, line
		}
	}
	if title != "" {
		category = []string{title}
	}
	return category, htmlutil.NormalizeRegion(title, slug), normalizeVMISSLine(title)
}

func splitTitleParts(title string) []string {
	raw := strings.Split(title, " - ")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeVMISSCity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hk", "hkg", "hongkong", "hong kong":
		return "Hong Kong"
	case "la", "lax", "losangeles", "los angeles":
		return "Los Angeles"
	case "tky", "tyo", "tokyo":
		return "Tokyo"
	case "osa", "osaka":
		return "Osaka"
	case "sel", "seoul":
		return "Seoul"
	case "sg", "sgp", "singapore":
		return "Singapore"
	case "sjc", "sanjose", "san jose":
		return "San Jose"
	case "fra", "frankfurt":
		return "Frankfurt"
	case "ams", "amsterdam":
		return "Amsterdam"
	case "lon", "london":
		return "London"
	case "tpe", "taipei", "taiwan":
		return "Taipei"
	default:
		return ""
	}
}

func normalizeVMISSLine(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToUpper(trimmed) {
	case "CN2", "CN2 GIA":
		return "CN2 GIA"
	case "CMIN2":
		return "CMIN2"
	case "9929", "AS9929", "CUII 9929":
		return "CUII 9929"
	case "IIJ":
		return "IIJ"
	case "BGP":
		return "BGP 优化"
	case "TRI":
		return "TRI 三网优化"
	case "INTL":
		return "INTL 国际"
	case "STD":
		return "STD 标准"
	default:
		return cmp.Or(htmlutil.InferLine(trimmed), trimmed)
	}
}

// refineSpecs 整理 VMISS 独服与 VPS 的规格细节（如 "IPv4：3" → "3 IPv4"、独服 CPU 型号 / Inbound / Outbound）。
func refineSpecs(specs *domain.Specs, region string) {
	if specs.Location == "" && region != "" {
		specs.Location = region
	}
	if digitsOnlyPattern.MatchString(strings.TrimSpace(specs.IPType)) {
		specs.IPType = strings.TrimSpace(specs.IPType) + " IPv4"
	}
	if len(specs.Extra) == 0 {
		return
	}
	cleaned := map[string]string{}
	for k, v := range specs.Extra {
		switch {
		case cpuModelPattern.MatchString(v):
			m := cpuModelPattern.FindStringSubmatch(v)
			cleaned["cpu_model"] = strings.TrimSpace(m[1])
		case inboundPattern.MatchString(v):
			m := inboundPattern.FindStringSubmatch(v)
			cleaned["inbound"] = strings.TrimSpace(m[1])
		case outboundPattern.MatchString(v):
			m := outboundPattern.FindStringSubmatch(v)
			cleaned["outbound"] = strings.TrimSpace(m[1])
		default:
			cleaned[k] = v
		}
	}
	if len(cleaned) == 0 {
		specs.Extra = nil
	} else {
		specs.Extra = cleaned
	}
}

// disambiguateNames 同分组内存在重名套餐时（如 DS.CN.HK.BGP.V2 有 32G / 64G 两款），按内存大小追加后缀便于区分与通知。
func disambiguateNames(products []domain.Product) {
	counts := map[string]int{}
	for _, prod := range products {
		counts[prod.Name]++
	}
	for i := range products {
		if counts[products[i].Name] <= 1 {
			continue
		}
		if ram := products[i].Specs.RAMMB; ram >= 1024 && ram%1024 == 0 {
			products[i].Name = fmt.Sprintf("%s (%dG)", products[i].Name, ram/1024)
		} else if ram > 0 {
			products[i].Name = fmt.Sprintf("%s (%dMB)", products[i].Name, ram)
		} else {
			products[i].Name = fmt.Sprintf("%s (#%s)", products[i].Name, products[i].ID)
		}
	}
}

// probeExtraPID 探测未列在商店目录里的特价 PID。
func (p *Provider) probeExtraPID(ctx context.Context, env provider.Env, extra extraPID) (domain.Product, error) {
	pageURL := p.baseURL + "/cart.php?a=add&pid=" + extra.id + "&language=english"
	body, finalURL, err := p.fetchHTML(ctx, env, pageURL)
	if err != nil {
		return domain.Product{}, err
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return domain.Product{}, err
	}
	now := time.Now().UTC()
	name := cmp.Or(extra.name, "PID "+extra.id)
	prod := domain.Product{
		ID:        extra.id,
		Group:     specialsGroup,
		Category:  []string{"Specials"},
		Region:    htmlutil.NormalizeRegion(name),
		Line:      normalizeVMISSLine(htmlutil.InferLine(name)),
		Name:      name,
		URL:       p.baseURL + "/cart.php?a=add&pid=" + extra.id,
		FetchedAt: now,
	}
	form := doc.Find("#frmConfigureProduct").First()
	if form.Length() > 0 {
		if title := htmlutil.CleanText(doc.Find(".product-info .product-title, .main-header-title, h1").First().Text()); title != "" && !strings.EqualFold(title, "Configure") {
			prod.Name = cmp.Or(extra.name, title)
		}
		prod.Prices = parseConfigurePrices(form)
		prod.Stock = domain.Stock{Status: domain.StockIn}
		return prod, nil
	}
	if strings.Contains(finalURL, "a=checkout") || strings.Contains(finalURL, "a=view") {
		prod.Stock = domain.Stock{Status: domain.StockIn}
		return prod, nil
	}
	if outOfStockText.Match(body) {
		zero := 0
		prod.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "Out of Stock"}
		return prod, nil
	}
	prod.Stock = domain.Stock{Status: domain.StockUnknown}
	return prod, nil
}

func parseConfigurePrices(form *goquery.Selection) []domain.Price {
	var prices []domain.Price
	seen := map[domain.BillingCycle]bool{}
	add := func(val, label string) {
		cycle := htmlutil.ParseCycle(val)
		if cycle == "" {
			cycle = htmlutil.ParseCycle(label)
		}
		if cycle == "" || seen[cycle] {
			return
		}
		if money, ok := htmlutil.ParseMoney(label, defaultCurrency); ok {
			seen[cycle] = true
			prices = append(prices, domain.Price{Cycle: cycle, Amount: money, Setup: domain.Money{Currency: money.Currency}})
		}
	}
	form.Find(`select[name="billingcycle"] option`).Each(func(_ int, opt *goquery.Selection) {
		add(opt.AttrOr("value", ""), opt.Text())
	})
	form.Find(`input[name="billingcycle"]`).Each(func(_ int, inp *goquery.Selection) {
		add(inp.AttrOr("value", ""), inp.Closest("label").Text())
	})
	return prices
}

func maintenanceError(title string) error {
	if strings.Contains(strings.ToLower(title), "down for maintenance") {
		return fmt.Errorf("%w: %s", provider.ErrSiteMaintenance, title)
	}
	return nil
}

// ---- 会话 / 登录 / 锁单 / 取消：复用 WHMCS 标准实现 ----

// CheckSession 实现 provider.SessionChecker：仅 GET /clientarea.php?language=english，单次请求校验登录态、邮箱验证与余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	pageURL := p.baseURL + "/clientarea.php?language=english"
	body, finalURL, err := p.fetchHTML(ctx, env, pageURL)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if strings.Contains(finalURL, "email_verification") {
		return provider.SessionInfo{}, fmt.Errorf("%w: account email is not verified", provider.ErrSessionExpired)
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if strings.Contains(finalURL, "/login") || strings.Contains(finalURL, "login.php") || doc.Find(`a[href*="logout"]`).Length() == 0 {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	var identity string
	for _, sel := range []string{".active-client .item-text", ".dropdown-header-title", ".client-name", ".user-name"} {
		if text := htmlutil.CleanText(doc.Find(sel).First().Text()); text != "" {
			identity = text
			break
		}
	}
	info := provider.SessionInfo{Identity: identity}
	if money, ok := htmlutil.ParseMoney(doc.Find(".client-credit, .credit-balance, [data-credit-balance]").First().Text(), defaultCurrency); ok {
		info.Balance = &money
	}
	return info, nil
}

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	return p.whmcs.Login(ctx, env, creds)
}

// Quote 实现 provider.Orderer。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	return p.whmcs.Quote(ctx, env, spec)
}

// PlaceOrder 实现 provider.Orderer。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	return p.whmcs.PlaceOrder(ctx, env, spec)
}

// CancelOrder 实现 provider.Canceler。
func (p *Provider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	return p.whmcs.CancelOrder(ctx, env, result)
}

// ResolvePayQRs 实现 provider.PayQRResolver。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	return p.whmcs.ResolvePayQRs(ctx, env, req)
}
