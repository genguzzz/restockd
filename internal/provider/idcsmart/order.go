package idcsmart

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
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
)

var (
	outOfStockPattern = regexp.MustCompile(`(?i)库存不足|庫存不足|已售罄|售罄|无货|無貨|已售完|out of stock|sold out|insufficient stock`)
	couponErrPattern  = regexp.MustCompile(`(?i)优惠码|優惠碼|promo\s*code|coupon`)
)

type orderSelection struct {
	pid         int
	rec         rawRecommendConfig
	duration    rawDuration
	image       rawImage
	eventPromo  *rawEventPromotion
	randSSHPort int
	qty         int
}

func (p *Provider) prepareSelection(ctx context.Context, env provider.Env, spec domain.OrderSpec) (orderSelection, error) {
	pid, recID, err := parseProductKey(spec.ProductID)
	if err != nil {
		return orderSelection{}, fmt.Errorf("%w: %v", provider.ErrOrderRejected, err)
	}
	if recID == 0 {
		return orderSelection{}, fmt.Errorf("%w: product %d has no recommend_config_id (custom-only mf_cloud plans are not yet supported)", provider.ErrOrderRejected, pid)
	}
	detail, err := p.loadDetail(ctx, env, pid, nil)
	if err != nil {
		return orderSelection{}, fmt.Errorf("load product %d: %w", pid, err)
	}
	var rec *rawRecommendConfig
	for i := range detail.recommends {
		if detail.recommends[i].ID == recID {
			rec = &detail.recommends[i]
			break
		}
	}
	if rec == nil {
		return orderSelection{}, fmt.Errorf("%w: recommend_config %d not found under product %d", provider.ErrOrderRejected, recID, pid)
	}
	durs := detail.durations[rec.ID]
	if len(durs) == 0 {
		return orderSelection{}, fmt.Errorf("%w: no billing durations for product %d:%d", provider.ErrOrderRejected, pid, rec.ID)
	}
	wantCycle := cmp.Or(spec.Cycle, domain.CycleMonthly)
	var pickedDur *rawDuration
	for i := range durs {
		if mapDurationCycle(durs[i].Num, durs[i].Unit) == wantCycle {
			pickedDur = &durs[i]
			break
		}
	}
	if pickedDur == nil {
		if spec.Cycle != "" {
			return orderSelection{}, fmt.Errorf("%w: cycle %s not offered for %s", provider.ErrOrderRejected, spec.Cycle, spec.ProductID)
		}
		pickedDur = &durs[0]
	}
	pickedImg, err := pickImage(detail.images, spec.OS)
	if err != nil {
		return orderSelection{}, err
	}
	var promo *rawEventPromotion
	if strings.TrimSpace(spec.Coupon) == "" {
		promo = bestPromotion(detail.promotions, mapDurationCycle(pickedDur.Num, pickedDur.Unit), time.Now())
	}
	return orderSelection{
		pid:         pid,
		rec:         *rec,
		duration:    *pickedDur,
		image:       pickedImg,
		eventPromo:  promo,
		randSSHPort: detail.randSSHPort,
		qty:         max(spec.Qty, 1),
	}, nil
}

func pickImage(images []rawImage, want string) (rawImage, error) {
	if len(images) == 0 {
		if strings.TrimSpace(want) != "" {
			return rawImage{}, fmt.Errorf("%w: os %q requested but product has no images", provider.ErrOrderRejected, want)
		}
		return rawImage{}, nil
	}
	want = strings.TrimSpace(want)
	if want != "" {
		for _, img := range images {
			if strconv.Itoa(img.ID) == want || strings.EqualFold(img.Name, want) || strings.Contains(strings.ToLower(img.Name), strings.ToLower(want)) {
				return img, nil
			}
		}
		return rawImage{}, fmt.Errorf("%w: os %q not offered", provider.ErrOrderRejected, want)
	}
	// 默认优先 Debian，其次 Ubuntu，再回退第一个 Linux 镜像。
	for _, pref := range []string{"debian", "ubuntu", "rocky", "alma", "centos"} {
		for _, img := range images {
			if strings.Contains(strings.ToLower(img.Name), pref) {
				return img, nil
			}
		}
	}
	return images[0], nil
}

func buildConfigOptions(sel orderSelection, spec domain.OrderSpec) map[string]any {
	opts := map[string]any{
		"data_center_id":       sel.rec.DataCenterID,
		"line_id":              sel.rec.LineID,
		"cpu":                  sel.rec.CPU,
		"memory":               sel.rec.Memory,
		"system_disk":          map[string]any{"size": sel.rec.SystemDiskSize, "disk_type": cmp.Or(sel.rec.SystemDiskType, "SSD")},
		"data_disk":            []any{},
		"ip_num":               max(sel.rec.IPNum, 1),
		"ipv6_num":             sel.rec.IPv6Num,
		"ipv6_num_enable":      boolInt(sel.rec.IPv6Num > 0),
		"gpu_num":              sel.rec.GPUNum,
		"recommend_config_id":  sel.rec.ID,
		"billing_cycle":        "recurring_prepayment",
		"duration_id":          sel.duration.ID,
		"network_type":         "normal",
		"auto_renew":           0,
		"rand_password":        1,
		"ip_mac_bind_enable":   0,
		"nat_acl_limit_enable": 0,
		"nat_web_limit_enable": 0,
		"name":                 spec.Hostname,
		"notes":                "",
	}
	if sel.image.ID > 0 {
		opts["image_id"] = sel.image.ID
	}
	if sel.rec.BillType == "bw" {
		opts["bw"] = sel.rec.BW
	} else {
		opts["flow"] = sel.rec.Flow
		if sel.rec.BW > 0 {
			opts["bw"] = sel.rec.BW
		}
	}
	if sel.randSSHPort == 3 {
		opts["rand_port"] = 0
		if strings.Contains(strings.ToLower(sel.image.Name), "win") {
			opts["port"] = 3389
		} else {
			opts["port"] = 22
		}
	}
	for k, v := range spec.Options {
		opts[k] = v
	}
	return opts
}

func buildCustomField(sel orderSelection, coupon string) map[string]any {
	cf := map[string]any{"promo_code": coupon, "event_promotion": ""}
	if coupon == "" && sel.eventPromo != nil {
		cf["event_promotion"] = sel.eventPromo.ID
	}
	return cf
}

// Quote 实现 provider.Orderer：POST /console/v1/product/{id}/config_option 算价（不占库存）。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	sel, err := p.prepareSelection(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	quote, _, err := p.quoteSelection(ctx, env, sel, spec)
	return quote, err
}

func (p *Provider) quoteSelection(ctx context.Context, env provider.Env, sel orderSelection, spec domain.OrderSpec) (domain.Quote, int64, error) {
	cfg := buildConfigOptions(sel, spec)
	coupon := strings.TrimSpace(spec.Coupon)
	if coupon != "" {
		cfg["promo_code"] = coupon
	} else if sel.eventPromo != nil {
		cfg["event_promotion"] = sel.eventPromo.ID
	}
	var resp struct {
		Price          json.RawMessage `json:"price"`
		PriceTotal     json.RawMessage `json:"price_total"`
		PromoDiscount  json.RawMessage `json:"price_promo_code_discount"`
		EventDiscount  json.RawMessage `json:"price_event_promotion_discount"`
		LevelDiscount  json.RawMessage `json:"price_client_level_discount"`
		BillingCycle   string          `json:"billing_cycle_name"`
	}
	path := fmt.Sprintf("/console/v1/product/%d/config_option", sel.pid)
	if err := p.call(ctx, env, http.MethodPost, path, map[string]any{"config_options": cfg, "qty": sel.qty}, &resp, sessionJWT(env.Session) != ""); err != nil {
		return domain.Quote{}, 0, fmt.Errorf("quote: %w", classifyOrderErr(err))
	}
	currency := p.ensureCurrency(ctx, env)
	unitSubtotal := parseRawMoney(resp.Price, currency)
	subtotal := domain.Money{Cents: unitSubtotal.Cents * int64(sel.qty), Currency: currency}
	total := parseRawMoney(resp.PriceTotal, currency)
	if total.Cents == 0 && subtotal.Cents > 0 {
		total = subtotal
	}
	promoDiscount := parseRawMoney(resp.PromoDiscount, currency).Cents
	eventDiscount := parseRawMoney(resp.EventDiscount, currency).Cents
	levelDiscount := parseRawMoney(resp.LevelDiscount, currency).Cents
	discountCents := promoDiscount + eventDiscount + levelDiscount
	if discountCents == 0 && subtotal.Cents > total.Cents {
		discountCents = subtotal.Cents - total.Cents
	}
	quote := domain.Quote{
		Subtotal:    subtotal,
		Discount:    domain.Money{Cents: discountCents, Currency: currency},
		Total:       total,
		CouponValid: coupon == "" || promoDiscount > 0,
	}
	if sel.eventPromo != nil && eventDiscount > 0 {
		quote.Message = fmt.Sprintf("event_promotion=%s (-%s)", sel.eventPromo.Name, domain.Money{Cents: eventDiscount, Currency: currency}.String())
	} else if coupon != "" && promoDiscount == 0 {
		quote.Message = "promo code did not apply any discount"
	}
	env.Logger().Info("idcsmart quote",
		"product", spec.ProductID,
		"duration", sel.duration.Name,
		"image", sel.image.Name,
		"subtotal", quote.Subtotal.String(),
		"discount", quote.Discount.String(),
		"total", quote.Total.String(),
	)
	return quote, promoDiscount, nil
}

// PlaceOrder 实现 provider.Orderer：验库存、算价后 POST /console/v1/product/settle 直接锁单。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	if sessionJWT(env.Session) == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	sel, err := p.prepareSelection(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	stock, err := p.fetchStock(ctx, env, sel.pid)
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("stock check: %w", err)
	}
	if !stock.Status.Orderable() {
		return domain.OrderResult{}, fmt.Errorf("%w: product %d is sold out", provider.ErrOutOfStock, sel.pid)
	}
	coupon := strings.TrimSpace(spec.Coupon)
	quote, promoDiscount, err := p.quoteSelection(ctx, env, sel, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if coupon != "" && promoDiscount <= 0 {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, quote.Message)
	}
	if spec.DryRun {
		return domain.OrderResult{
			Total:   quote.Total,
			Message: fmt.Sprintf("dry run: quoted, settle not submitted; product=%s duration=%s image=%s %s", spec.ProductID, sel.duration.Name, sel.image.Name, quote.Message),
		}, nil
	}
	timings.Lap("quote")
	body := map[string]any{
		"product_id":         sel.pid,
		"config_options":     buildConfigOptions(sel, spec),
		"customfield":        buildCustomField(sel, coupon),
		"self_defined_field": map[string]any{},
		"qty":                sel.qty,
	}
	var settleResp struct {
		OrderID json.Number     `json:"order_id"`
		Amount  json.RawMessage `json:"amount"`
	}
	err = p.call(ctx, env, http.MethodPost, "/console/v1/product/settle", body, &settleResp, true)
	timings.Lap("settle")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("settle: %w; %s", classifyOrderErr(err), timings)
	}
	orderID := strings.TrimSpace(settleResp.OrderID.String())
	if orderID == "" || orderID == "0" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: settle returned no order_id", provider.ErrOrderRejected)
	}
	total := quote.Total
	if amt := parseRawMoney(settleResp.Amount, p.ensureCurrency(ctx, env)); amt.Cents > 0 {
		total = amt
	}
	env.Logger().Info("idcsmart order placed",
		"product", spec.ProductID,
		"order_id", orderID,
		"total", total.String(),
		"timings", timings.String(),
	)
	return domain.OrderResult{
		OrderID:   orderID,
		InvoiceID: orderID,
		Total:     total,
		PayURL:    p.baseURL + "/finance.htm",
		Message:   timings.Append(fmt.Sprintf("order #%s created (%s)", orderID, cmp.Or(quote.Message, sel.duration.Name))),
	}, nil
}

func classifyOrderErr(err error) error {
	if errors.Is(err, provider.ErrSessionExpired) {
		return err
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		if outOfStockPattern.MatchString(apiErr.message) {
			return fmt.Errorf("%w: %s", provider.ErrOutOfStock, apiErr.message)
		}
		if couponErrPattern.MatchString(apiErr.message) {
			return fmt.Errorf("%w: %s", provider.ErrCouponInvalid, apiErr.message)
		}
		if apiErr.httpStatus >= 400 && apiErr.httpStatus < 500 && apiErr.httpStatus != http.StatusTooManyRequests {
			return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
		}
		if apiErr.apiStatus == 400 || apiErr.apiStatus == 403 || apiErr.apiStatus == 422 {
			return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
		}
	}
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
