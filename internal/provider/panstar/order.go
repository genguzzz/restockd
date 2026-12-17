package panstar

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

// 下单流程（与前端 /servers 页「立即购买」一致）：
//
//  1. POST /checkout/create/preview {mode:PLAN, scene:VM_CREATE, planId, cycle, templateImageId, loginType, couponClaimId,
//     requestSubmitAuth} 算价，requestSubmitAuth=true 时返回 submitAuth.createToken（约 25 秒有效）。
//  2. 普通套餐：POST /instances/create-order（带 Idempotency-Key）生成待支付订单，返回 orderId / orderSn / paid。
//     余额足够时站点可能直接扣款（paid=true），否则订单在「账单 → 订单」里等待支付（支付宝 / Stripe / USDT）。
//  3. 等级库存（levelStockBenefit）套餐：preview 前先 POST /checkout/create/challenge-intent，按需过 Turnstile（带 cData），
//     预览带 turnstileToken + challengeIntentId；预览返回 saleEvent 时走排队：POST /purchase-admissions，轮询排队结果。
//
// 优惠码先 POST /coupon/claim 领取（已领过则从 /coupon/my-coupons 找回），预览与下单都传 couponClaimId。

// planRef 下单需要的套餐上下文（目录接口里才有）。
type planRef struct {
	productID  int
	months     []int
	levelStock bool
}

func (p *Provider) rememberPlan(productID int, plan rawPlan) {
	ref := planRef{
		productID:  productID,
		months:     purchasableMonths(plan),
		levelStock: plan.LevelStockBenefit != nil && plan.LevelStockBenefit.Enabled,
	}
	p.mu.Lock()
	p.plans[plan.ID] = ref
	p.mu.Unlock()
}

// lookupPlan 从目录缓存取套餐；进程刚启动还没轮询过时补拉一次目录。
func (p *Provider) lookupPlan(ctx context.Context, env provider.Env, planID int) (planRef, error) {
	p.mu.Lock()
	ref, ok := p.plans[planID]
	p.mu.Unlock()
	if ok {
		return ref, nil
	}
	if _, err := p.Catalog(ctx, env); err != nil {
		return planRef{}, fmt.Errorf("load catalog: %w", err)
	}
	p.mu.Lock()
	ref, ok = p.plans[planID]
	p.mu.Unlock()
	if !ok {
		return planRef{}, fmt.Errorf("%w: plan %d is not listed", provider.ErrOrderRejected, planID)
	}
	return ref, nil
}

type rawImage struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	OSFamily  string `json:"osFamily"`
	ImageType string `json:"imageType"`
	IsDefault bool   `json:"isDefault"`
}

type selection struct {
	planID    int
	productID int
	months    int
	image     rawImage
	claimID   int
	ref       planRef
}

type previewResp struct {
	Pricing *struct {
		Currency             string `json:"currency"`
		OriginalAmount       int64  `json:"originalAmount"`
		CouponDiscountAmount int64  `json:"couponDiscountAmount"`
		AnnualDiscountAmount int64  `json:"annualDiscountAmount"`
		PayableAmount        int64  `json:"payableAmount"`
	} `json:"pricing"`
	Coupon *struct {
		Status         string `json:"status"`
		CouponClaimID  *int   `json:"couponClaimId"`
		DiscountAmount int64  `json:"discountAmount"`
		Message        string `json:"message"`
	} `json:"coupon"`
	UserHoldLimit *struct {
		Exceeded bool   `json:"exceeded"`
		Message  string `json:"message"`
	} `json:"userHoldLimit"`
	SubmitAuth *struct {
		CreateToken string `json:"createToken"`
	} `json:"submitAuth"`
	SaleEvent *struct {
		EventKey string `json:"eventKey"`
	} `json:"saleEvent"`
}

func (r previewResp) quote(couponAsked bool) domain.Quote {
	q := domain.Quote{CouponValid: !couponAsked}
	if r.Pricing == nil {
		return q
	}
	cur := cmp.Or(r.Pricing.Currency, currency)
	q.Subtotal = domain.Money{Cents: r.Pricing.OriginalAmount, Currency: cur}
	q.Total = domain.Money{Cents: r.Pricing.PayableAmount, Currency: cur}
	q.Discount = domain.Money{Cents: max(r.Pricing.OriginalAmount-r.Pricing.PayableAmount, 0), Currency: cur}
	if r.Coupon != nil {
		if couponAsked {
			q.CouponValid = r.Coupon.Status == "APPLIED"
		}
		if couponAsked && !q.CouponValid {
			q.Message = cmp.Or(r.Coupon.Message, r.Coupon.Status)
		}
	}
	return q
}

var monthsOf = map[domain.BillingCycle]int{domain.CycleMonthly: 1, domain.CycleQuarterly: 3, domain.CycleSemiannually: 6, domain.CycleAnnually: 12}

func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (selection, error) {
	if spec.Qty > 1 {
		return selection{}, fmt.Errorf("%w: panstar creates one instance per order", provider.ErrOrderRejected)
	}
	planID, err := strconv.Atoi(strings.TrimSpace(spec.ProductID))
	if err != nil || planID <= 0 {
		return selection{}, fmt.Errorf("%w: invalid plan id %q", provider.ErrOrderRejected, spec.ProductID)
	}
	ref, err := p.lookupPlan(ctx, env, planID)
	if err != nil {
		return selection{}, err
	}
	if len(ref.months) == 0 {
		return selection{}, fmt.Errorf("%w: plan %d has no purchasable cycle", provider.ErrOrderRejected, planID)
	}
	months := ref.months[0]
	if spec.Cycle != "" {
		want, ok := monthsOf[spec.Cycle]
		if !ok || !slices.Contains(ref.months, want) {
			return selection{}, fmt.Errorf("%w: cycle %s not offered for plan %d", provider.ErrOrderRejected, spec.Cycle, planID)
		}
		months = want
	}
	var images []rawImage
	path := fmt.Sprintf("/catalog/provisioning-images?productId=%d&planId=%d", ref.productID, planID)
	if err := p.call(ctx, env, http.MethodGet, path, nil, &images, false, nil); err != nil {
		return selection{}, fmt.Errorf("load images: %w", classify(err))
	}
	image, ok := pickImage(images, spec.OS)
	if !ok {
		return selection{}, fmt.Errorf("%w: no OS image for plan %d", provider.ErrOrderRejected, planID)
	}
	sel := selection{planID: planID, productID: ref.productID, months: months, image: image, ref: ref}
	if code := strings.TrimSpace(spec.Coupon); code != "" {
		if sel.claimID, err = p.claimCoupon(ctx, env, code); err != nil {
			return selection{}, err
		}
	}
	return sel, nil
}

// pickImage 按 OS（镜像 ID、名称或系统族）选镜像；未指定时用站点默认镜像，再退到 Debian / 第一个系统镜像。
func pickImage(images []rawImage, want string) (rawImage, bool) {
	if len(images) == 0 {
		return rawImage{}, false
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if want != "" {
		for _, img := range images {
			if strconv.Itoa(img.ID) == want || strings.ToLower(img.Name) == want {
				return img, true
			}
		}
		for _, img := range images {
			if strings.Contains(strings.ToLower(img.Name), want) || strings.EqualFold(img.OSFamily, want) {
				return img, true
			}
		}
		return rawImage{}, false
	}
	for _, img := range images {
		if img.IsDefault {
			return img, true
		}
	}
	for _, img := range images {
		if strings.EqualFold(img.OSFamily, "debian") {
			return img, true
		}
	}
	return images[0], true
}

// claimCoupon 领取优惠码并返回 claimId；已领取过的码从「我的优惠券」里找回。
func (p *Provider) claimCoupon(ctx context.Context, env provider.Env, code string) (int, error) {
	var claimed struct {
		ClaimID    int    `json:"claimId"`
		CouponCode string `json:"couponCode"`
	}
	claimErr := p.call(ctx, env, http.MethodPost, "/coupon/claim", map[string]string{"code": code}, &claimed, true, nil)
	if claimErr == nil && claimed.ClaimID > 0 {
		return claimed.ClaimID, nil
	}
	if errors.Is(claimErr, provider.ErrSessionExpired) {
		return 0, claimErr
	}
	var claimAPI *apiError
	if claimErr != nil {
		if !errors.As(claimErr, &claimAPI) || claimAPI.code == 500 || claimAPI.httpStatus >= http.StatusInternalServerError || claimAPI.httpStatus == http.StatusTooManyRequests || claimAPI.httpStatus == http.StatusForbidden {
			return 0, fmt.Errorf("claim coupon: %w", claimErr)
		}
	}
	var mine []struct {
		ID         int    `json:"id"`
		CouponCode string `json:"couponCode"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/coupon/my-coupons", nil, &mine, true, nil); err != nil {
		return 0, err
	}
	for _, item := range mine {
		if strings.EqualFold(strings.TrimSpace(item.CouponCode), code) && item.ID > 0 {
			return item.ID, nil
		}
	}
	reason := "not found in claimed coupons"
	if claimAPI != nil && claimAPI.msg != "" {
		reason = claimAPI.msg
	}
	return 0, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, code, reason)
}

func (sel selection) previewBody(submitAuth bool) map[string]any {
	body := map[string]any{
		"mode":              "PLAN",
		"scene":             "VM_CREATE",
		"planId":            sel.planID,
		"cycle":             sel.months,
		"templateImageId":   sel.image.ID,
		"loginType":         0,
		"requestSubmitAuth": submitAuth,
		"entryPath":         "/servers",
	}
	if sel.claimID > 0 {
		body["couponClaimId"] = sel.claimID
	}
	return body
}

func (p *Provider) preview(ctx context.Context, env provider.Env, sel selection, submitAuth bool) (previewResp, error) {
	body := sel.previewBody(submitAuth)
	if sel.ref.levelStock && submitAuth {
		if err := p.levelStockChallenge(ctx, env, sel, body); err != nil {
			return previewResp{}, err
		}
	}
	var resp previewResp
	if err := p.call(ctx, env, http.MethodPost, "/checkout/create/preview", body, &resp, true, http.Header{"Referer": {p.planURL(sel)}}); err != nil {
		return previewResp{}, fmt.Errorf("preview: %w", classify(err))
	}
	if resp.UserHoldLimit != nil && resp.UserHoldLimit.Exceeded {
		return resp, fmt.Errorf("%w: per-user limit reached for plan %d: %s", provider.ErrOrderRejected, sel.planID, resp.UserHoldLimit.Message)
	}
	return resp, nil
}

// levelStockChallenge 等级库存套餐的下单校验：站点要求时申请 challenge intent 并过 Turnstile，结果写进预览请求。
func (p *Provider) levelStockChallenge(ctx context.Context, env provider.Env, sel selection, body map[string]any) error {
	var config struct {
		LevelStockCheckoutSiteKey       string          `json:"levelStockCheckoutSiteKey"`
		LevelStockCheckoutSecurityState string          `json:"levelStockCheckoutSecurityState"`
		Scenarios                       map[string]bool `json:"scenarios"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/auth/turnstile-config", nil, &config, false, nil); err != nil {
		return fmt.Errorf("turnstile config: %w", err)
	}
	state := config.LevelStockCheckoutSecurityState
	if state == "" && config.Scenarios["levelStockCheckout"] {
		state = "REQUIRED"
	}
	switch state {
	case "REQUIRED":
	case "UNAVAILABLE":
		return fmt.Errorf("%w: level-stock checkout validation unavailable on site", provider.ErrOrderRejected)
	default:
		return nil
	}
	intentBody := map[string]any{"mode": "PLAN", "scene": "VM_CREATE", "planId": sel.planID, "cycle": sel.months, "templateImageId": sel.image.ID, "loginType": 0}
	if sel.claimID > 0 {
		intentBody["couponClaimId"] = sel.claimID
	}
	var intent struct {
		Required bool   `json:"required"`
		IntentID string `json:"intentId"`
		CData    string `json:"cdata"`
	}
	if err := p.call(ctx, env, http.MethodPost, "/checkout/create/challenge-intent", intentBody, &intent, true, http.Header{"Referer": {p.planURL(sel)}}); err != nil {
		return fmt.Errorf("challenge intent: %w", classify(err))
	}
	if !intent.Required {
		return nil
	}
	if intent.IntentID == "" || config.LevelStockCheckoutSiteKey == "" {
		return fmt.Errorf("%w: incomplete level-stock challenge (intent %q)", provider.ErrOrderRejected, intent.IntentID)
	}
	solution, err := env.Solve(ctx, solver.Challenge{
		Kind:    solver.KindTurnstile,
		SiteKey: config.LevelStockCheckoutSiteKey,
		CData:   intent.CData,
		PageURL: p.planURL(sel),
		Purpose: fmt.Sprintf("%s 下单 %d", env.Site.Name, sel.planID),
	})
	if err != nil {
		return err
	}
	body["turnstileToken"] = solution.Token
	body["challengeIntentId"] = intent.IntentID
	return nil
}

func (p *Provider) planURL(sel selection) string {
	query := url.Values{}
	query.Set("productId", strconv.Itoa(sel.productID))
	query.Set("planId", strconv.Itoa(sel.planID))
	query.Set("cycle", strconv.Itoa(sel.months))
	return p.baseURL + "/servers?" + query.Encode()
}

// Quote 实现 provider.Orderer：只算价，不申请下单令牌。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	sel, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	resp, err := p.preview(ctx, env, sel, false)
	if err != nil {
		return domain.Quote{}, err
	}
	return resp.quote(spec.Coupon != ""), nil
}

// PlaceOrder 实现 provider.Orderer：预览拿下单令牌后立即创建待支付订单；dry run 停在创建订单之前。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	sel, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("prepare")
	resp, err := p.preview(ctx, env, sel, true)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("preview")
	quote := resp.quote(spec.Coupon != "")
	if spec.Coupon != "" && !quote.CouponValid {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, quote.Message)
	}
	if resp.SubmitAuth == nil || resp.SubmitAuth.CreateToken == "" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: preview returned no createToken", provider.ErrOrderRejected)
	}
	queued := resp.SaleEvent != nil && resp.SaleEvent.EventKey != ""
	summary := fmt.Sprintf("plan=%d cycle=%dm image=%s", sel.planID, sel.months, sel.image.Name)
	if spec.DryRun {
		mode := "create-order"
		if queued {
			mode = "purchase queue " + resp.SaleEvent.EventKey
		}
		return domain.OrderResult{Total: quote.Total, Message: fmt.Sprintf("dry run: previewed with createToken, %s not submitted; %s", mode, summary)}, nil
	}
	password, err := sshPassword()
	if err != nil {
		return domain.OrderResult{}, err
	}
	if queued {
		return p.enqueue(ctx, env, sel, resp, password, quote, timings)
	}
	key := "vm-create-order-" + uuid()
	body := map[string]any{
		"planId":          sel.planID,
		"sshPassword":     password,
		"loginType":       0,
		"templateImageId": sel.image.ID,
		"cycle":           sel.months,
		"createToken":     resp.SubmitAuth.CreateToken,
		"idempotencyKey":  key,
		"entryPath":       "/servers",
		"landingUrl":      p.planURL(sel),
	}
	if sel.claimID > 0 {
		body["couponClaimId"] = sel.claimID
	}
	var created struct {
		OrderID json.Number `json:"orderId"`
		OrderSn string      `json:"orderSn"`
		Paid    bool        `json:"paid"`
	}
	err = p.call(ctx, env, http.MethodPost, "/instances/create-order", body, &created, true, http.Header{"Idempotency-Key": {key}, "Referer": {p.planURL(sel)}})
	timings.Lap("create")
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("create order: %w; %s", classify(err), timings)
	}
	return p.orderResult(created.OrderID.String(), created.OrderSn, created.Paid, quote, summary, timings)
}

func (p *Provider) orderResult(orderID, orderSn string, paid bool, quote domain.Quote, summary string, timings *provider.Timings) (domain.OrderResult, error) {
	ref := cmp.Or(strings.TrimSpace(orderSn), strings.TrimSpace(orderID))
	if ref == "" || ref == "0" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: create-order returned no order id; check billing orders", provider.ErrOrderRejected)
	}
	state := "unpaid"
	if paid {
		state = "paid from balance"
	}
	return domain.OrderResult{
		OrderID:   cmp.Or(strings.TrimSpace(orderID), ref),
		InvoiceID: ref,
		Total:     quote.Total,
		PayURL:    p.baseURL + "/console/billing/orders/" + url.PathEscape(ref),
		Message:   timings.Append(fmt.Sprintf("order %s created (%s, %s)", ref, state, summary)),
		Paid:      paid,
	}, nil
}

type admission struct {
	ID       json.Number `json:"id"`
	TicketID json.Number `json:"ticketId"`
	Status   string      `json:"status"`
	OrderID  json.Number `json:"orderId"`
	OrderSn  string      `json:"orderSn"`
	Message  string      `json:"message"`
}

func (a admission) ticket() string { return cmp.Or(a.TicketID.String(), a.ID.String()) }

// enqueue 限时抢购：提交排队凭证后短暂轮询，拿到订单即返回；仍在排队时返回排队号，订单稍后出现在账单里。
func (p *Provider) enqueue(ctx context.Context, env provider.Env, sel selection, resp previewResp, password string, quote domain.Quote, timings *provider.Timings) (domain.OrderResult, error) {
	key := "vm-create-order-" + uuid()
	body := map[string]any{
		"planId":          sel.planID,
		"cycle":           sel.months,
		"templateImageId": sel.image.ID,
		"loginType":       0,
		"eventKey":        resp.SaleEvent.EventKey,
		"createToken":     resp.SubmitAuth.CreateToken,
		"sshPassword":     password,
	}
	if resp.Coupon != nil && resp.Coupon.Status == "APPLIED" && sel.claimID > 0 {
		body["couponClaimId"] = sel.claimID
	}
	var adm admission
	if err := p.call(ctx, env, http.MethodPost, "/purchase-admissions", body, &adm, true, http.Header{"Idempotency-Key": {key}, "Referer": {p.planURL(sel)}}); err != nil {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("purchase admission: %w", classify(err))
	}
	summary := fmt.Sprintf("plan=%d cycle=%dm image=%s queue=%s", sel.planID, sel.months, sel.image.Name, resp.SaleEvent.EventKey)
	for attempt := 0; ; attempt++ {
		if id := strings.TrimSpace(adm.OrderID.String()); id != "" && id != "0" && slices.Contains([]string{"ORDER_READY", "PAYMENT_PENDING", "PAYMENT_SETTLED"}, adm.Status) {
			timings.Lap("queue")
			return p.orderResult(id, adm.OrderSn, adm.Status == "PAYMENT_SETTLED", quote, summary, timings)
		}
		switch adm.Status {
		case "SOLD_OUT":
			return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: purchase queue sold out", provider.ErrOutOfStock)
		case "EXPIRED", "REJECTED", "CANCELLED", "MANUAL_REQUIRED":
			return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: purchase queue %s: %s", provider.ErrOrderRejected, adm.Status, adm.Message)
		}
		if attempt >= admissionPolls {
			break
		}
		ticket := adm.ticket()
		if ticket == "" {
			break
		}
		select {
		case <-ctx.Done():
			return domain.OrderResult{Total: quote.Total}, ctx.Err()
		case <-time.After(admissionPollInterval):
		}
		if err := p.call(ctx, env, http.MethodGet, "/purchase-admissions/"+url.PathEscape(ticket), nil, &adm, true, nil); err != nil {
			return domain.OrderResult{Total: quote.Total}, fmt.Errorf("purchase admission %s: %w", ticket, classify(err))
		}
	}
	ticket := adm.ticket()
	if ticket == "" {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: purchase queue returned no ticket", provider.ErrOrderRejected)
	}
	return domain.OrderResult{
		OrderID: "queue-" + ticket,
		Total:   quote.Total,
		PayURL:  p.baseURL + "/console/billing?tab=orders",
		Message: timings.Append(fmt.Sprintf("queued ticket %s (%s); order appears in billing once admitted (%s)", ticket, adm.Status, summary)),
	}, nil
}

var (
	admissionPolls        = 10
	admissionPollInterval = 2 * time.Second
)

var outOfStockPattern = regexp.MustCompile(`(?i)库存不足|售罄|已售完|无货|sold[-_\s]?out|out[-_\s]?of[-_\s]?stock|no[-_\s]?stock|insufficient[-_\s]?stock|stock[-_\s]?(?:empty|zero|depleted|shortage|unavailable|exhausted)`)

// classify 把业务错误归类：库存类 → ErrOutOfStock，优惠券类 → ErrCouponInvalid，其余 4xx / 业务拒绝 → ErrOrderRejected。
func classify(err error) error {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch {
	case outOfStockPattern.MatchString(apiErr.key) || outOfStockPattern.MatchString(apiErr.msg):
		return fmt.Errorf("%w: %w", provider.ErrOutOfStock, err)
	case strings.Contains(strings.ToUpper(apiErr.key), "COUPON"):
		return fmt.Errorf("%w: %w", provider.ErrCouponInvalid, err)
	case apiErr.code == 500 || apiErr.httpStatus >= http.StatusInternalServerError || apiErr.httpStatus == http.StatusTooManyRequests:
		return err
	default:
		return fmt.Errorf("%w: %w", provider.ErrOrderRejected, err)
	}
}

// sshPassword 与前端一致：24 位，大写 / 小写 / 数字各至少一位，去掉易混淆字符。
func sshPassword() (string, error) {
	classes := []string{"ABCDEFGHJKLMNPQRSTUVWXYZ", "abcdefghijkmnopqrstuvwxyz", "23456789"}
	all := strings.Join(classes, "")
	out := make([]byte, 0, 24)
	pick := func(set string) error {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			return err
		}
		out = append(out, set[n.Int64()])
		return nil
	}
	for _, set := range classes {
		if err := pick(set); err != nil {
			return "", err
		}
	}
	for len(out) < 24 {
		if err := pick(all); err != nil {
			return "", err
		}
	}
	for i := len(out) - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", err
		}
		j := n.Int64()
		out[i], out[j] = out[j], out[i]
	}
	return string(out), nil
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
