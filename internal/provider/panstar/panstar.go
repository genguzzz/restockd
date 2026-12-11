// Package panstar 适配派大星云 PanstarCloud（panstar.ai）：自研 Next.js 前端 + JSON 接口，监控目录、自动登录与锁单（见 auth.go、order.go）。
//
//   - 目录：GET /api/ecs/catalog/regions → /catalog/products-by-region?regionId=N → /catalog/plans?productId=N，
//     公开接口、无需登录；可用 regions 配置只看部分地区以减少请求量（全站一次约 50 个请求）。
//   - 响应加密：带 X-Api-Encrypt: 1 时 body 为 {"ciphertext": base64}，用 AES-GCM 解密，
//     IV 在 X-Api-Encrypt-Iv（base64 12 字节），密钥是前端代码里的静态值（可配置，站点换钥时改 config）。
//   - 价格：plan.price 为美分 / 月；周期取 billingCyclePolicy.supportedPurchaseCycles，
//     年付按 yearlyBillableMonths 计费（默认付 10 个月送 2 个月），与前端算法一致。
//   - 库存：levelStockBenefit 启用时取其公开库存，否则 effectiveStock / stock；都没有时看 stockAvailable 与 stockState。
//   - 首页受 Cloudflare 托管质询保护，但带 Accept: application/json 的 /api 请求直接放行，默认直连。
package panstar

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "panstar"

const (
	defaultBaseURL = "https://panstar.ai"
	// defaultAPIKey 前端 chunk 中的响应解密密钥（AES-256-GCM，base64）。
	defaultAPIKey = "26lAIOdVLW74vJFTawTAiA79kXTtdlibFh49gt+j5Zk="
	currency      = "USD"
	configRegions = "regions"
	configAPIKey  = "api_key"
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "PanstarCloud 派大星",
		Description:     "panstar.ai（自研 JSON 接口，响应 AES-GCM 加密）：按地区 → 商品 → 套餐抓取经典云服务器的库存与月 / 季 / 半年 / 年付价格",
		Caps:            provider.Capabilities{Catalog: true, ProductRefresh: true, Order: true, Coupon: true, SessionCheck: true, Login: true},
		Captcha:         []solver.Kind{solver.KindTurnstile},
		MinInterval:     2 * time.Minute,
		DefaultInterval: 3 * time.Minute,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configRegions, Label: "只看这些地区", Type: provider.FieldList, Placeholder: "6,10", Help: "地区 ID（/servers?regionId=N）或地区名（如 洛杉矶）；留空为全部地区"},
			{Key: configAPIKey, Label: "响应解密密钥", Type: provider.FieldText, Default: defaultAPIKey, Help: "前端代码里的 AES-GCM 密钥（base64）；站点换钥导致解密失败时再改"},
		},
	}
}

// Provider PanstarCloud 实现。
type Provider struct {
	baseURL string
	regions map[string]bool
	aead    cipher.AEAD

	// plans 目录里见过的套餐（planId → 所属商品与可购周期），下单时据此取镜像列表与默认周期。
	mu    sync.Mutex
	plans map[int]planRef
}

var (
	_ provider.ProductRefresher = (*Provider)(nil)
	_ provider.Orderer          = (*Provider)(nil)
	_ provider.SessionChecker   = (*Provider)(nil)
	_ provider.Authenticator    = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cmp.Or(site.Config[configAPIKey], defaultAPIKey)))
	if err != nil {
		return nil, fmt.Errorf("panstar: invalid api_key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("panstar: invalid api_key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	regions := map[string]bool{}
	for _, region := range provider.SplitList(site.Config[configRegions]) {
		regions[strings.ToLower(region)] = true
	}
	return &Provider{baseURL: strings.TrimRight(cmp.Or(site.BaseURL, defaultBaseURL), "/"), regions: regions, aead: aead, plans: map[int]planRef{}}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- 接口结构 ----

type rawRegion struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	PlaceName string `json:"placeName"`
	Icon      string `json:"icon"`
	Status    *int   `json:"status"`
}

type rawProduct struct {
	ID                int    `json:"id"`
	Name              string `json:"name"`
	Description       string `json:"description"`
	Status            *int   `json:"status"`
	ProductNodeID     int    `json:"productNodeId"`
	ProductNodeName   string `json:"productNodeName"`
	ProductRegionID   int    `json:"productRegionId"`
	ProductRegionName string `json:"productRegionName"`
	ProductTypeName   string `json:"productTypeName"`
	DCLabel           string `json:"dcLabel"`
	DisplayBadge      string `json:"displayBadge"`
	DisplayGroupName  string `json:"displayGroupName"`
	MemoryType        string `json:"memoryType"`
	DiskType          string `json:"diskType"`
	ProductRegion     *struct {
		PlaceName string `json:"placeName"`
		Icon      string `json:"icon"`
	} `json:"productRegion"`
	NetworkLineProfile *struct {
		Name           string `json:"name"`
		TechnicalRoute string `json:"technicalRoute"`
	} `json:"networkLineProfile"`
}

type rawPlan struct {
	ID                     int      `json:"id"`
	ProductID              int      `json:"productId"`
	Name                   string   `json:"name"`
	PlanGroupName          string   `json:"planGroupName"`
	CPU                    float64  `json:"cpu"`
	CPUServiceMode         string   `json:"cpuServiceMode"`
	Memory                 int      `json:"memory"`
	Disk                   int      `json:"disk"`
	Traffic                int      `json:"traffic"`
	Bandwidth              int      `json:"bindwidth"`
	Price                  *float64 `json:"price"`
	MonthlyPrice           *float64 `json:"monthlyPrice"`
	AnnualPrice            *float64 `json:"annualPrice"`
	Cycle                  int      `json:"cycle"`
	Status                 *int     `json:"status"`
	Archived               int      `json:"archived"`
	Type                   int      `json:"type"`
	StockAvailable         *bool    `json:"stockAvailable"`
	Stock                  *int     `json:"stock"`
	EffectiveStock         *int     `json:"effectiveStock"`
	LevelStockPaused       any      `json:"levelStockPaused"`
	LevelStockResumeAt     *int64   `json:"levelStockResumeAt"`
	PresaleStartTime       *int64   `json:"presaleStartTime"`
	PresaleEndTime         *int64   `json:"presaleEndTime"`
	NetworkDeliveryDisplay *struct {
		Summary string `json:"summary"`
	} `json:"networkDeliveryDisplay"`
	LevelStockBenefit *struct {
		Enabled              bool   `json:"enabled"`
		Paused               any    `json:"paused"`
		StockState           string `json:"stockState"`
		PublicStock          *int   `json:"publicStock"`
		UserPurchasableStock *int   `json:"userPurchasableStock"`
		EffectiveTotalStock  *int   `json:"effectiveTotalStock"`
	} `json:"levelStockBenefit"`
	BillingCyclePolicy *struct {
		SupportedPurchaseCycles []int `json:"supportedPurchaseCycles"`
		YearlyServiceMonths     int   `json:"yearlyServiceMonths"`
		YearlyBillableMonths    int   `json:"yearlyBillableMonths"`
		YearlyDiscountEnabled   *bool `json:"yearlyDiscountEnabled"`
	} `json:"billingCyclePolicy"`
}

// active 站点约定 status 为 0 或缺省表示上架（与前端过滤一致）。
func active(status *int) bool { return status == nil || *status == 0 }

// ---- catalog ----

// Catalog 实现 provider.Provider：逐地区、逐商品拉取套餐。任一请求失败整体报错，避免误判下架。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	var regions []rawRegion
	if err := p.get(ctx, env, "/catalog/regions", &regions); err != nil {
		return domain.Catalog{}, err
	}
	var out domain.Catalog
	matched := 0
	for _, region := range regions {
		if !active(region.Status) || !p.wantRegion(region) {
			continue
		}
		matched++
		var products []rawProduct
		if err := p.get(ctx, env, "/catalog/products-by-region?regionId="+strconv.Itoa(region.ID), &products); err != nil {
			return domain.Catalog{}, err
		}
		for _, product := range products {
			if !active(product.Status) {
				continue
			}
			items, err := p.fetchPlans(ctx, env, region, product)
			if err != nil {
				return domain.Catalog{}, err
			}
			out.Products = append(out.Products, items...)
		}
	}
	if matched == 0 {
		return domain.Catalog{}, fmt.Errorf("panstar: no region matches %v (site has %d regions)", slices.Sorted(maps.Keys(p.regions)), len(regions))
	}
	return out, nil
}

// RefreshProduct 实现 provider.ProductRefresher：只重拉该套餐所属商品的套餐列表（一次请求）。
// 地区、线路等商品级信息沿用目录里的值，只更新套餐的规格、价格与库存。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	productID, _ := strconv.Atoi(current.Specs.Extra["product_id"])
	if productID == 0 {
		return domain.Product{}, provider.ErrNotSupported
	}
	regionID, _ := strconv.Atoi(current.Specs.Extra["region_id"])
	nodeID, _ := strconv.Atoi(current.Specs.Extra["node_id"])
	items, err := p.fetchPlans(ctx, env, rawRegion{ID: regionID}, rawProduct{ID: productID, ProductRegionID: regionID, ProductNodeID: nodeID})
	if err != nil {
		return domain.Product{}, err
	}
	for _, item := range items {
		if item.ID != current.ID {
			continue
		}
		item.Group, item.Category, item.Region, item.Line = current.Group, current.Category, current.Region, current.Line
		item.Specs.Location = current.Specs.Location
		extra := maps.Clone(current.Specs.Extra)
		maps.Copy(extra, item.Specs.Extra)
		item.Specs.Extra = extra
		return item, nil
	}
	return domain.Product{}, fmt.Errorf("panstar: plan %s no longer listed under product %d", current.ID, productID)
}

func (p *Provider) wantRegion(region rawRegion) bool {
	if len(p.regions) == 0 {
		return true
	}
	return p.regions[strconv.Itoa(region.ID)] || p.regions[strings.ToLower(region.Name)]
}

func (p *Provider) fetchPlans(ctx context.Context, env provider.Env, region rawRegion, product rawProduct) ([]domain.Product, error) {
	var plans []rawPlan
	if err := p.get(ctx, env, "/catalog/plans?productId="+strconv.Itoa(product.ID), &plans); err != nil {
		return nil, err
	}
	now := time.Now()
	items := make([]domain.Product, 0, len(plans))
	for _, plan := range plans {
		if !active(plan.Status) || plan.Archived != 0 {
			continue
		}
		p.rememberPlan(product.ID, plan)
		items = append(items, p.product(region, product, plan, now))
	}
	return items, nil
}

func (p *Provider) product(region rawRegion, product rawProduct, plan rawPlan, now time.Time) domain.Product {
	regionName := cmp.Or(product.ProductRegionName, region.Name)
	place := region.PlaceName
	if place == "" && product.ProductRegion != nil {
		place = product.ProductRegion.PlaceName
	}
	route := ""
	if product.NetworkLineProfile != nil {
		route = cmp.Or(product.NetworkLineProfile.TechnicalRoute, product.NetworkLineProfile.Name)
	}
	group := product.Name
	sub := strings.Join(nonEmpty(product.Name, product.DCLabel), " · ")
	name := plan.Name
	if plan.PlanGroupName != "" {
		name += " · " + plan.PlanGroupName
	}
	query := url.Values{}
	query.Set("regionId", strconv.Itoa(cmp.Or(product.ProductRegionID, region.ID)))
	if product.ProductNodeID > 0 {
		query.Set("nodeId", strconv.Itoa(product.ProductNodeID))
	}
	query.Set("productId", strconv.Itoa(product.ID))
	query.Set("planId", strconv.Itoa(plan.ID))
	item := domain.Product{
		ID:       strconv.Itoa(plan.ID),
		Group:    group,
		Category: nonEmpty(regionName, sub),
		Region:   htmlutil.NormalizeRegion(regionName, place, product.Name),
		Line:     cmp.Or(route, htmlutil.InferLine(product.Description, product.Name)),
		Name:     name,
		URL:      p.baseURL + "/servers?" + query.Encode(),
		Specs: domain.Specs{
			CPU:           strconv.FormatFloat(plan.CPU, 'f', -1, 64),
			RAMMB:         plan.Memory,
			DiskGB:        plan.Disk,
			BandwidthMbps: plan.Bandwidth,
			TrafficGB:     plan.Traffic,
			Location:      regionName,
			Extra: map[string]string{
				"product_id": strconv.Itoa(product.ID),
				"region_id":  strconv.Itoa(cmp.Or(product.ProductRegionID, region.ID)),
			},
		},
		Prices: prices(plan),
		Stock:  stock(plan, now),
	}
	if plan.NetworkDeliveryDisplay != nil {
		item.Specs.IPType = plan.NetworkDeliveryDisplay.Summary
	}
	for key, value := range map[string]string{
		"node_id": positive(product.ProductNodeID), "node": product.ProductNodeName, "dc": product.DCLabel, "place": place,
		"cpu_mode": plan.CPUServiceMode, "memory_type": product.MemoryType, "disk_type": product.DiskType, "badge": product.DisplayBadge,
	} {
		if value != "" {
			item.Specs.Extra[key] = value
		}
	}
	return item
}

var monthCycles = map[int]domain.BillingCycle{1: domain.CycleMonthly, 3: domain.CycleQuarterly, 6: domain.CycleSemiannually, 12: domain.CycleAnnually}

// prices 与前端一致：月价 = 年付套餐 annualPrice/12，否则 price；可购周期为 supportedPurchaseCycles 中
// 不短于套餐起购周期且能整除的值；年付在开启年付优惠时按 yearlyBillableMonths 计费。
func prices(plan rawPlan) []domain.Price {
	annualOnly := plan.Cycle == 12 && plan.AnnualPrice != nil && *plan.AnnualPrice > 0
	monthly := 0.0
	switch {
	case annualOnly:
		monthly = *plan.AnnualPrice / 12
	case plan.MonthlyPrice != nil:
		monthly = *plan.MonthlyPrice
	case plan.Price != nil:
		monthly = *plan.Price
	}
	if monthly <= 0 {
		return nil
	}
	base := baseMonths(plan)
	serviceMonths, billableMonths, yearlyDiscount := 12, 10, true
	if policy := plan.BillingCyclePolicy; policy != nil {
		if policy.YearlyServiceMonths > 0 {
			serviceMonths = policy.YearlyServiceMonths
		}
		if policy.YearlyBillableMonths >= 1 && policy.YearlyBillableMonths <= serviceMonths {
			billableMonths = policy.YearlyBillableMonths
		}
		if policy.YearlyDiscountEnabled != nil {
			yearlyDiscount = *policy.YearlyDiscountEnabled
		}
	}
	var out []domain.Price
	for _, months := range purchasableMonths(plan) {
		cycle := monthCycles[months]
		var total float64
		switch {
		case months == 12 && annualOnly:
			total = *plan.AnnualPrice
		case months == serviceMonths && base < serviceMonths && yearlyDiscount && billableMonths < serviceMonths:
			total = monthly * float64(billableMonths)
		default:
			total = monthly * float64(months)
		}
		out = append(out, domain.Price{Cycle: cycle, Amount: domain.Money{Cents: int64(math.Round(total)), Currency: currency}, RefID: strconv.Itoa(months)})
	}
	return out
}

// baseMonths 套餐起购周期（月）：plan.cycle 不是 1/3/6/12 时按月付。
func baseMonths(plan rawPlan) int {
	if _, ok := monthCycles[plan.Cycle]; ok {
		return plan.Cycle
	}
	return 1
}

// purchasableMonths 可购周期（月，升序）：supportedPurchaseCycles 中不短于起购周期且能整除的值。
func purchasableMonths(plan rawPlan) []int {
	cycles := []int{1, 3, 6, 12}
	if policy := plan.BillingCyclePolicy; policy != nil && len(policy.SupportedPurchaseCycles) > 0 {
		cycles = slices.Clone(policy.SupportedPurchaseCycles)
	}
	slices.Sort(cycles)
	base := baseMonths(plan)
	var out []int
	for _, months := range slices.Compact(cycles) {
		if _, ok := monthCycles[months]; ok && months >= base && months%base == 0 {
			out = append(out, months)
		}
	}
	return out
}

func truthy(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v == 1
	case string:
		return v == "1" || strings.EqualFold(v, "true")
	}
	return false
}

// stock 按前端逻辑判断：暂停（levelStockPaused）时有恢复时间为「公示中」，否则售罄；
// 有库存数量看数量，没有看 stockAvailable，再没有看 stockState；预售期内有货记为预售。
func stock(plan rawPlan, now time.Time) domain.Stock {
	benefit := plan.LevelStockBenefit
	paused := truthy(plan.LevelStockPaused)
	if plan.LevelStockPaused == nil && benefit != nil {
		paused = truthy(benefit.Paused)
	}
	state := ""
	if benefit != nil {
		state = benefit.StockState
	}
	zero := 0
	if paused {
		if plan.LevelStockResumeAt != nil && *plan.LevelStockResumeAt > now.Unix() {
			return domain.Stock{Status: domain.StockClosed, Qty: &zero, Reason: "opens " + time.Unix(*plan.LevelStockResumeAt, 0).UTC().Format(time.RFC3339)}
		}
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(state, "paused")}
	}
	var qty *int
	if benefit != nil && benefit.Enabled {
		qty = cmp.Or(benefit.PublicStock, benefit.UserPurchasableStock, benefit.EffectiveTotalStock)
	} else {
		qty = cmp.Or(plan.EffectiveStock, plan.Stock)
	}
	available := false
	switch {
	case qty != nil:
		if *qty < 0 {
			qty = &zero
		}
		available = *qty > 0
	case plan.StockAvailable != nil:
		available = *plan.StockAvailable
	default:
		switch strings.ToUpper(state) {
		case "IN_STOCK", "AVAILABLE", "LOW_STOCK":
			available = true
		case "SOLD_OUT":
		default:
			return domain.Stock{Status: domain.StockUnknown, Reason: state}
		}
	}
	if !available {
		if qty == nil {
			qty = &zero
		}
		return domain.Stock{Status: domain.StockOut, Qty: qty, Reason: cmp.Or(state, "sold_out")}
	}
	status := domain.StockIn
	if plan.PresaleStartTime != nil && plan.PresaleEndTime != nil && now.Unix() >= *plan.PresaleStartTime && now.Unix() < *plan.PresaleEndTime {
		status = domain.StockPreorder
	}
	return domain.Stock{Status: status, Qty: qty, Reason: state}
}

// ---- transport ----

type envelope struct {
	Code       *int            `json:"code"`
	Msg        string          `json:"msg"`
	MessageKey string          `json:"messageKey"`
	Data       json.RawMessage `json:"data"`
}

// codeTokenExpired 登录过期或未登录（messageKey Token_Expired）。
const codeTokenExpired = 10

// get 请求 /api/ecs 下的公开接口，按需解密并解出 data。
func (p *Provider) get(ctx context.Context, env provider.Env, path string, out any) error {
	return p.call(ctx, env, http.MethodGet, path, nil, out, false, nil)
}

// apiError 接口返回的业务错误（code 非 0）。
type apiError struct {
	httpStatus int
	code       int
	key        string
	msg        string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("http %d code %d %s: %s", e.httpStatus, e.code, e.key, e.msg)
}

// call 请求 /api/ecs 接口：body 非 nil 时按 JSON 发送；auth 为真时带会话里的 Bearer token。
// 站点对写接口校验「可信浏览器请求」（缺 Sec-Fetch-* 等头返回 code 741），这里按浏览器 fetch 的样子补齐。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body, out any, auth bool, extra http.Header) error {
	pageURL := p.baseURL + "/api/ecs" + path
	header := http.Header{
		"Accept":           {"application/json, text/plain, */*"},
		"Referer":          {p.baseURL + "/servers"},
		"X-Requested-With": {"XMLHttpRequest"},
		"X-Locale":         {"zh"},
		"Sec-Fetch-Site":   {"same-origin"},
		"Sec-Fetch-Mode":   {"cors"},
		"Sec-Fetch-Dest":   {"empty"},
	}
	if method != http.MethodGet {
		header.Set("Origin", p.baseURL)
	}
	for key, values := range extra {
		header[key] = values
	}
	if auth {
		token := sessionToken(env.Session)
		if token == "" {
			return provider.ErrSessionExpired
		}
		header.Set("Authorization", "Bearer "+token)
	}
	req := &fetch.Request{Method: method, URL: pageURL, Header: header}
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = encoded
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	plain, err := p.decrypt(resp)
	if err != nil {
		if resp.StatusCode != http.StatusOK {
			return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
		}
		return fmt.Errorf("panstar %s: %w", path, err)
	}
	var env2 envelope
	if err := json.Unmarshal(plain, &env2); err != nil {
		if resp.StatusCode != http.StatusOK {
			return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
		}
		return fmt.Errorf("panstar %s: decode: %w (body %q)", path, err, snippet(plain))
	}
	if resp.StatusCode == http.StatusUnauthorized || (env2.Code != nil && *env2.Code == codeTokenExpired) {
		if auth {
			return provider.ErrSessionExpired
		}
	}
	if env2.Code != nil && *env2.Code != 0 {
		return &apiError{httpStatus: resp.StatusCode, code: *env2.Code, key: env2.MessageKey, msg: env2.Msg}
	}
	if resp.StatusCode != http.StatusOK {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
	}
	if out == nil || len(env2.Data) == 0 || string(env2.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(env2.Data, out); err != nil {
		return fmt.Errorf("panstar %s: decode data: %w", path, err)
	}
	return nil
}

// decrypt 处理 X-Api-Encrypt 加密响应；未加密的原样返回。
func (p *Provider) decrypt(resp *fetch.Response) ([]byte, error) {
	if strings.TrimSpace(resp.Header.Get("X-Api-Encrypt")) != "1" {
		return resp.Body, nil
	}
	return decryptBody(p.aead, resp.Header.Get("X-Api-Encrypt-Iv"), resp.Body)
}

func decryptBody(aead cipher.AEAD, ivHeader string, body []byte) ([]byte, error) {
	iv, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ivHeader))
	if err != nil || len(iv) != aead.NonceSize() {
		return nil, fmt.Errorf("bad X-Api-Encrypt-Iv %q", ivHeader)
	}
	var wrapped struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil || wrapped.Ciphertext == "" {
		return nil, fmt.Errorf("encrypted response without ciphertext (body %q)", snippet(body))
	}
	sealed, err := base64.StdEncoding.DecodeString(wrapped.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("ciphertext: %w", err)
	}
	plain, err := aead.Open(nil, iv, sealed, nil)
	if err != nil {
		return nil, errors.New("decrypt failed (api_key changed?)")
	}
	return plain, nil
}

func snippet(body []byte) string {
	return strings.TrimSpace(string(body[:min(len(body), 160)]))
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func positive(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}
