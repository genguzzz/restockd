package whmcs

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// 旧版 WHMCS（v5 时代 web20cart / cart 订单模板，如搬瓦工）：商品组页每个商品是
// div.cartbox > table.noborders，名称在 strong，价格在 td.pricing（每行「$19.99 USD Monthly」），
// 下单按钮是 <input onclick="window.location='cart.php?a=add&pid=N'">。页面不显示库存，
// 库存只能逐个请求 cart.php?a=add&pid=N：缺货时返回「Out of Stock」错误页，有货时跳转到购物车。

const (
	configProbeAddStock = "probe_add_stock"
	configProbeProducts = "probe_products"
	configProbeDelay    = "probe_delay_sec"

	defaultProbeDelay = 3 * time.Second
	// maxProbesPerPoll 单次轮询最多探测的商品数，防止误配把整站几十个商品逐个加购。
	maxProbesPerPoll = 20
	// probeMemory 本轮没探测（未关注 / 探测失败 / 超出上限）的商品沿用多久以内的上次探测结果，
	// 避免单品刷新或一次探测失败后状态在「有货 ↔ 未知」间来回跳，产生假的售罄 / 补货事件。
	probeMemory = 30 * time.Minute
)

// probeResult 一次加购探测的结果。
type probeResult struct {
	stock domain.Stock
	at    time.Time
}

var (
	legacyPIDPattern = regexp.MustCompile(`[?&]pid=(\d+)`)
	setupFeePattern  = regexp.MustCompile(`(?i)setup`)
)

// hasLegacyCart 页面是否为旧版 cartbox 布局。
func hasLegacyCart(doc *goquery.Document) bool {
	return doc.Find("div.cartbox table.noborders").Length() > 0
}

// parseLegacyGroup 解析旧版 cartbox 商品组页面。库存：卡片上写了数量 / 缺货才确定，否则为 unknown（待探测）。
func (p *Provider) parseLegacyGroup(doc *goquery.Document, group, pageURL string, now time.Time) []domain.Product {
	groupTitle := legacyGroupTitle(doc, group)
	var products []domain.Product
	doc.Find("div.cartbox").Each(func(_ int, box *goquery.Selection) {
		pid := legacyProductID(box)
		if pid == "" {
			return
		}
		cells := box.Find("table.noborders td")
		if cells.Length() == 0 {
			return
		}
		info := cells.First()
		name := htmlutil.CleanText(info.Find("strong").First().Text())
		if name == "" {
			return
		}
		product := domain.Product{ID: pid, Group: group, Category: []string{groupTitle}, Name: name, FetchedAt: now,
			URL: htmlutil.Resolve(pageURL, "cart.php?a=add&pid="+pid)}
		// 规格在名称之后的 <br> 分行文本里；先去掉名称本身，避免「40G KVM」被当成硬盘。
		specNode := info.Clone()
		specNode.Find("strong").First().Remove()
		content, _ := specNode.Html()
		product.Specs = parseSpecsHTML(content)
		parsedLocation := product.Specs.Location
		if product.Specs.Location == "" {
			product.Specs.Location = p.location
		}
		product.Region = htmlutil.NormalizeRegion(parsedLocation, product.Name, groupTitle, p.location)
		product.Line = htmlutil.InferLine(product.Name, groupTitle, product.Specs.IPType, parsedLocation, p.location)
		product.Prices = p.parseLegacyPrices(box.Find("td.pricing").First())
		product.Stock = legacyStock(box)
		products = append(products, product)
	})
	return products
}

// legacyProductID 从下单按钮（onclick / href / 表单隐藏字段）取 pid。
func legacyProductID(box *goquery.Selection) string {
	var pid string
	box.Find("[onclick*='pid='], a[href*='pid=']").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		for _, attr := range []string{"onclick", "href"} {
			if match := legacyPIDPattern.FindStringSubmatch(node.AttrOr(attr, "")); match != nil {
				pid = match[1]
				return false
			}
		}
		return true
	})
	if pid == "" {
		pid = strings.TrimSpace(box.Find("input[name='pid']").AttrOr("value", ""))
	}
	return pid
}

// legacyGroupTitle 当前组名：cartmenu 里加粗（未链接）的就是当前组，其次订单模板里的 h1。
func legacyGroupTitle(doc *goquery.Document, fallback string) string {
	for _, selector := range []string{".cartmenu strong", "#order-web20cart h1", "#order-modern h1", "#whmcsorderfrm h1"} {
		if text := htmlutil.CleanText(doc.Find(selector).First().Text()); text != "" && !genericGroupTitle.MatchString(text) {
			return text
		}
	}
	return parseGroupTitle(doc, fallback)
}

// parseLegacyPrices 每行一个周期：「$19.99 USD Monthly」，可能带「+ $5.00 USD Setup Fee」。
func (p *Provider) parseLegacyPrices(cell *goquery.Selection) []domain.Price {
	if cell.Length() == 0 {
		return nil
	}
	content, _ := cell.Html()
	var prices []domain.Price
	for _, block := range linePattern.Split(content, -1) {
		line := htmlutil.CleanText(stripTags(block))
		if line == "" {
			continue
		}
		pricePart, setupPart, _ := strings.Cut(line, "+")
		amount, ok := htmlutil.ParseMoney(pricePart, p.currency)
		if !ok {
			continue
		}
		cycle := htmlutil.ParseCycle(pricePart)
		if cycle == "" {
			continue
		}
		price := domain.Price{Cycle: cycle, Amount: amount, Setup: domain.Money{Currency: amount.Currency}}
		if setupFeePattern.MatchString(setupPart) {
			if setup, ok := htmlutil.ParseMoney(setupPart, amount.Currency); ok {
				price.Setup = setup
			}
		}
		if !slices.ContainsFunc(prices, func(existing domain.Price) bool { return existing.Cycle == cycle }) {
			prices = append(prices, price)
		}
	}
	return prices
}

// legacyStock 卡片上的库存线索：开了库存控制的模板会写「N Available」，缺货可能写 Out of Stock；都没有为 unknown。
func legacyStock(box *goquery.Selection) domain.Stock {
	zero := 0
	text := htmlutil.CleanText(box.Text())
	if match := availablePattern.FindStringSubmatch(text); match != nil {
		qty, _ := strconv.Atoi(match[1])
		if qty == 0 {
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: match[0]}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &qty}
	}
	if match := outOfStockPattern.FindString(text); match != "" {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: match}
	}
	if box.Find("input[type='button'][disabled], button[disabled]").Length() > 0 {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "order button disabled"}
	}
	return domain.Stock{Status: domain.StockUnknown, Reason: "not probed"}
}

// probeConfig 加购探测配置。
type probeConfig struct {
	enabled  bool
	products []string
	delay    time.Duration
}

func parseProbeConfig(config map[string]string) (probeConfig, error) {
	cfg := probeConfig{delay: defaultProbeDelay, products: provider.SplitList(config[configProbeProducts])}
	if raw := strings.TrimSpace(config[configProbeAddStock]); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return probeConfig{}, fmt.Errorf("whmcs: config %q: %w", configProbeAddStock, err)
		}
		cfg.enabled = enabled
	}
	if raw := strings.TrimSpace(config[configProbeDelay]); raw != "" {
		seconds, err := strconv.ParseFloat(raw, 64)
		if err != nil || seconds < 0 {
			return probeConfig{}, fmt.Errorf("whmcs: config %q must be a non-negative number", configProbeDelay)
		}
		cfg.delay = time.Duration(seconds * float64(time.Second))
	}
	return cfg, nil
}

// probeTargets 本轮要探测的商品：关注中的商品 + 配置里固定探测的商品，只探测库存未知的，按目录顺序，最多 maxProbesPerPoll 个。
func (p *Provider) probeTargets(products []domain.Product, watched []string) []int {
	want := map[string]bool{}
	for _, id := range watched {
		want[id] = true
	}
	for _, id := range p.probe.products {
		want[id] = true
	}
	var targets []int
	for i, product := range products {
		if want[product.ID] && product.Stock.Status == domain.StockUnknown && len(targets) < maxProbesPerPoll {
			targets = append(targets, i)
		}
	}
	return targets
}

// probeStocks 依次探测 targets（products 下标），两次请求之间间隔 probe.delay；被限流或出错即停止本轮探测，
// 未探测的商品保持 unknown，目录照常返回。
func (p *Provider) probeStocks(ctx context.Context, env provider.Env, products []domain.Product, targets []int) {
	for n, index := range targets {
		if n > 0 && p.probe.delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(p.probe.delay):
			}
		}
		stock, err := p.ProbeAddStock(ctx, env, products[index].ID)
		if err != nil {
			env.Logger().Warn("whmcs add-to-cart stock probe failed", "product", products[index].ID, "error", err)
			products[index].Stock.Reason = "probe failed: " + err.Error()
			fetch.NoteDegraded(ctx, "部分商品库存探测失败")
			break
		}
		products[index].Stock = stock
		if stock.Status != domain.StockUnknown {
			p.rememberProbe(products[index].ID, stock)
		}
	}
	p.applyRecentProbes(products, time.Now())
}

func (p *Provider) rememberProbe(pid string, stock domain.Stock) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastProbe == nil {
		p.lastProbe = map[string]probeResult{}
	}
	p.lastProbe[pid] = probeResult{stock: stock, at: time.Now()}
}

// applyRecentProbes 仍为 unknown 的商品沿用 probeMemory 内的上次探测结果（Reason 注明探测时间），过期的清掉。
func (p *Provider) applyRecentProbes(products []domain.Product, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for pid, result := range p.lastProbe {
		if now.Sub(result.at) > probeMemory {
			delete(p.lastProbe, pid)
		}
	}
	for i := range products {
		if products[i].Stock.Status != domain.StockUnknown {
			continue
		}
		if result, ok := p.lastProbe[products[i].ID]; ok {
			stock := result.stock
			stock.Reason = cmp.Or(stock.Reason, string(stock.Status)) + " (probed " + result.at.UTC().Format(time.TimeOnly) + " UTC)"
			products[i].Stock = stock
		}
	}
}

// ProbeAddStock 请求 cart.php?a=add&pid=N 判断库存：缺货页（Out of Stock）→ 缺货；跳转到购物车 / 配置页 → 有货。
// 用一次性会话（只沿用非 WHMCS 会话 Cookie，如 cf_clearance），加进的购物车随会话丢弃，不在站点会话里累积。
func (p *Provider) ProbeAddStock(ctx context.Context, env provider.Env, pid string) (domain.Stock, error) {
	session, err := throwawaySession(p.baseURL, env.Session)
	if err != nil {
		return domain.Stock{}, err
	}
	probeURL := p.baseURL + "/cart.php?a=add&pid=" + pid
	resp, err := env.Client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: probeURL, NoRedirect: true})
	if err != nil {
		return domain.Stock{}, err
	}
	return classifyAddResponse(resp)
}

// classifyAddResponse 判定加购响应。
func classifyAddResponse(resp *fetch.Response) (domain.Stock, error) {
	zero := 0
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		location := resp.Header.Get("Location")
		if strings.Contains(location, "cart.php") || strings.Contains(location, "/cart") || strings.Contains(location, "store/") {
			return domain.Stock{Status: domain.StockIn, Reason: "add to cart accepted"}, nil
		}
		return domain.Stock{Status: domain.StockUnknown, Reason: "add redirected to " + location}, nil
	case resp.StatusCode != http.StatusOK:
		return domain.Stock{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return domain.Stock{}, err
	}
	if err := maintenanceError(htmlutil.Title(resp.Body)); err != nil {
		return domain.Stock{}, err
	}
	errorText := htmlutil.CleanText(doc.Find(".errorbox, .alert-danger, .alert-warning, .error-container").Text())
	if match := outOfStockPattern.FindString(cmp.Or(errorText, htmlutil.CleanText(doc.Find("body").Text()))); match != "" {
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(errorText, match)}, nil
	}
	// 未跳转直接渲染了配置页（部分版本 a=add 不重定向）。
	if doc.Find("form#frmConfigureProduct, form[action*='a=confproduct'], select[name='billingcycle'], input[name='billingcycle']").Length() > 0 {
		return domain.Stock{Status: domain.StockIn, Reason: "configure page"}, nil
	}
	return domain.Stock{Status: domain.StockUnknown, Reason: cmp.Or(errorText, "unrecognized add page")}, nil
}

// throwawaySession 新建一次性会话：沿用 UA 与非会话 Cookie（过盾凭据），去掉 PHPSESSID / WHMCS* 购物车会话。
func throwawaySession(baseURL string, base *fetch.Session) (*fetch.Session, error) {
	if base == nil {
		return fetch.NewSession(baseURL, nil, "")
	}
	var cookies []*http.Cookie
	for _, cookie := range base.Cookies() {
		name := strings.ToLower(cookie.Name)
		if name == "phpsessid" || strings.HasPrefix(name, "whmcs") {
			continue
		}
		cookies = append(cookies, cookie)
	}
	return fetch.NewSession(baseURL, cookies, base.UserAgent())
}
