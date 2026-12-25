// Package flawlessnode 适配 FlawlessNode（panel.flawlessnode.com）：Paymenter 面板 + 自研 quick-deploy 选购页
// （/deploy：区域 → 网络 → 类型 → 规格），监控库存与价格，并可自动锁单。
//
//   - 目录：GET /deploy.md，站点给 AI 代理准备的 Markdown 版选购页（约 8 KB，一次请求拿全部套餐）。
//     「## 区域名 (`region=LAX1`)」下每个「### 网络 · 类型 (`net=…`, `type=…`)」一张表，
//     每行一个规格：「名称 (`size=<slug>`)」、vCPU、内存、硬盘、流量、端口、IPv4、[IPv6]、价格、Order。
//     列按表头识别（有的网络没有 IPv6 列）。
//   - 库存：Order 列是 [Order](/deploy?region=…&size=…) 链接为有货，写着「out of stock」为无货；不披露数量。
//   - 价格：「$10.00 per month; $30.00 every 3 months; $100.00 per year」，按周期拆开。
//   - 商品 ID 用规格 slug（如 LAX-Bandwidth-Basic-M），缺货时也在，补货前后不变。
//   - 文末 Bundles（独享定制整单）不是公开套餐，忽略。
//   - 登录复用 paymenter.Panel（登录页带 Turnstile），下单见 order.go。
package flawlessnode

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/provider/paymenter"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "flawlessnode"

const (
	defaultBaseURL  = "https://panel.flawlessnode.com"
	configCurrency  = "currency"
	defaultCurrency = "USD"
	deployPath      = "/deploy.md"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "FlawlessNode",
		Description:     "FlawlessNode（Paymenter + quick-deploy 选购页）：读站点的 /deploy.md 一次拿到全部区域 / 网络 / 规格的库存与各周期价格，支持自动锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, StatelessOrders: true},
		Captcha:         []solver.Kind{solver.KindTurnstile},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configCurrency, Label: "币种", Type: provider.FieldText, Default: defaultCurrency, Placeholder: defaultCurrency, Help: "价格只有 $ 符号时按这个币种记"},
		},
	}
}

// Provider FlawlessNode 实现。
type Provider struct {
	baseURL  string
	currency string
	panel    paymenter.Panel

	mu sync.Mutex
	// products is the last catalog by plan slug: ordering needs the plan's page.
	products map[string]domain.Product
}

var _ provider.Provider = (*Provider)(nil)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := cmp.Or(strings.TrimRight(strings.TrimSpace(site.BaseURL), "/"), defaultBaseURL)
	currency := strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency))
	return &Provider{baseURL: baseURL, currency: currency, panel: paymenter.NewPanel(baseURL, currency)}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	pageURL := p.baseURL + deployPath
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	products, err := p.ParseDeploy(string(resp.Body))
	if err != nil {
		return domain.Catalog{}, err
	}
	byID := make(map[string]domain.Product, len(products))
	for _, product := range products {
		byID[product.ID] = product
	}
	p.mu.Lock()
	p.products = byID
	p.mu.Unlock()
	return domain.Catalog{Products: products}, nil
}

var (
	regionHeading  = regexp.MustCompile("^##\\s+(.+?)\\s*\\(`region=([^`]+)`\\)\\s*$")
	sectionHeading = regexp.MustCompile("^###\\s+(.+?)\\s*\\(`net=([^`]+)`,\\s*`type=([^`]+)`\\)\\s*$")
	sizeCell       = regexp.MustCompile("^(.*?)\\s*\\(`size=([^`]+)`\\)\\s*$")
	orderLink      = regexp.MustCompile(`\[[^\]]*\]\((https?://[^)\s]+)\)`)
	asnPattern     = regexp.MustCompile(`(?i)\bAS\d{3,6}\b`)
	sizePattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(MB|GB|TB)`)
	speedPattern   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(Mbps|Gbps)`)
	periodPattern  = regexp.MustCompile(`(?i)(?:per|every)\s+(?:(\d+)\s+)?(month|year)s?`)
)

// section 当前所在的区域 / 网络表。
type section struct {
	regionName, region string
	title, net, typ    string
	note               string
	columns            map[string]int
}

// ParseDeploy 解析 /deploy.md。
func (p *Provider) ParseDeploy(text string) ([]domain.Product, error) {
	var (
		products []domain.Product
		cur      section
		inBundle bool
	)
	seen := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "## "):
			cur = section{}
			inBundle = false
			if m := regionHeading.FindStringSubmatch(line); m != nil {
				cur.regionName, cur.region = m[1], m[2]
			} else {
				inBundle = true // Bundles、账号与支持等非套餐章节
			}
		case inBundle || cur.region == "":
		case strings.HasPrefix(line, "### "):
			next := section{regionName: cur.regionName, region: cur.region}
			if m := sectionHeading.FindStringSubmatch(line); m != nil {
				next.title, next.net, next.typ = m[1], m[2], m[3]
			}
			cur = next
		case cur.net == "":
		case strings.HasPrefix(line, "|"):
			cells := splitRow(line)
			switch {
			case cur.columns == nil:
				cur.columns = headerColumns(cells)
			case isSeparator(cells):
			default:
				if product, ok := p.parseRow(cur, cells); ok && !seen[product.ID] {
					seen[product.ID] = true
					products = append(products, product)
				}
			}
		case line != "" && cur.columns == nil && cur.note == "":
			cur.note = line
		}
	}
	if len(products) == 0 {
		return nil, errors.New("flawlessnode: no plans found in deploy.md (format changed?)")
	}
	return products, nil
}

func splitRow(line string) []string {
	line = strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|")
	cells := strings.Split(line, "|")
	for i, cell := range cells {
		cells[i] = strings.TrimSpace(cell)
	}
	return cells
}

func isSeparator(cells []string) bool {
	for _, cell := range cells {
		if strings.Trim(cell, "-: ") != "" {
			return false
		}
	}
	return true
}

func headerColumns(cells []string) map[string]int {
	columns := map[string]int{}
	for i, cell := range cells {
		columns[strings.ToLower(cell)] = i
	}
	return columns
}

func (s section) cell(cells []string, name string) string {
	i, ok := s.columns[name]
	if !ok || i >= len(cells) {
		return ""
	}
	return cells[i]
}

func (p *Provider) parseRow(cur section, cells []string) (domain.Product, bool) {
	m := sizeCell.FindStringSubmatch(cur.cell(cells, "size"))
	if m == nil {
		return domain.Product{}, false
	}
	name, slug := m[1], m[2]
	netName, typeName := splitTitle(cur.title)
	product := domain.Product{
		ID:       slug,
		Group:    cur.net,
		Category: []string{cur.regionName, cur.title},
		Region:   htmlutil.NormalizeRegion(cur.regionName, cur.region),
		Line:     lineOf(netName, cur.note),
		Name:     netName + " " + name,
		URL:      p.deployURL(cur, slug),
		Specs:    p.specs(cur, cells, typeName),
		Prices:   p.prices(cur.cell(cells, "price")),
		Stock:    stockOf(cur.cell(cells, "order")),
	}
	if link := orderLink.FindStringSubmatch(cur.cell(cells, "order")); link != nil {
		product.URL = link[1]
	}
	return product, true
}

// splitTitle 「LAX Basic · 流量型 | Bandwidth」→ 网络名、类型名。
func splitTitle(title string) (string, string) {
	netName, typeName, ok := strings.Cut(title, " · ")
	if !ok {
		return title, ""
	}
	return strings.TrimSpace(netName), strings.TrimSpace(typeName)
}

// lineOf 线路：能识别的骨干（如 9929）用规范名，否则「网络名 · ASxxxx」。
func lineOf(netName, note string) string {
	if line := htmlutil.InferLine(note); line != "" {
		return line
	}
	if asn := asnPattern.FindString(note); asn != "" {
		return netName + " · " + strings.ToUpper(asn)
	}
	return netName
}

func (p *Provider) deployURL(cur section, slug string) string {
	query := url.Values{"region": {cur.region}, "net": {cur.net}, "type": {cur.typ}, "size": {slug}}
	return p.baseURL + "/deploy?" + query.Encode()
}

func stockOf(order string) domain.Stock {
	lower := strings.ToLower(order)
	switch {
	case strings.Contains(lower, "out of stock") || strings.Contains(lower, "sold out"):
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "out of stock"}
	case orderLink.MatchString(order):
		return domain.Stock{Status: domain.StockIn}
	default:
		return domain.Stock{Status: domain.StockUnknown, Reason: order}
	}
}

func (p *Provider) specs(cur section, cells []string, typeName string) domain.Specs {
	out := domain.Specs{Extra: map[string]string{}, Location: cur.regionName}
	if cpu := cur.cell(cells, "vcpu"); cpu != "" {
		out.CPU = cpu + " vCPU"
	}
	out.RAMMB = sizeIn(cur.cell(cells, "memory"), "MB")
	out.DiskGB = sizeIn(cur.cell(cells, "disk"), "GB")
	out.TrafficGB = sizeIn(cur.cell(cells, "traffic"), "GB")
	if m := speedPattern.FindStringSubmatch(cur.cell(cells, "port")); m != nil {
		value, _ := strconv.ParseFloat(m[1], 64)
		if strings.EqualFold(m[2], "Gbps") {
			value *= 1000
		}
		out.BandwidthMbps = int(value)
	}
	ipv4, ipv6 := cur.cell(cells, "ipv4"), cur.cell(cells, "ipv6")
	out.IPType = strings.TrimSpace(strings.Join(nonEmpty(ipv4, ipv6), " + "))
	if typeName != "" {
		out.Extra["type"] = typeName
	}
	if cur.note != "" {
		out.Extra["network"] = cur.note
	}
	return out
}

// prices 「$10.00 per month; $30.00 every 3 months; $100.00 per year」。
func (p *Provider) prices(text string) []domain.Price {
	var out []domain.Price
	for _, part := range strings.Split(text, ";") {
		amount, ok := htmlutil.ParseMoney(part, p.currency)
		if !ok {
			continue
		}
		cycle := cycleOf(part)
		if cycle == "" {
			continue
		}
		out = append(out, domain.Price{Cycle: cycle, Amount: amount})
	}
	return out
}

func cycleOf(text string) domain.BillingCycle {
	m := periodPattern.FindStringSubmatch(text)
	if m == nil {
		return htmlutil.ParseCycle(text)
	}
	count := 1
	if m[1] != "" {
		count, _ = strconv.Atoi(m[1])
	}
	months := count
	if strings.EqualFold(m[2], "year") {
		months = count * 12
	}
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
	}
	return ""
}

// sizeIn 「2 GB」「8 TB」换算到目标单位（MB 或 GB，按 1024 进位）。
func sizeIn(text, target string) int {
	m := sizePattern.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	scale := map[string]float64{"MB": 1, "GB": 1024, "TB": 1024 * 1024}
	return int(value * scale[strings.ToUpper(m[2])] / scale[target])
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
