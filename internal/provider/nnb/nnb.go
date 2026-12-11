// Package nnb 适配 NoBrand / NewNB Cloud（nnb.ltd）：自研 Nuxt 前端 + REST 接口；目录监控、登录（auth.go）与锁单（order.go）。
//
//   - 目录：GET https://api.nnb.ltd/api/v1/nodes，不需要登录。每个节点（node）是一个自选配置的机型：
//     CPU / 内存 / 硬盘在 limits 范围内自选，月价 = base + 超出最低配置的部分 × 单价（与站点前端算法一致），
//     所以「起价」就是最低配置下的 base，再加最便宜的主网卡月费（必选一张，通常为 0）。
//   - 金额单位：raw 为 1/10000 元（CNY）。
//   - 长周期：discounts 给出 3/6/12 个月的折扣百分比，价格 = floor(月价 × 月数 × (100 - 折扣) / 100)。
//   - 库存：status=active 且 orderable、provisionable、monthly_available 都为真才可下单。
//   - 下单页：https://nnb.ltd/dashboard/create?node=<id>（需登录）。
package nnb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// Kind 注册名。
const Kind = "nnb"

const (
	configAPIURL   = "api_url"
	defaultBaseURL = "https://nnb.ltd"
	defaultAPIURL  = "https://api.nnb.ltd"
	// rawPerCent raw 单位（1/10000 元）换算到分。
	rawPerCent = 100
)

func init() {
	provider.Register(meta(), New)
}

func meta() provider.Meta {
	return provider.Meta{
		Kind:            Kind,
		Name:            "NoBrand (NewNB)",
		Description:     "nnb.ltd（自研面板）：公开 /api/v1/nodes 监控各节点可售状态与最低配置起价（CNY）",
		Caps:            provider.Capabilities{Catalog: true, Order: true, Coupon: true, Login: true, SessionCheck: true},
		Captcha:         []solver.Kind{solver.KindTurnstile},
		MinInterval:     30 * time.Second,
		DefaultInterval: 60 * time.Second,
		DefaultFetch:    domain.FetchDirect,
		ConfigFields: []provider.Field{
			{Key: configAPIURL, Label: "API 地址", Type: provider.FieldText, Default: defaultAPIURL, Placeholder: defaultAPIURL, Help: "节点列表接口所在域名，留空用默认"},
		},
	}
}

// Provider NewNB 实现。
type Provider struct {
	baseURL string
	apiURL  string
}

// New 构造实例。
func New(site domain.Site) (provider.Provider, error) {
	return &Provider{
		baseURL: cmp.Or(strings.TrimRight(site.BaseURL, "/"), defaultBaseURL),
		apiURL:  cmp.Or(strings.TrimRight(strings.TrimSpace(site.Config[configAPIURL]), "/"), defaultAPIURL),
	}, nil
}

// Meta 实现 provider.Provider。
func (p *Provider) Meta() provider.Meta { return meta() }

// ---- 接口结构 ----

type money struct {
	Raw  int64  `json:"raw"`
	Yuan string `json:"yuan"`
}

type limit struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

type nic struct {
	ID           int      `json:"id"`
	Label        string   `json:"label"`
	Hint         string   `json:"hint"`
	MonthlyPrice money    `json:"monthly_price"`
	CMCCNAT      bool     `json:"cmcc_nat"`
	Traffic      *traffic `json:"traffic"`
}

// traffic 主网卡月流量：min_gb 起步（含在价内），每多 step_gb 加 price，tiers 按用量给折扣。
type traffic struct {
	MinGB  int   `json:"min_gb"`
	MaxGB  int   `json:"max_gb"`
	StepGB int   `json:"step_gb"`
	Price  money `json:"price"`
	Tiers  []struct {
		UpToGB   int     `json:"up_to_gb"`
		Discount float64 `json:"discount"`
	} `json:"tiers"`
}

type node struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Region      string `json:"region"`
	Group       struct {
		Name string `json:"name"`
	} `json:"group"`
	Status           string `json:"status"`
	Orderable        bool   `json:"orderable"`
	Provisionable    bool   `json:"provisionable"`
	MonthlyAvailable bool   `json:"monthly_available"`
	HourlyAvailable  bool   `json:"hourly_available"`
	Limits           struct {
		CPU       limit `json:"cpu"`
		MemoryGB  limit `json:"memory_gb"`
		DiskGB    limit `json:"disk_gb"`
		Bandwidth limit `json:"bandwidth_mbps"`
	} `json:"limits"`
	MonthlyPrices struct {
		Base      money `json:"base"`
		CPU       money `json:"cpu"`
		MemoryGB  money `json:"memory_gb"`
		DiskGB    money `json:"disk_gb"`
		Bandwidth money `json:"bandwidth"`
	} `json:"monthly_prices"`
	// Discounts 长周期折扣百分比，键为月数（"3"、"6"、"12"）。
	Discounts   map[string]float64 `json:"discounts"`
	PrimaryNICs []nic              `json:"primary_nics"`
	ExtraNICs   []nic              `json:"extra_nics"`
}

type nodesResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Items []node `json:"items"`
	} `json:"data"`
}

// Catalog 实现 provider.Provider。
func (p *Provider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	nodesURL := p.apiURL + "/api/v1/nodes"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: nodesURL, Header: http.Header{"Accept": {"application/json"}, "Origin": {p.baseURL}, "Referer": {p.baseURL + "/"}}})
	if err != nil {
		return domain.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return domain.Catalog{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: nodesURL}
	}
	return p.parseNodes(resp.Body)
}

func (p *Provider) parseNodes(body []byte) (domain.Catalog, error) {
	var payload nodesResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return domain.Catalog{}, fmt.Errorf("decode nodes: %w", err)
	}
	if payload.Code != 0 && payload.Code != http.StatusOK {
		return domain.Catalog{}, fmt.Errorf("nodes: code %d: %s", payload.Code, payload.Msg)
	}
	if len(payload.Data.Items) == 0 {
		return domain.Catalog{}, errors.New("nodes: empty list")
	}
	out := domain.Catalog{}
	for _, item := range payload.Data.Items {
		out.Products = append(out.Products, p.product(item))
	}
	return out, nil
}

// periods 站点支持的长周期（月数）。
var periods = []struct {
	months int
	cycle  domain.BillingCycle
}{{1, domain.CycleMonthly}, {3, domain.CycleQuarterly}, {6, domain.CycleSemiannually}, {12, domain.CycleAnnually}}

func (p *Provider) product(item node) domain.Product {
	primary := cheapestNIC(item.PrimaryNICs)
	product := domain.Product{
		ID:       strconv.Itoa(item.ID),
		Group:    item.Group.Name,
		Category: nonEmpty(item.Group.Name),
		Region:   cmp.Or(htmlutil.NormalizeRegion(item.Region, item.Group.Name, item.Name), item.Group.Name),
		Name:     item.Name,
		URL:      p.baseURL + "/dashboard/create?node=" + strconv.Itoa(item.ID),
		Specs: domain.Specs{
			CPU:           formatNumber(item.Limits.CPU.Min),
			RAMMB:         int(math.Round(item.Limits.MemoryGB.Min * 1024)),
			DiskGB:        int(math.Round(item.Limits.DiskGB.Min)),
			BandwidthMbps: bandwidth(item),
			Location:      item.Region,
			Extra:         map[string]string{},
		},
		Stock: stock(item),
	}
	if primary != nil {
		// 线路用主网卡名（如「Skyline 网络」）：hint 里列的是混合上游，不适合推断单一线路。
		product.Line = cmp.Or(htmlutil.InferLine(primary.Label), primary.Label)
		product.Specs.IPType = primary.Label
		if primary.Traffic != nil && primary.Traffic.MinGB > 0 {
			product.Specs.TrafficGB = primary.Traffic.MinGB
		}
	}
	product.Specs.Extra["range"] = fmt.Sprintf("CPU %s-%s 核 · 内存 %s-%s GB · 硬盘 %s-%s GB",
		formatNumber(item.Limits.CPU.Min), formatNumber(item.Limits.CPU.Max),
		formatNumber(item.Limits.MemoryGB.Min), formatNumber(item.Limits.MemoryGB.Max),
		formatNumber(item.Limits.DiskGB.Min), formatNumber(item.Limits.DiskGB.Max))
	if item.Description != "" {
		product.Specs.Extra["description"] = item.Description
	}
	var extras []string
	for _, extra := range item.ExtraNICs {
		extras = append(extras, extra.Label)
	}
	if len(extras) > 0 {
		product.Specs.Extra["extra_nics"] = strings.Join(extras, ", ")
	}
	if item.MonthlyAvailable {
		nicRaw := int64(0)
		if primary != nil {
			nicRaw = primary.MonthlyPrice.Raw
		}
		for _, period := range periods {
			total := periodRaw(item.MonthlyPrices.Base.Raw, period.months, item.Discounts) + nicRaw*int64(period.months)
			product.Prices = append(product.Prices, domain.Price{Cycle: period.cycle, Amount: cny(total), RefID: strconv.Itoa(period.months)})
		}
	}
	return product
}

// bandwidth 带宽单价为 0 时起价即可选到上限，否则按最低带宽计。
func bandwidth(item node) int {
	if item.MonthlyPrices.Bandwidth.Raw == 0 {
		return int(math.Round(item.Limits.Bandwidth.Max))
	}
	return int(math.Round(item.Limits.Bandwidth.Min))
}

// periodRaw 与站点前端一致：floor(月价 × 月数 × (100 - 折扣) / 100)，折扣封顶 90%。
func periodRaw(monthly int64, months int, discounts map[string]float64) int64 {
	discount := math.Min(math.Max(discounts[strconv.Itoa(months)], 0), 90)
	return int64(math.Floor(float64(monthly) * float64(months) * (100 - discount) / 100))
}

// cheapestNIC 主网卡必选一张，起价按最便宜的算。
func cheapestNIC(nics []nic) *nic {
	var best *nic
	for i := range nics {
		if best == nil || nics[i].MonthlyPrice.Raw < best.MonthlyPrice.Raw {
			best = &nics[i]
		}
	}
	return best
}

// stock 节点可售：active 且可下单、可开通、开放月付；否则按原因记为无货。
func stock(item node) domain.Stock {
	switch {
	case item.Status != "active":
		return domain.Stock{Status: domain.StockClosed, Reason: "status " + cmp.Or(item.Status, "unknown")}
	case !item.Orderable:
		return domain.Stock{Status: domain.StockOut, Reason: "not orderable"}
	case !item.Provisionable:
		return domain.Stock{Status: domain.StockOut, Reason: "not provisionable"}
	case !item.MonthlyAvailable:
		return domain.Stock{Status: domain.StockOut, Reason: "monthly billing unavailable"}
	default:
		return domain.Stock{Status: domain.StockIn}
	}
}

func cny(raw int64) domain.Money {
	return domain.Money{Cents: raw / rawPerCent, Currency: "CNY"}
}

func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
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
