package zouter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

// 下单（与 /products/cvm?id=N 页「立即购买」一致，mf_cloud 自定义配置）：
//
//  1. GET /product/{id}/mf_cloud/order_page 取地域、线路与 CPU / 内存 / 系统盘档位；GET /mf_cloud/line/{line} 取带宽、流量与防御档位；
//     GET /mf_cloud/image 取镜像。默认选最低配置（即目录里的起步价）、Debian。
//  2. POST /product/{id}/mf_cloud/duration 取周期（duration_id），POST /product/{id}/config_option 算价（含优惠码）。
//  3. POST /product/settle 生成未付款订单，返回 order_id；之后在 /orders/order/pay?id= 用支付宝 / USDT / 余额支付。
//
// spec.Options 的键值原样覆盖 config_options（如 cpu=2、memory=2、line_id=…）。

type rawLine struct {
	ID             int    `json:"id"`
	Name           string `json:"name"`
	DataCenterID   int    `json:"data_center_id"`
	BillType       string `json:"bill_type"`
	DefaultDefence string `json:"order_default_defence"`
}

type rawOption struct {
	ID       int             `json:"id"`
	Type     string          `json:"type"`
	Value    json.RawMessage `json:"value"`
	MinValue json.Number     `json:"min_value"`
	Other    struct {
		DiskType string `json:"disk_type"`
		InBW     int    `json:"in_bw"`
		OutBW    int    `json:"out_bw"`
	} `json:"other_config"`
	BW []struct {
		InBW  int `json:"in_bw"`
		OutBW int `json:"out_bw"`
	} `json:"bw"`
	Desc string `json:"desc"`
}

// number 档位取值：radio 用 value，step 用 min_value（最低档）。
func (o rawOption) number() int {
	if o.Type == "step" {
		if n, err := o.MinValue.Int64(); err == nil && n > 0 {
			return int(n)
		}
	}
	text := strings.Trim(strings.TrimSpace(string(o.Value)), `"`)
	n, _ := strconv.Atoi(text)
	if n == 0 {
		if m, err := o.MinValue.Int64(); err == nil {
			n = int(m)
		}
	}
	return n
}

func (o rawOption) text() string { return strings.Trim(strings.TrimSpace(string(o.Value)), `"`) }

type orderPage struct {
	DataCenter []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		City []struct {
			Name string `json:"name"`
			Area []struct {
				ID   int       `json:"id"`
				Name string    `json:"name"`
				Line []rawLine `json:"line"`
			} `json:"area"`
		} `json:"city"`
	} `json:"data_center"`
	CPU        []rawOption `json:"cpu"`
	Memory     []rawOption `json:"memory"`
	SystemDisk []rawOption `json:"system_disk"`
}

type linePage struct {
	BillType       string      `json:"bill_type"`
	Flow           []rawOption `json:"flow"`
	BW             []rawOption `json:"bw"`
	Defence        []rawOption `json:"defence"`
	DefaultDefence string      `json:"order_default_defence"`
}

type rawImage struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type rawDuration struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Price string `json:"price"`
	Num   int    `json:"num"`
	Unit  string `json:"unit"`
}

type selection struct {
	productID int
	config    map[string]any
	duration  rawDuration
	image     string
	line      string
}

func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (selection, error) {
	productID, err := strconv.Atoi(strings.TrimSpace(spec.ProductID))
	if err != nil || productID <= 0 {
		return selection{}, fmt.Errorf("%w: invalid product id %q", provider.ErrOrderRejected, spec.ProductID)
	}
	base := fmt.Sprintf("/product/%d/mf_cloud", productID)
	var page orderPage
	if err := p.call(ctx, env, http.MethodGet, base+"/order_page", nil, &page, false); err != nil {
		return selection{}, fmt.Errorf("order page: %w", classify(err))
	}
	line, areaID, err := pickLine(page, spec.Options["line_id"])
	if err != nil {
		return selection{}, fmt.Errorf("%w: product %d: %v", provider.ErrOrderRejected, productID, err)
	}
	if len(page.CPU) == 0 || len(page.Memory) == 0 || len(page.SystemDisk) == 0 {
		return selection{}, fmt.Errorf("%w: product %d order page has no cpu/memory/disk options", provider.ErrOrderRejected, productID)
	}
	var lp linePage
	if err := p.call(ctx, env, http.MethodGet, fmt.Sprintf("%s/line/%d", base, line.ID), nil, &lp, false); err != nil {
		return selection{}, fmt.Errorf("line %d: %w", line.ID, classify(err))
	}
	var images struct {
		List []struct {
			Name  string     `json:"name"`
			Image []rawImage `json:"image"`
		} `json:"list"`
	}
	if err := p.call(ctx, env, http.MethodGet, base+"/image", nil, &images, false); err != nil {
		return selection{}, fmt.Errorf("images: %w", classify(err))
	}
	var all []rawImage
	for _, group := range images.List {
		all = append(all, group.Image...)
	}
	image, ok := pickImage(all, spec.OS)
	if !ok {
		return selection{}, fmt.Errorf("%w: product %d has no OS image", provider.ErrOrderRejected, productID)
	}
	password, err := rootPassword()
	if err != nil {
		return selection{}, err
	}
	disk := page.SystemDisk[0]
	config := map[string]any{
		"auto_renew":              false,
		"backup_num":              "",
		"cpu":                     page.CPU[0].number(),
		"data_center_id":          cmp.Or(line.DataCenterID, areaID),
		"data_disk":               []any{},
		"duration_id":             0,
		"event_promotion":         "",
		"gpu_num":                 "",
		"image_id":                image.ID,
		"ip_mac_bind_enable":      false,
		"ip_num":                  0,
		"ipv6_num":                0,
		"ipv6_num_enable":         false,
		"line_id":                 line.ID,
		"memory":                  page.Memory[0].number(),
		"name":                    spec.Hostname,
		"nat_acl_limit_enable":    false,
		"nat_web_limit_enable":    false,
		"network_type":            "normal",
		"notes":                   "",
		"password":                password,
		"port":                    nil,
		"promo_code":              "",
		"re_password":             "",
		"resource_package_id":     "",
		"security_group_id":       "",
		"security_group_protocol": []any{},
		"snap_num":                "",
		"system_disk":             map[string]any{"disk_type": cmp.Or(disk.Other.DiskType, "SSD"), "size": disk.number()},
		"vpc":                     map[string]any{"id": "", "ips": ""},
	}
	switch billType := cmp.Or(lp.BillType, line.BillType); {
	case billType == "flow" && len(lp.Flow) > 0:
		flow := lp.Flow[0]
		config["flow"] = flow.number()
		bw := flow.Other.OutBW
		if bw == 0 && len(flow.BW) > 0 {
			bw = flow.BW[0].OutBW
		}
		if bw > 0 {
			config["bw"] = bw
		}
	case len(lp.BW) > 0:
		config["bw"] = lp.BW[0].number()
	default:
		return selection{}, fmt.Errorf("%w: line %d has no bandwidth/flow options", provider.ErrOrderRejected, line.ID)
	}
	if defence := cmp.Or(lp.DefaultDefence, line.DefaultDefence); defence != "" {
		config["peak_defence"] = defence
	} else if len(lp.Defence) > 0 {
		config["peak_defence"] = lp.Defence[0].text()
	}
	for key, value := range spec.Options {
		config[key] = optionValue(value)
	}
	var durations []rawDuration
	if err := p.call(ctx, env, http.MethodPost, base+"/duration", config, &durations, false); err != nil {
		return selection{}, fmt.Errorf("durations: %w", classify(err))
	}
	duration, err := pickDuration(durations, spec.Cycle)
	if err != nil {
		return selection{}, fmt.Errorf("%w: product %d: %v", provider.ErrOrderRejected, productID, err)
	}
	config["duration_id"] = duration.ID
	return selection{productID: productID, config: config, duration: duration, image: image.Name, line: line.Name}, nil
}

func pickLine(page orderPage, want string) (rawLine, int, error) {
	var first *rawLine
	firstArea := 0
	for _, dc := range page.DataCenter {
		for _, city := range dc.City {
			for _, area := range city.Area {
				for i := range area.Line {
					line := area.Line[i]
					if want != "" && strconv.Itoa(line.ID) == strings.TrimSpace(want) {
						return line, area.ID, nil
					}
					if first == nil {
						first, firstArea = &line, area.ID
					}
				}
			}
		}
	}
	if want != "" {
		return rawLine{}, 0, fmt.Errorf("line %s not offered", want)
	}
	if first == nil {
		return rawLine{}, 0, errors.New("no line offered")
	}
	return *first, firstArea, nil
}

// pickImage 按 OS（镜像 ID 或名称片段）选镜像，未指定时优先 Debian。
func pickImage(images []rawImage, want string) (rawImage, bool) {
	if len(images) == 0 {
		return rawImage{}, false
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if want != "" {
		for _, img := range images {
			if strconv.Itoa(img.ID) == want || strings.Contains(strings.ToLower(img.Name), want) {
				return img, true
			}
		}
		return rawImage{}, false
	}
	for _, pref := range []string{"debian-12", "debian", "ubuntu"} {
		for _, img := range images {
			if strings.Contains(strings.ToLower(img.Name), pref) {
				return img, true
			}
		}
	}
	return images[0], true
}

func durationCycle(d rawDuration) domain.BillingCycle {
	months := d.Num
	switch strings.ToLower(d.Unit) {
	case "year":
		months *= 12
	case "month":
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
	}
	return ""
}

func pickDuration(durations []rawDuration, want domain.BillingCycle) (rawDuration, error) {
	if len(durations) == 0 {
		return rawDuration{}, errors.New("no billing cycle offered")
	}
	target := cmp.Or(want, domain.CycleMonthly)
	for _, d := range durations {
		if durationCycle(d) == target {
			return d, nil
		}
	}
	if want != "" {
		return rawDuration{}, fmt.Errorf("cycle %s not offered", want)
	}
	return durations[0], nil
}

// optionValue spec.Options 的字符串值：整数按数字发送，其余原样。
func optionValue(value string) any {
	if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
		return n
	}
	return value
}

type priceResp struct {
	Price          json.RawMessage `json:"price"`
	PriceTotal     json.RawMessage `json:"price_total"`
	PromoDiscount  json.RawMessage `json:"price_promo_code_discount"`
	Discount       json.RawMessage `json:"discount"`
	Duration       int64           `json:"duration"`
	BillingCycle   string          `json:"billing_cycle_name"`
	EventDiscount  json.RawMessage `json:"price_event_promotion_discount"`
	ClientDiscount json.RawMessage `json:"price_client_level_discount"`
}

func (p *Provider) price(ctx context.Context, env provider.Env, sel selection, spec domain.OrderSpec) (domain.Quote, priceResp, error) {
	config := sel.config
	coupon := strings.TrimSpace(spec.Coupon)
	if coupon != "" {
		config["promo_code"] = coupon
	}
	qty := max(spec.Qty, 1)
	var resp priceResp
	body := map[string]any{"id": sel.productID, "qty": qty, "config_options": config}
	if err := p.call(ctx, env, http.MethodPost, fmt.Sprintf("/product/%d/config_option", sel.productID), body, &resp, sessionJWT(env.Session) != ""); err != nil {
		return domain.Quote{}, resp, fmt.Errorf("quote: %w", classify(err))
	}
	subtotal, _ := rawMoney(resp.Price)
	total, ok := rawMoney(resp.PriceTotal)
	if !ok {
		total = domain.Money{Cents: subtotal.Cents * int64(qty), Currency: currency}
	}
	if qty > 1 && total.Cents > subtotal.Cents {
		subtotal.Cents *= int64(qty)
	}
	promo, _ := rawMoney(resp.PromoDiscount)
	quote := domain.Quote{
		Subtotal:    subtotal,
		Total:       total,
		Discount:    domain.Money{Cents: max(subtotal.Cents-total.Cents, 0), Currency: currency},
		CouponValid: coupon == "" || promo.Cents > 0,
	}
	if coupon != "" && promo.Cents <= 0 {
		quote.Message = "promo code did not apply any discount"
	}
	return quote, resp, nil
}

// Quote 实现 provider.Orderer：按最低配置（或 spec.Options）算价。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	sel, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	quote, _, err := p.price(ctx, env, sel, spec)
	return quote, err
}

// PlaceOrder 实现 provider.Orderer：算价后 POST /product/settle 生成未付款订单；dry run 停在 settle 之前。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	if sessionJWT(env.Session) == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	timings := provider.NewTimings()
	sel, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("prepare")
	quote, priced, err := p.price(ctx, env, sel, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("quote")
	coupon := strings.TrimSpace(spec.Coupon)
	if coupon != "" && !quote.CouponValid {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, quote.Message)
	}
	summary := fmt.Sprintf("product=%d line=%s cpu=%v mem=%v duration=%s image=%s", sel.productID, sel.line, sel.config["cpu"], sel.config["memory"], cmp.Or(sel.duration.Name, priced.BillingCycle), sel.image)
	if spec.DryRun {
		return domain.OrderResult{Total: quote.Total, Message: "dry run: quoted, settle not submitted; " + summary}, nil
	}
	body := map[string]any{
		"product_id":     sel.productID,
		"qty":            max(spec.Qty, 1),
		"config_options": sel.config,
		"customfield": map[string]any{
			"billing_cycle_time": priced.Duration,
			"event_promotion":    "",
			"promo_code":         coupon,
			"scene":              "new",
		},
	}
	var settled struct {
		OrderID json.Number     `json:"order_id"`
		Amount  json.RawMessage `json:"amount"`
	}
	err = p.call(ctx, env, http.MethodPost, "/product/settle", body, &settled, true)
	timings.Lap("settle")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("settle: %w; %s", classify(err), timings)
	}
	orderID := strings.TrimSpace(settled.OrderID.String())
	if orderID == "" || orderID == "0" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: settle returned no order_id", provider.ErrOrderRejected)
	}
	total := quote.Total
	if amount, ok := rawMoney(settled.Amount); ok && amount.Cents > 0 {
		total = amount
	}
	return domain.OrderResult{
		OrderID:   orderID,
		InvoiceID: orderID,
		Total:     total,
		PayURL:    p.baseURL + "/orders/order/pay?id=" + orderID,
		Message:   timings.Append(fmt.Sprintf("order #%s created (unpaid; %s)", orderID, summary)),
	}, nil
}

var (
	outOfStockPattern = regexp.MustCompile(`(?i)库存不足|庫存不足|已售罄|售罄|无货|已售完|out of stock|sold out|insufficient stock`)
	couponErrPattern  = regexp.MustCompile(`(?i)优惠码|優惠碼|promo\s*code|coupon`)
)

func classify(err error) error {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch {
	case outOfStockPattern.MatchString(apiErr.message):
		return fmt.Errorf("%w: %w", provider.ErrOutOfStock, err)
	case couponErrPattern.MatchString(apiErr.message):
		return fmt.Errorf("%w: %w", provider.ErrCouponInvalid, err)
	case apiErr.httpStatus >= http.StatusInternalServerError || apiErr.httpStatus == http.StatusTooManyRequests:
		return err
	case apiErr.httpStatus >= http.StatusBadRequest, apiErr.apiStatus == 400, apiErr.apiStatus == 403, apiErr.apiStatus == 422:
		return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
	}
	return err
}

// rootPassword 实例 root 密码：14 位，大小写字母与数字各至少一位。
func rootPassword() (string, error) {
	for {
		pw, err := randomString("ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789", 14)
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(pw, "ABCDEFGHJKLMNPQRSTUVWXYZ") && strings.ContainsAny(pw, "abcdefghijkmnpqrstuvwxyz") && strings.ContainsAny(pw, "23456789") {
			return pw, nil
		}
	}
}
