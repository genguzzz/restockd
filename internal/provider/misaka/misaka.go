// Package misaka 适配 Misaka.io（www.misaka.io）：官网各地区页（/locations/<地区>）公开列出全部云服务器套餐与库存。
//
//   - 目录：逐个抓地区页（默认全部 38 个，可用 locations 只看部分），解析页面 SSR 数据里的 inventory 对象
//     （seroval 写成的 JS 字面量，见 seroval.go）：{<机房 ID>: [{id, slug, name, vcores, memory, disk, transfer,
//     routing_profile, price_monthly/semiannual/annual, available, unavailable_reason, tags}]}。
//   - 库存：available 为真即有货（页面显示 Deploy），否则无货（Sold out），无数量；无货原因取 unavailable_reason。
//   - 商品 ID：<机房 ID>/<套餐 slug>（如 hkg12/s3n-1c1g），补货前后不变。价格为 USD。
//   - 控制台 app.misaka.io 是 SPA + JSON API，开机要账号余额，暂不支持登录与下单。
package misaka

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Kind 注册名。
const Kind = "misaka"

const (
	defaultBaseURL  = "https://www.misaka.io"
	configLocations = "locations"
	currency        = "USD"
	// fetchWorkers 同时抓取的地区页数：38 页串行要近一分钟，并发 4 页足够且对站点温和。
	fetchWorkers = 4
	// parseAttempts / retryDelay 地区页解析失败时的重抓次数与间隔。
	parseAttempts = 2
)

var retryDelay = 2 * time.Second

// defaultLocations 官网 /locations 列出的全部地区 slug。
var defaultLocations = []string{
	"amsterdam", "ashburn", "athens", "berlin", "bordeaux", "brussels", "bucharest", "copenhagen", "dublin",
	"frankfurt", "hongkong", "istanbul", "johannesburg", "kansas", "kyiv", "lagos", "lisbon", "london",
	"losangeles", "madrid", "marseille", "miami", "milan", "montreal", "newyork", "oslo", "prague", "sanjose",
	"saopaulo", "seattle", "singapore", "stockholm", "taipei", "tokyo", "vienna", "warsaw", "zagreb", "zurich",
}

// regionLabels 地区 slug -> 规范化地区（与其它站点的「国家 城市」写法一致，便于跨站筛选）。
var regionLabels = map[string]string{
	"amsterdam": "荷兰 阿姆斯特丹", "ashburn": "美国 华盛顿", "athens": "希腊 雅典", "berlin": "德国 柏林",
	"bordeaux": "法国 波尔多", "brussels": "比利时 布鲁塞尔", "bucharest": "罗马尼亚 布加勒斯特", "copenhagen": "丹麦 哥本哈根",
	"dublin": "爱尔兰 都柏林", "frankfurt": "德国 法兰克福", "hongkong": "中国香港", "istanbul": "土耳其 伊斯坦布尔",
	"johannesburg": "南非 约翰内斯堡", "kansas": "美国 堪萨斯城", "kyiv": "乌克兰 基辅", "lagos": "尼日利亚 拉各斯",
	"lisbon": "葡萄牙 里斯本", "london": "英国 伦敦", "losangeles": "美国 洛杉矶", "madrid": "西班牙 马德里",
	"marseille": "法国 马赛", "miami": "美国 迈阿密", "milan": "意大利 米兰", "montreal": "加拿大 蒙特利尔",
	"newyork": "美国 纽约", "oslo": "挪威 奥斯陆", "prague": "捷克 布拉格", "sanjose": "美国 圣何塞",
	"saopaulo": "巴西 圣保罗", "seattle": "美国 西雅图", "singapore": "新加坡", "stockholm": "瑞典 斯德哥尔摩",
	"taipei": "中国台湾", "tokyo": "日本 东京", "vienna": "奥地利 维也纳", "warsaw": "波兰 华沙",
	"zagreb": "克罗地亚 萨格勒布", "zurich": "瑞士 苏黎世",
}

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:              Kind,
		Name:              "Misaka.io",
		Description:       "www.misaka.io：逐个抓官网地区页，监控各机房云服务器套餐库存与 USD 价格（月付 / 半年 / 年付）",
		Caps:              provider.Capabilities{Catalog: true, ProductRefresh: true},
		DefaultInterval:   180 * time.Second,
		SuggestedInterval: 120 * time.Second,
		IntervalNote:      "每个地区一页，全部 38 个地区每轮 38 次请求；只关心少数地区时用 locations 缩小范围再缩短间隔",
		DefaultFetch:      domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configLocations, Label: "只看这些地区", Type: provider.FieldList, Placeholder: "hongkong, tokyo, losangeles", Help: "官网 /locations/<地区> 的 slug；留空监控全部 38 个地区"},
		},
	}
}

// Provider Misaka 实现。
type Provider struct {
	baseURL   string
	locations []string
}

var (
	_ provider.Provider         = (*Provider)(nil)
	_ provider.ProductRefresher = (*Provider)(nil)
)

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	locations := provider.SplitList(site.Config[configLocations])
	for i, loc := range locations {
		locations[i] = strings.ToLower(loc)
	}
	if len(locations) == 0 {
		locations = defaultLocations
	}
	return &Provider{baseURL: cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL), locations: locations}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// Catalog 实现 provider.Provider：并发抓全部地区页，任一页失败整轮失败（避免把没抓到的地区误判为下架）。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	results := make([][]domain.Product, len(p.locations))
	errs := make([]error, len(p.locations))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(fetchWorkers, len(p.locations)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i], errs[i] = p.fetchLocation(ctx, env, p.locations[i])
			}
		}()
	}
	for i := range p.locations {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return domain.Catalog{}, err
	}
	var products []domain.Product
	for _, items := range results {
		products = append(products, items...)
	}
	return domain.Catalog{Products: products}, nil
}

// RefreshProduct 实现 provider.ProductRefresher：只抓商品所在地区页。
func (p *Provider) RefreshProduct(ctx context.Context, env provider.Env, current domain.Product) (domain.Product, error) {
	location := current.Specs.Extra["location"]
	if location == "" {
		return domain.Product{}, provider.ErrNotSupported
	}
	items, err := p.fetchLocation(ctx, env, location)
	if err != nil {
		return domain.Product{}, err
	}
	for _, item := range items {
		if item.ID == current.ID {
			return item, nil
		}
	}
	return domain.Product{}, fmt.Errorf("location %s: product %s not found", location, current.ID)
}

func (p *Provider) locationURL(location string) string {
	return p.baseURL + "/locations/" + location
}

// fetchLocation 抓一个地区页并解析；页面能打开但解析不出套餐时（站点重新部署的瞬间偶尔会渲染出空的 inventory）
// 稍等再抓一次，仍失败才报错。HTTP 层面的失败由出口层负责换出口重试。
func (p *Provider) fetchLocation(ctx context.Context, env provider.Env, location string) ([]domain.Product, error) {
	pageURL := p.locationURL(location)
	var lastErr error
	for attempt := range parseAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDelay):
			}
		}
		resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: pageURL})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: pageURL}
		}
		products, err := parseLocation(resp.Body, location, pageURL)
		if err == nil {
			return products, nil
		}
		lastErr = fmt.Errorf("location %s: %w (title %q, %d bytes)", location, err, htmlutil.Title(resp.Body), len(resp.Body))
		env.Logger().Warn("misaka: location page without plans", "location", location, "attempt", attempt+1, "err", err)
	}
	return nil, lastErr
}

// metroInfo 地区页的地区信息（metro 对象）。
type metroInfo struct {
	name, city, country string
	// facilities 机房 ID -> 机房名（如 nrt04 -> Equinix TY8）。
	facilities map[string]string
}

func parseMetro(src string) metroInfo {
	info := metroInfo{facilities: map[string]string{}}
	raw, err := parseSerovalAt(src, "{metro:")
	if err != nil {
		return info
	}
	metro, _ := raw.(map[string]any)
	info.name, info.city, info.country = str(metro["name"]), str(metro["city"]), str(metro["country"])
	centers, _ := metro["dataCenters"].([]any)
	for _, item := range centers {
		if dc, ok := item.(map[string]any); ok && str(dc["id"]) != "" {
			info.facilities[str(dc["id"])] = str(dc["facility"])
		}
	}
	return info
}

func parseLocation(body []byte, location, pageURL string) ([]domain.Product, error) {
	src := string(body)
	raw, err := parseSerovalAt(src, "inventory:")
	if err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	inventory, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("inventory: not an object")
	}
	metro := parseMetro(src)
	metroName := cmp.Or(metro.name, metro.city, location)
	region := cmp.Or(regionLabels[location], htmlutil.NormalizeRegion(metro.city, metro.name, metro.country), metro.city, metroName)

	regionIDs := make([]string, 0, len(inventory))
	for id := range inventory {
		regionIDs = append(regionIDs, id)
	}
	sort.Strings(regionIDs)
	var products []domain.Product
	for _, regionID := range regionIDs {
		plans, _ := inventory[regionID].([]any)
		for _, item := range plans {
			plan, ok := item.(map[string]any)
			if !ok {
				continue
			}
			product, ok := planProduct(plan, regionID, location, pageURL)
			if !ok {
				continue
			}
			product.Group = metroName
			product.Region = region
			product.Specs.Location = cmp.Or(metro.facilities[regionID], metroName)
			if metro.country != "" {
				product.Specs.Extra["country"] = metro.country
			}
			products = append(products, product)
		}
	}
	if len(products) == 0 {
		idx := strings.Index(src, "inventory:")
		return nil, fmt.Errorf("inventory: no plans found (page layout changed?): %q", src[idx:min(idx+80, len(src))])
	}
	return products, nil
}

func planProduct(plan map[string]any, regionID, location, pageURL string) (domain.Product, bool) {
	slug, name := str(plan["slug"]), str(plan["name"])
	available, hasAvailable := plan["available"].(bool)
	if slug == "" || name == "" || !hasAvailable {
		return domain.Product{}, false
	}
	family := ""
	if tags, _ := plan["tags"].([]any); len(tags) > 0 {
		family = str(tags[0])
	}
	routing := str(plan["routing_profile"])
	product := domain.Product{
		ID:       regionID + "/" + slug,
		Name:     name,
		Line:     routing,
		Category: nonEmpty(family, routing),
		URL:      pageURL,
		Specs: domain.Specs{
			CPU:       intString(plan["vcores"]),
			RAMMB:     int(num(plan["memory"])),
			DiskGB:    int(num(plan["disk"]) / 1024),
			TrafficGB: int(num(plan["transfer"])),
			Extra: map[string]string{
				"location":  location,
				"region_id": regionID,
				"plan_id":   intString(plan["id"]),
				"slug":      slug,
			},
		},
	}
	if model := str(plan["network_billing_model"]); model != "" {
		product.Specs.Extra["transfer_billing"] = model
	}
	if family != "" {
		product.Specs.Extra["family"] = family
	}
	for _, cycle := range []struct {
		key   string
		cycle domain.BillingCycle
	}{
		{"price_monthly", domain.CycleMonthly},
		{"price_semiannual", domain.CycleSemiannually},
		{"price_annual", domain.CycleAnnually},
	} {
		if amount, ok := plan[cycle.key].(float64); ok && amount > 0 {
			product.Prices = append(product.Prices, domain.Price{Cycle: cycle.cycle, Amount: domain.Money{Cents: int64(math.Round(amount * 100)), Currency: currency}})
		}
	}
	if available {
		product.Stock = domain.Stock{Status: domain.StockIn}
	} else {
		zero := 0
		product.Stock = domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: cmp.Or(str(plan["unavailable_reason"]), "sold_out")}
	}
	return product, true
}

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func intString(v any) string {
	f, ok := v.(float64)
	if !ok {
		return ""
	}
	return strconv.FormatInt(int64(f), 10)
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
