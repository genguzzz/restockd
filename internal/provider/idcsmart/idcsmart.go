// Package idcsmart 适配智简魔方 v10（IDCsmart v10，含 mf_cloud 魔方云模块，如 ShanDun）：
//
//   - 目录：GET /console/v1/product?page=1&limit=100 取全站商品与实时库存；对每个 mf_cloud 商品
//     拉取 /mf_cloud/order_page?scene=recommend、/mf_cloud/image 与 /mf_cloud/duration（元信息缓存，库存每次现取）。
//     有推荐套餐的商品拆分为 "<product_id>:<recommend_config_id>"（如 10:5 → DE 9929 · 1C1G）。
//   - 单品刷新：GET /console/v1/product/{id}/stock 直查实时库存。
//   - 登录：POST /console/v1/login（密码按站点前端规则 AES-128-CBC 加密），返回 JWT 存在会话 Cookie
//     idcsmart_jwt 中由引擎持久化；GET /console/v1/account 校验并读余额。
//   - 算价与锁单：POST /console/v1/product/{id}/config_option 算价（自动套用当前可用的最高活动促销，或用户指定的优惠码）；
//     POST /console/v1/product/settle 生成未付款订单（无需结算验证码）。
package idcsmart

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "idcsmart"

const (
	configProductIDs = "product_ids"
	configCurrency   = "currency"
	defaultCurrency  = "USD"
	metaCacheTTL     = 10 * time.Minute
	// detailRefreshPerPoll 每轮最多重拉几个过期详情。详情缓存同时过期时一轮重拉全部商品（每个约 4 个请求）
	// 会触发 Cloudflare 质询 / 拦截（ShanDun 每 10 分钟一次）；分摊到多轮，15 秒间隔下几分钟内全部轮完。
	detailRefreshPerPoll = 2
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "智简魔方 (IDCsmart v10)",
		Description:     "智简魔方 v10（mf_cloud 魔方云，如 ShanDun）：直连 /console/v1 JSON 接口监控推荐套餐与实时库存，支持自动登录、自动套活动促销与自动锁单",
		Caps:            provider.Capabilities{Catalog: true, Coupon: true, Order: true, SessionCheck: true, Login: true, PayQR: true, ProductRefresh: true, StatelessOrders: true},
		Captcha:         []solver.Kind{solver.KindImage},
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configProductIDs, Label: "只看这些商品 ID", Type: provider.FieldList, Placeholder: "10,33", Help: "mf_cloud 商品数字 ID；留空表示自动发现全部 mf_cloud 云服务器商品"},
			{Key: configCurrency, Label: "默认币种", Type: provider.FieldText, Default: defaultCurrency, Placeholder: defaultCurrency, Help: "/console/v1/common 未返回币种时使用"},
		},
	}
}

// Provider 智简魔方 v10 实现。
type Provider struct {
	baseURL    string
	productIDs map[int]bool
	currency   string

	mu           sync.Mutex
	siteCurrency string
	gateways     []string
	detailCache  map[int]*productDetail
	// cfFront 站点在 Cloudflare 后面（拿到过 cf_clearance 或被它拦过）。ShanDun 只有商品列表给可解的质询，
	// 其它接口（/common、详情、登录）没有 cf_clearance 时直接 403「Attention Required」硬拦，解不了还会让出口冷却；
	// 所以会话里没有 cf_clearance 时先用商品列表过质询（见 warmClearance）。
	cfFront atomic.Bool
}

var (
	_ provider.Provider         = (*Provider)(nil)
	_ provider.ProductRefresher = (*Provider)(nil)
	_ provider.Orderer          = (*Provider)(nil)
	_ provider.SessionChecker   = (*Provider)(nil)
	_ provider.Authenticator    = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	baseURL := strings.TrimRight(site.BaseURL, "/")
	if baseURL == "" {
		return nil, fmt.Errorf("idcsmart: base_url is required")
	}
	ids := map[int]bool{}
	for _, item := range provider.SplitList(site.Config[configProductIDs]) {
		n, err := strconv.Atoi(item)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("idcsmart: product_id %q is not a positive integer", item)
		}
		ids[n] = true
	}
	return &Provider{
		baseURL:     baseURL,
		productIDs:  ids,
		currency:    strings.ToUpper(cmp.Or(strings.TrimSpace(site.Config[configCurrency]), defaultCurrency)),
		detailCache: map[int]*productDetail{},
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- raw API models ----

type apiEnvelope struct {
	Status int             `json:"status"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
}

type apiError struct {
	httpStatus int
	apiStatus  int
	message    string
	data       json.RawMessage
}

func (e *apiError) Error() string {
	if e.apiStatus != 0 && e.apiStatus != e.httpStatus {
		return fmt.Sprintf("http %d (status %d): %s", e.httpStatus, e.apiStatus, e.message)
	}
	return fmt.Sprintf("http %d: %s", e.httpStatus, e.message)
}

type rawProduct struct {
	ID              int                 `json:"id"`
	Name            string              `json:"name"`
	Module          string              `json:"module"`
	Description     string              `json:"description"`
	PayType         string              `json:"pay_type"`
	Price           json.RawMessage     `json:"price"`
	Cycle           string              `json:"cycle"`
	StockControl    int                 `json:"stock_control"`
	Qty             int                 `json:"qty"`
	GroupFirstID    int                 `json:"product_group_id_first"`
	GroupSecondID   int                 `json:"product_group_id_second"`
	GroupFirstName  string              `json:"product_group_name_first"`
	GroupSecondName string              `json:"product_group_name_second"`
	EventPromotions []rawEventPromotion `json:"event_promotions"`
}

type rawEventPromotion struct {
	ID         int             `json:"id"`
	Name       string          `json:"name"`
	Type       string          `json:"type"` // percent | reduce | fixed
	Full       json.RawMessage `json:"full"`
	Value      json.RawMessage `json:"value"`
	StartTime  int64           `json:"start_time"`
	EndTime    int64           `json:"end_time"`
	CycleLimit int             `json:"cycle_limit"`
	Cycle      []string        `json:"cycle"`
}

type rawRecommendConfig struct {
	ID             int    `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	DataCenterID   int    `json:"data_center_id"`
	LineID         int    `json:"line_id"`
	CPU            int    `json:"cpu"`
	Memory         int    `json:"memory"`
	SystemDiskSize int    `json:"system_disk_size"`
	SystemDiskType string `json:"system_disk_type"`
	DataDiskSize   int    `json:"data_disk_size"`
	DataDiskType   string `json:"data_disk_type"`
	BW             int    `json:"bw"`
	Flow           int    `json:"flow"`
	PeakDefence    int    `json:"peak_defence"`
	IPNum          int    `json:"ip_num"`
	IPv6Num        int    `json:"ipv6_num"`
	GPUNum         int    `json:"gpu_num"`
	BillType       string `json:"bill_type"` // flow | bw
}

type rawDuration struct {
	ID       int             `json:"id"`
	Name     string          `json:"name"`
	NameShow string          `json:"name_show"`
	Price    json.RawMessage `json:"price"`
	Num      int             `json:"num"`
	Unit     string          `json:"unit"` // month | year | day | hour
}

type rawImage struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type productDetail struct {
	fetchedAt   time.Time
	randSSHPort int
	recommends  []rawRecommendConfig
	durations   map[int][]rawDuration // recommend_config_id → durations
	images      []rawImage
	promotions  []rawEventPromotion
}

// ---- Catalog & RefreshProduct ----

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	// 先拉商品列表：Cloudflare 站点上只有它给可解的质询，过了才有 cf_clearance 去请求币种等其它接口
	allRaw, err := p.listProducts(ctx, env)
	if err != nil {
		return domain.Catalog{}, err
	}
	currency := p.ensureCurrency(ctx, env)
	var out domain.Catalog
	out.Gateways = p.ensureGateways(ctx, env)
	listedAt := time.Now()
	details := map[int]*productDetail{}
	refreshBudget := detailRefreshPerPoll
	for _, raw := range allRaw {
		if !p.monitored(raw) {
			continue
		}
		refresh := true
		if p.detailState(raw.ID) == detailStale {
			refresh = refreshBudget > 0
			refreshBudget--
		}
		detail, err := p.loadDetailOpt(ctx, env, raw.ID, raw.EventPromotions, refresh)
		if err != nil {
			env.Logger().Warn("idcsmart: load product detail failed", "product_id", raw.ID, "err", err)
		}
		details[raw.ID] = detail
	}
	// 详情缓存过期的那一轮要逐个重拉（每个商品约 4 个请求，十几秒）；库存是列表里读的，
	// 等详情拉完再报就是十几秒前的旧库存（2026-12-17 DE 9929 只卖了十几秒，因此错过）。拉得久就重读一次列表。
	if time.Since(listedAt) > staleStockAfter {
		if fresh, err := p.listProducts(ctx, env); err == nil {
			allRaw = fresh
		} else {
			env.Logger().Warn("idcsmart: stock re-read after slow detail refresh failed", "err", err)
		}
	}
	for _, raw := range allRaw {
		if !p.monitored(raw) {
			continue
		}
		detail, ok := details[raw.ID]
		if !ok {
			if detail, err = p.loadDetail(ctx, env, raw.ID, raw.EventPromotions); err != nil {
				env.Logger().Warn("idcsmart: load product detail failed", "product_id", raw.ID, "err", err)
			}
		}
		stock := makeStock(raw.StockControl, raw.Qty)
		if detail != nil && len(detail.recommends) > 0 {
			for _, rc := range detail.recommends {
				out.Products = append(out.Products, p.recommendProduct(raw, rc, detail, stock, currency))
			}
		} else {
			out.Products = append(out.Products, p.baseProduct(raw, detail, stock, currency))
		}
	}
	if len(out.Products) == 0 {
		return domain.Catalog{}, errors.New("idcsmart: no mf_cloud products found")
	}
	return out, nil
}

// staleStockAfter 详情加载超过这个时长，报库存前重读一次商品列表（测试可调）。
var staleStockAfter = 2 * time.Second

// listProducts 拉全部商品列表（含库存 stock_control / qty）。
func (p *Provider) listProducts(ctx context.Context, env provider.Env) ([]rawProduct, error) {
	var allRaw []rawProduct
	for page := 1; page <= 20; page++ {
		var listResp struct {
			List  []rawProduct `json:"list"`
			Count int          `json:"count"`
		}
		path := fmt.Sprintf("/console/v1/product?page=%d&limit=100", page)
		if err := p.call(ctx, env, http.MethodGet, path, nil, &listResp, false); err != nil {
			return nil, fmt.Errorf("catalog: %w", err)
		}
		allRaw = append(allRaw, listResp.List...)
		if len(listResp.List) < 100 || (listResp.Count > 0 && len(allRaw) >= listResp.Count) {
			break
		}
	}
	return allRaw, nil
}

// monitored 商品是否在监控范围内（云服务器模块，且在配置的商品 ID 列表里）。
func (p *Provider) monitored(raw rawProduct) bool {
	return raw.Module == "mf_cloud" && (len(p.productIDs) == 0 || p.productIDs[raw.ID])
}

// RefreshProduct 实现 provider.ProductRefresher：直查 /console/v1/product/{id}/stock 更新库存。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	pid, _, err := parseProductKey(current.ID)
	if err != nil {
		return domain.Product{}, err
	}
	stock, err := p.fetchStock(ctx, env, pid)
	if err != nil {
		return domain.Product{}, err
	}
	updated := current
	updated.Stock = stock
	return updated, nil
}

func (p *Provider) fetchStock(ctx context.Context, env provider.Env, pid int) (domain.Stock, error) {
	var resp struct {
		Product struct {
			ID           int `json:"id"`
			StockControl int `json:"stock_control"`
			Qty          int `json:"qty"`
		} `json:"product"`
	}
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/console/v1/product/%d/stock", pid), nil, &resp, false); err != nil {
		return domain.Stock{}, err
	}
	if resp.Product.ID == 0 {
		return domain.Stock{}, fmt.Errorf("idcsmart: product %d stock response missing product", pid)
	}
	return makeStock(resp.Product.StockControl, resp.Product.Qty), nil
}

func makeStock(stockControl, qty int) domain.Stock {
	if stockControl == 1 {
		q := max(qty, 0)
		if q <= 0 {
			zero := 0
			return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: "sold_out"}
		}
		return domain.Stock{Status: domain.StockIn, Qty: &q}
	}
	return domain.Stock{Status: domain.StockIn}
}

func (p *Provider) recommendProduct(raw rawProduct, rc rawRecommendConfig, detail *productDetail, stock domain.Stock, currency string) domain.Product {
	extra := map[string]string{}
	if rc.SystemDiskType != "" {
		extra["disk_type"] = rc.SystemDiskType
	}
	if rc.IPNum > 0 {
		extra["ipv4"] = strconv.Itoa(rc.IPNum)
	}
	if promo := bestPromotion(detail.promotions, domain.CycleMonthly, time.Now()); promo != nil {
		extra["event_promotion"] = promo.Name
	}
	var prices []domain.Price
	for _, d := range detail.durations[rc.ID] {
		cycle := mapDurationCycle(d.Num, d.Unit)
		if cycle == "" {
			continue
		}
		amount := parseRawMoney(d.Price, currency)
		prices = append(prices, domain.Price{Cycle: cycle, Amount: amount, RefID: strconv.Itoa(d.ID)})
	}
	if len(prices) == 0 {
		if amount := parseRawMoney(raw.Price, currency); amount.Cents > 0 {
			prices = append(prices, domain.Price{Cycle: domain.CycleMonthly, Amount: amount})
		}
	}
	var osList []domain.Choice
	for _, img := range detail.images {
		osList = append(osList, domain.Choice{Value: strconv.Itoa(img.ID), Label: img.Name})
	}
	return domain.Product{
		ID:       fmt.Sprintf("%d:%d", raw.ID, rc.ID),
		Group:    strconv.Itoa(raw.ID),
		Category: nonEmpty(raw.GroupFirstName, raw.GroupSecondName, raw.Name),
		Region:   htmlutil.NormalizeRegion(raw.GroupSecondName, raw.Name),
		Line:     htmlutil.InferLine(raw.Name, raw.Description),
		Name:     strings.TrimSpace(raw.Name) + " · " + strings.TrimSpace(rc.Name),
		URL:      p.baseURL + "/store/cloud-servers.html",
		Specs: domain.Specs{
			CPU:           strconv.Itoa(rc.CPU),
			RAMMB:         rc.Memory * 1024,
			DiskGB:        rc.SystemDiskSize,
			BandwidthMbps: rc.BW,
			TrafficGB:     rc.Flow,
			Location:      raw.GroupSecondName,
			Extra:         extra,
		},
		Prices:      prices,
		Stock:       stock,
		OSTemplates: osList,
	}
}

func (p *Provider) baseProduct(raw rawProduct, detail *productDetail, stock domain.Stock, currency string) domain.Product {
	var prices []domain.Price
	if amount := parseRawMoney(raw.Price, currency); amount.Cents > 0 {
		prices = append(prices, domain.Price{Cycle: domain.CycleMonthly, Amount: amount})
	}
	var osList []domain.Choice
	if detail != nil {
		for _, img := range detail.images {
			osList = append(osList, domain.Choice{Value: strconv.Itoa(img.ID), Label: img.Name})
		}
	}
	return domain.Product{
		ID:       strconv.Itoa(raw.ID),
		Group:    strconv.Itoa(raw.ID),
		Category: nonEmpty(raw.GroupFirstName, raw.GroupSecondName),
		Region:   htmlutil.NormalizeRegion(raw.GroupSecondName, raw.Name),
		Line:     htmlutil.InferLine(raw.Name, raw.Description),
		Name:     strings.TrimSpace(raw.Name),
		URL:      p.baseURL + "/store/cloud-servers.html",
		Specs: domain.Specs{
			Location: raw.GroupSecondName,
		},
		Prices:      prices,
		Stock:       stock,
		OSTemplates: osList,
	}
}

type detailCacheState int

const (
	detailMissing detailCacheState = iota
	detailFresh
	detailStale
)

func (p *Provider) detailState(pid int) detailCacheState {
	p.mu.Lock()
	defer p.mu.Unlock()
	cached := p.detailCache[pid]
	switch {
	case cached == nil:
		return detailMissing
	case time.Since(cached.fetchedAt) < metaCacheTTL:
		return detailFresh
	default:
		return detailStale
	}
}

func (p *Provider) loadDetail(ctx context.Context, env provider.Env, pid int, listPromos []rawEventPromotion) (*productDetail, error) {
	return p.loadDetailOpt(ctx, env, pid, listPromos, true)
}

// loadDetailOpt refresh=false 时过期缓存照用（本轮不重拉）；重拉失败时也退回过期缓存，商品不会丢规格和价格。
func (p *Provider) loadDetailOpt(ctx context.Context, env provider.Env, pid int, listPromos []rawEventPromotion, refresh bool) (*productDetail, error) {
	p.mu.Lock()
	cached := p.detailCache[pid]
	if cached != nil && (!refresh || time.Since(cached.fetchedAt) < metaCacheTTL) {
		if len(listPromos) > 0 {
			copied := *cached
			copied.promotions = append([]rawEventPromotion(nil), listPromos...)
			p.detailCache[pid] = &copied
			cached = &copied
		}
		p.mu.Unlock()
		return cached, nil
	}
	p.mu.Unlock()
	var orderPage struct {
		DataCenter []struct {
			City []struct {
				Area []struct {
					RecommendConfig []rawRecommendConfig `json:"recommend_config"`
				} `json:"area"`
			} `json:"city"`
		} `json:"data_center"`
		Config struct {
			RandSSHPort int `json:"rand_ssh_port"`
		} `json:"config"`
	}
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/console/v1/product/%d/mf_cloud/order_page?billing_cycle=recurring_prepayment&scene=recommend", pid), nil, &orderPage, false); err != nil {
		return cached, err
	}
	detail := &productDetail{
		fetchedAt:   time.Now(),
		randSSHPort: orderPage.Config.RandSSHPort,
		durations:   map[int][]rawDuration{},
		promotions:  listPromos,
	}
	for _, dc := range orderPage.DataCenter {
		for _, city := range dc.City {
			for _, area := range city.Area {
				detail.recommends = append(detail.recommends, area.RecommendConfig...)
			}
		}
	}
	// OS 镜像
	var imgResp struct {
		List []struct {
			Name  string     `json:"name"`
			Image []rawImage `json:"image"`
		} `json:"list"`
	}
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/console/v1/product/%d/mf_cloud/image", pid), nil, &imgResp, false); err == nil {
		for _, group := range imgResp.List {
			detail.images = append(detail.images, group.Image...)
		}
	}
	// 活动促销（列表接口未带全时补拉一次）
	if len(detail.promotions) == 0 {
		var promoResp struct {
			List []rawEventPromotion `json:"list"`
		}
		if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("/console/v1/event_promotion/product/%d/event_promotion", pid), nil, &promoResp, false); err == nil {
			detail.promotions = promoResp.List
		}
	}
	// 每个推荐套餐的周期价格
	for _, rc := range detail.recommends {
		reqBody := map[string]any{
			"data_center_id":      rc.DataCenterID,
			"line_id":             rc.LineID,
			"cpu":                 rc.CPU,
			"memory":              rc.Memory,
			"system_disk":         map[string]any{"size": rc.SystemDiskSize, "disk_type": cmp.Or(rc.SystemDiskType, "SSD")},
			"ip_num":              max(rc.IPNum, 1),
			"recommend_config_id": rc.ID,
			"billing_cycle":       "recurring_prepayment",
		}
		if rc.BillType == "bw" {
			reqBody["bw"] = rc.BW
		} else {
			reqBody["flow"] = rc.Flow
			if rc.BW > 0 {
				reqBody["bw"] = rc.BW
			}
		}
		var durs []rawDuration
		if err := p.call(ctx, env, http.MethodPost, fmt.Sprintf("/console/v1/product/%d/mf_cloud/duration", pid), reqBody, &durs, false); err == nil {
			detail.durations[rc.ID] = durs
		}
	}
	p.mu.Lock()
	p.detailCache[pid] = detail
	p.mu.Unlock()
	return detail, nil
}

func (p *Provider) ensureCurrency(ctx context.Context, env provider.Env) string {
	p.mu.Lock()
	cur := p.siteCurrency
	p.mu.Unlock()
	if cur != "" {
		return cur
	}
	var common struct {
		CurrencyCode string `json:"currency_code"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/console/v1/common", nil, &common, false); err == nil && common.CurrencyCode != "" {
		cur = strings.ToUpper(strings.TrimSpace(common.CurrencyCode))
		p.mu.Lock()
		p.siteCurrency = cur
		p.mu.Unlock()
		return cur
	}
	return p.currency
}

func (p *Provider) ensureGateways(ctx context.Context, env provider.Env) []string {
	p.mu.Lock()
	cached := p.gateways
	p.mu.Unlock()
	if len(cached) > 0 {
		return cached
	}
	var resp struct {
		List []struct {
			Name string `json:"name"`
		} `json:"list"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/console/v1/gateway", nil, &resp, false); err != nil {
		return nil
	}
	out := make([]string, 0, len(resp.List))
	for _, g := range resp.List {
		if g.Name != "" {
			out = append(out, g.Name)
		}
	}
	p.mu.Lock()
	p.gateways = out
	p.mu.Unlock()
	return out
}

// ---- transport ----

// call 调 /console/v1 JSON 接口；withAuth=true 时附加 Bearer JWT。
const listPathPrefix = "/console/v1/product?"

// warmClearance 站点在 Cloudflare 后面、会话还没有 cf_clearance 时，先请求一次商品列表（唯一给可解质询的接口），
// 由出口层过质询并把 cf_clearance 写进会话与共享缓存，后续接口才不会被硬拦。
func (p *Provider) warmClearance(ctx context.Context, env provider.Env, path string) {
	if !p.cfFront.Load() || strings.HasPrefix(path, listPathPrefix) || env.Session == nil || env.Session.Cookie(cfClearanceCookie) != "" {
		return
	}
	_ = p.call(ctx, env, http.MethodGet, listPathPrefix+"page=1&limit=1", nil, nil, false)
}

// noteCloudflare 记下站点在 Cloudflare 后面：会话里有了 cf_clearance，或请求被 Cloudflare 质询 / 拦截。
func (p *Provider) noteCloudflare(env provider.Env, resp *fetch.Response, err error) {
	if (env.Session != nil && env.Session.Cookie(cfClearanceCookie) != "") || fetch.IsChallenge(err) || fetch.IsCloudflareBlock(resp) {
		p.cfFront.Store(true)
	}
}

const cfClearanceCookie = "cf_clearance"

func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body any, out any, withAuth bool) error {
	p.warmClearance(ctx, env, path)
	header := http.Header{
		"Accept":   {"application/json"},
		"Language": {"zh-cn"},
		"Origin":   {p.baseURL},
		"Referer":  {p.baseURL + "/"},
	}
	if withAuth {
		jwt := sessionJWT(env.Session)
		if jwt == "" {
			return provider.ErrSessionExpired
		}
		header.Set("Authorization", "Bearer "+jwt)
	}
	req := &fetch.Request{Method: method, URL: p.baseURL + path, Header: header}
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = encoded
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	p.noteCloudflare(env, resp, err)
	if err != nil {
		return err
	}
	if withAuth && resp.StatusCode == http.StatusUnauthorized && path != "/console/v1/login" {
		return provider.ErrSessionExpired
	}
	var envResp apiEnvelope
	if err := json.Unmarshal(resp.Body, &envResp); err != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return &apiError{httpStatus: resp.StatusCode, message: strings.TrimSpace(string(resp.Body[:min(len(resp.Body), 200)]))}
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	// 部分插件接口（如 event_promotion）直接返回裸 JSON 对象而不包 {status, msg, data}。
	if envResp.Status == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			return nil
		}
		return json.Unmarshal(resp.Body, out)
	}
	if withAuth && (envResp.Status == 401 || envResp.Status == 405) && path != "/console/v1/login" {
		return provider.ErrSessionExpired
	}
	if resp.StatusCode >= http.StatusBadRequest || envResp.Status != 200 {
		return &apiError{
			httpStatus: resp.StatusCode,
			apiStatus:  envResp.Status,
			message:    cmp.Or(envResp.Msg, http.StatusText(resp.StatusCode)),
			data:       envResp.Data,
		}
	}
	if out == nil || len(envResp.Data) == 0 || string(envResp.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envResp.Data, out); err != nil {
		return fmt.Errorf("decode %s data: %w", path, err)
	}
	return nil
}

// ---- helpers ----

func parseProductKey(key string) (pid, recID int, err error) {
	pStr, rStr, hasRec := strings.Cut(strings.TrimSpace(key), ":")
	pid, err = strconv.Atoi(pStr)
	if err != nil || pid <= 0 {
		return 0, 0, fmt.Errorf("idcsmart: invalid product id %q", key)
	}
	if hasRec {
		recID, err = strconv.Atoi(rStr)
		if err != nil || recID <= 0 {
			return 0, 0, fmt.Errorf("idcsmart: invalid recommend_config id in %q", key)
		}
	}
	return pid, recID, nil
}

func mapDurationCycle(num int, unit string) domain.BillingCycle {
	months := num
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "month", "months":
	case "year", "years":
		months = num * 12
	default:
		return ""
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
	default:
		return ""
	}
}

func parseRawFloat(raw json.RawMessage) float64 {
	s := strings.TrimSpace(strings.Trim(string(raw), `"`))
	if s == "" || s == "null" {
		return 0
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func parseRawMoney(raw json.RawMessage, currency string) domain.Money {
	return domain.Money{Cents: int64(math.Round(parseRawFloat(raw) * 100)), Currency: currency}
}

func bestPromotion(promos []rawEventPromotion, cycle domain.BillingCycle, now time.Time) *rawEventPromotion {
	unix := now.Unix()
	var eligible []rawEventPromotion
	for _, ep := range promos {
		if ep.ID <= 0 {
			continue
		}
		if ep.StartTime > 0 && unix < ep.StartTime {
			continue
		}
		if ep.EndTime > 0 && unix > ep.EndTime {
			continue
		}
		if ep.CycleLimit == 1 && len(ep.Cycle) > 0 && cycle != "" {
			matched := false
			for _, c := range ep.Cycle {
				if strings.EqualFold(c, string(cycle)) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		eligible = append(eligible, ep)
	}
	if len(eligible) == 0 {
		return nil
	}
	sort.Slice(eligible, func(i, j int) bool {
		return parseRawFloat(eligible[i].Value) > parseRawFloat(eligible[j].Value)
	})
	picked := eligible[0]
	return &picked
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, part := range parts {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}
