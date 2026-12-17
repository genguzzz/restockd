package dmit

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

var (
	_ provider.Orderer  = (*Provider)(nil)
	_ provider.Canceler = (*Provider)(nil)
)

const (
	// defaultTurnstileSiteKey DMIT 结算页使用的 Cloudflare Turnstile sitekey，提前并行求解减少锁单延迟。
	defaultTurnstileSiteKey = "0x4AAAAAAGRTGgI3bhlA34sH"
	maxServicesScanned      = 10
	// kernelProductsPath DMIT 主题（dmit_theme_2020 simple-ui）服务列表的数据接口：
	// 服务列表页由前端渲染，HTML 里没有 productdetails 链接，只能从这里拿服务 id 与状态。
	kernelProductsPath = "/modules/addons/dmit_kernel/get_products.php"
)

type page struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func fetchPage(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := maintenanceError(htmlutil.CleanText(doc.Find("title").First().Text())); err != nil {
		return nil, err
	}
	return &page{resp: resp, doc: doc}, nil
}

func (p *Provider) doAuth(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	loaded, err := fetchPage(ctx, env, req)
	if err != nil {
		return nil, err
	}
	if strings.Contains(loaded.resp.URL, "email_verification") {
		return nil, fmt.Errorf("%w: account email is not verified", provider.ErrSessionExpired)
	}
	if findLoginForm(loaded.doc) != nil && loaded.doc.Find(`a[href*="logout"]`).Length() == 0 {
		return nil, provider.ErrSessionExpired
	}
	return loaded, nil
}

func (p *Provider) getAuth(ctx context.Context, env provider.Env, path string) (*page, error) {
	return p.doAuth(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path})
}

func (p *Provider) postAuth(ctx context.Context, env provider.Env, path string, form url.Values) (*page, error) {
	return p.doAuth(ctx, env, &fetch.Request{Method: http.MethodPost, URL: p.baseURL + path, Form: form})
}

// Quote 实现 provider.Orderer：加购 → 配置 → 优惠码 → 结算页读取总价，不提交订单。
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	_, quote, _, err := p.prepareCheckout(ctx, env, spec)
	return quote, err
}

// PlaceOrder 实现 provider.Orderer：锁单生成未支付账单（spec.DryRun 时停在提交前）。
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	timings := provider.NewTimings()
	purpose := fmt.Sprintf("%s 锁单 pid=%s", env.Site.Name, spec.ProductID)
	checkoutURL := p.baseURL + "/cart.php?a=checkout&language=english"
	var pre *provider.Prefetch
	if !spec.DryRun {
		siteKey := p.knownSiteKey()
		pre = env.Prefetch(ctx, solver.Challenge{Kind: solver.KindTurnstile, SiteKey: siteKey, PageURL: checkoutURL, Purpose: purpose})
		defer pre.Stop()
	}
	checkout, quote, promo, err := p.prepareCheckout(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	timings.Lap("cart")
	if spec.Coupon != "" && promo == promoRejected {
		return domain.OrderResult{Total: quote.Total}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, quote.Message)
	}
	form := checkoutFormNode(checkout.doc)
	if spec.DryRun {
		gateway, err := pickGateway(form, spec.Gateway)
		if err != nil {
			return domain.OrderResult{Total: quote.Total}, err
		}
		captcha := "none"
		if kind, _, ok := htmlutil.DetectCaptcha(checkout.doc); ok {
			captcha = string(kind)
		}
		message := fmt.Sprintf("dry run: stopped before checkout submit; gateway=%s, captcha=%s; %s", gateway, captcha, timings)
		if quote.Message != "" {
			message += "; " + quote.Message
		}
		return domain.OrderResult{Total: quote.Total, Message: message}, nil
	}
	values := htmlutil.FormValues(form)
	values.Set("submit", "true")
	values.Set("custtype", "existing")
	values.Set("accepttos", "on")
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(checkout.doc, checkout.resp.Body))
	}
	gateway, err := pickGateway(form, spec.Gateway)
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, err
	}
	values.Set("paymentmethod", gateway)
	if _, err := solvePageCaptcha(ctx, env, checkout.doc, values, checkoutURL, purpose, pre); err != nil {
		return domain.OrderResult{Total: quote.Total}, err
	}
	timings.Lap("captcha_wait")
	timings.Note("captcha_solve", pre.Elapsed())
	done, err := p.postAuth(ctx, env, "/cart.php?a=checkout", values)
	if err != nil {
		return domain.OrderResult{Total: quote.Total}, err
	}
	timings.Lap("submit")
	result, err := parseCompletion(done, p.baseURL, quote)
	env.Logger().Info("dmit checkout submit",
		"product", spec.ProductID,
		"gateway", gateway,
		"total", result.Total.String(),
		"order_id", result.OrderID,
		"invoice_id", result.InvoiceID,
		"err", err,
	)
	result.Message = timings.Append(result.Message)
	return result, err
}

type promoResult int

const (
	promoUnknown promoResult = iota
	promoAccepted
	promoRejected
)

func (r promoResult) String() string {
	switch r {
	case promoAccepted:
		return "accepted"
	case promoRejected:
		return "rejected"
	default:
		return "unknown"
	}
}

func (p *Provider) prepareCheckout(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*page, domain.Quote, promoResult, error) {
	if err := p.emptyCart(ctx, env); err != nil {
		return nil, domain.Quote{}, promoUnknown, fmt.Errorf("empty cart: %w", err)
	}
	if err := p.addProduct(ctx, env, spec); err != nil {
		return nil, domain.Quote{}, promoUnknown, err
	}
	quote := domain.Quote{}
	promo := promoUnknown
	if spec.Coupon != "" {
		var err error
		promo, quote.Message, err = p.applyPromo(ctx, env, spec.Coupon)
		if err != nil {
			return nil, domain.Quote{}, promoUnknown, fmt.Errorf("apply promo: %w", err)
		}
		quote.CouponValid = promo == promoAccepted
	}
	checkout, err := p.getAuth(ctx, env, "/cart.php?a=checkout&language=english")
	if err != nil {
		return nil, domain.Quote{}, promoUnknown, fmt.Errorf("checkout page: %w", err)
	}
	if kind, siteKey, ok := htmlutil.DetectCaptcha(checkout.doc); ok && kind == solver.KindTurnstile && siteKey != "" {
		p.rememberSiteKey(siteKey)
	}
	if checkoutFormNode(checkout.doc).Length() == 0 {
		return nil, domain.Quote{}, promoUnknown, fmt.Errorf("checkout form not found (cart empty or product unavailable)")
	}
	fillTotals(checkout.doc, &quote)
	pagePromos := htmlutil.DetectPagePromos(checkout.doc)
	if spec.Coupon == "" && quote.Discount.Cents == 0 && len(pagePromos) > 0 {
		code := pagePromos[0]
		autoStatus, autoMsg, autoErr := p.applyPromo(ctx, env, code)
		if autoErr == nil && autoStatus != promoRejected {
			if refreshed, refErr := p.getAuth(ctx, env, "/cart.php?a=checkout&language=english"); refErr == nil && checkoutFormNode(refreshed.doc).Length() > 0 {
				var refreshedQuote domain.Quote
				fillTotals(refreshed.doc, &refreshedQuote)
				if autoStatus == promoAccepted || refreshedQuote.Discount.Cents > 0 || (quote.Total.Cents > 0 && refreshedQuote.Total.Cents < quote.Total.Cents) || promoApplied(refreshed.doc, code) {
					checkout = refreshed
					quote = refreshedQuote
					quote.CouponValid = true
					quote.Message = fmt.Sprintf("auto promo %s applied", code)
					promo = promoAccepted
					env.Logger().Info("dmit auto promo applied",
						"product", spec.ProductID,
						"code", code,
						"subtotal", quote.Subtotal.String(),
						"discount", quote.Discount.String(),
						"total", quote.Total.String(),
					)
				} else {
					env.Logger().Info("dmit auto promo skipped", "product", spec.ProductID, "code", code, "reason", "no discount shown")
				}
			}
		} else {
			env.Logger().Info("dmit auto promo skipped", "product", spec.ProductID, "code", code, "reason", autoMsg, "err", autoErr)
		}
	}
	if spec.Coupon != "" && promo == promoUnknown {
		switch {
		case promoApplied(checkout.doc, spec.Coupon):
			promo, quote.Message = promoAccepted, "promo applied"
		case quote.Discount.Cents == 0:
			promo, quote.Message = promoRejected, "coupon not applied: checkout shows no discount"
		}
		quote.CouponValid = promo == promoAccepted
	}
	env.Logger().Info("dmit checkout prepared",
		"product", spec.ProductID,
		"cycle", spec.Cycle,
		"coupon", spec.Coupon,
		"promo_status", promo.String(),
		"page_promos", pagePromos,
		"subtotal", quote.Subtotal.String(),
		"discount", quote.Discount.String(),
		"total", quote.Total.String(),
		"gateways", htmlutil.ListGateways(checkoutFormNode(checkout.doc)),
	)
	return checkout, quote, promo, nil
}

func (p *Provider) emptyCart(ctx context.Context, env provider.Env) error {
	view, err := p.getAuth(ctx, env, "/cart.php?a=view&language=english")
	if err != nil {
		return err
	}
	token := htmlutil.CSRFToken(view.doc, view.resp.Body)
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: p.baseURL + "/cart.php?a=empty", Form: url.Values{"token": {token}}, NoRedirect: true})
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	return nil
}

func (p *Provider) addProduct(ctx context.Context, env provider.Env, spec domain.OrderSpec) error {
	query := url.Values{"a": {"add"}, "pid": {spec.ProductID}, "language": {"english"}}
	if spec.Cycle != "" {
		query.Set("billingcycle", string(spec.Cycle))
	}
	conf, err := p.getAuth(ctx, env, "/cart.php?"+query.Encode())
	if err != nil {
		return fmt.Errorf("add to cart: %w", err)
	}
	form := conf.doc.Find("#frmConfigureProduct").First()
	if form.Length() == 0 {
		if inCart(conf.resp.URL) {
			return nil
		}
		if outOfStockText.Match(conf.resp.Body) {
			return provider.ErrOutOfStock
		}
		return fmt.Errorf("configure form not found at %s", conf.resp.URL)
	}
	values := htmlutil.FormValues(form)
	values.Set("a", "confproduct")
	values.Set("configure", "true")
	if values.Get("i") == "" {
		values.Set("i", "0")
	}
	if spec.Cycle != "" {
		values.Set("billingcycle", string(spec.Cycle))
	}
	applyServerFields(values, spec)
	// Beta 商品（如 HKG Eyeball）带隐藏域 beta_ack=""，前端弹窗确认后置为 "1"。
	if _, hasBeta := values["beta_ack"]; hasBeta && values.Get("beta_ack") == "" {
		values.Set("beta_ack", "1")
	}
	// DMIT 配置页强制校验 OpenSSH 公钥（#dmitSshKey，字段名形如 customfield[2278]）。
	if sshNode := form.Find("#dmitSshKey").First(); sshNode.Length() > 0 {
		if field := sshNode.AttrOr("name", ""); field != "" && strings.TrimSpace(values.Get(field)) == "" {
			key := strings.TrimSpace(spec.SSHKey)
			if key == "" {
				var err error
				key, err = generateEphemeralSSHPubKey()
				if err != nil {
					return fmt.Errorf("generate ssh key: %w", err)
				}
			}
			values.Set(field, key)
		}
	}
	for key, value := range spec.Options {
		values.Set(key, value)
	}
	cycles, options := htmlutil.SummarizeConfigureForm(form, values)
	env.Logger().Info("dmit configure",
		"product", spec.ProductID,
		"cycle", values.Get("billingcycle"),
		"cycles_offered", cycles,
		"config_options", options,
	)
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(conf.doc, conf.resp.Body))
	}
	values.Set("ajax", "1")
	result, err := p.postAuth(ctx, env, "/cart.php", values)
	if err != nil {
		return fmt.Errorf("configure product: %w", err)
	}
	if inCart(result.resp.URL) {
		return nil
	}
	if message := ajaxErrors(result.doc); message != "" {
		if outOfStockText.MatchString(message) {
			return provider.ErrOutOfStock
		}
		return fmt.Errorf("%w: configure product: %s", provider.ErrOrderRejected, message)
	}
	return nil
}

func inCart(pageURL string) bool {
	for _, marker := range []string{"a=view", "a=checkout", "a=confdomains"} {
		if strings.Contains(pageURL, marker) {
			return true
		}
	}
	return false
}

// ajaxErrors 解析 confproduct&ajax=1 响应：FlareSolverr 会把裸 <li> 片段包在 <html><body><li>...</li></body></html> 里，
// 故无导航栏 / 表单的页面直接读 <li> 错误，完整页面只读可见的错误提示框。
func ajaxErrors(doc *goquery.Document) string {
	if doc.Find("nav, header, form").Length() == 0 {
		var messages []string
		doc.Find("li").Each(func(_ int, node *goquery.Selection) {
			if text := htmlutil.CleanText(node.Text()); text != "" {
				messages = append(messages, text)
			}
		})
		if len(messages) > 0 {
			return strings.Join(messages, "; ")
		}
	}
	return errorMessage(doc)
}

func applyServerFields(values url.Values, spec domain.OrderSpec) {
	if _, ok := values["hostname"]; ok && (values.Get("hostname") == "" || spec.Hostname != "") {
		hostname := spec.Hostname
		if hostname == "" {
			hostname = "vps-" + strings.ToLower(rand.Text()[:6]) + ".local"
		}
		values.Set("hostname", hostname)
	}
	if _, ok := values["rootpw"]; ok && (values.Get("rootpw") == "" || strings.EqualFold(values.Get("rootpw"), "N/A")) {
		values.Set("rootpw", "Dm"+rand.Text()[:14]+"#9")
	}
	if _, ok := values["ns1prefix"]; ok && values.Get("ns1prefix") == "" {
		values.Set("ns1prefix", "ns1-dmit-io")
	}
	if _, ok := values["ns2prefix"]; ok && values.Get("ns2prefix") == "" {
		values.Set("ns2prefix", "ns2-dmit-io")
	}
}

// generateEphemeralSSHPubKey 生成合法的 OpenSSH ssh-ed25519 公钥（用户未配置默认 SSH 公钥时兜底，满足 DMIT 必填校验）。
func generateEphemeralSSHPubKey() (string, error) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	const keyType = "ssh-ed25519"
	buf := make([]byte, 0, 4+len(keyType)+4+len(pub))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(keyType)))
	buf = append(buf, keyType...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(pub)))
	buf = append(buf, pub...)
	return keyType + " " + base64.StdEncoding.EncodeToString(buf) + " restockd@ephemeral", nil
}

const promoCodeSelector = `.promo-code, .view-cart-promotion-code, .promotion-code, .promo-code-applied`

func (p *Provider) applyPromo(ctx context.Context, env provider.Env, code string) (promoResult, string, error) {
	view, err := p.getAuth(ctx, env, "/cart.php?a=view&language=english")
	if err != nil {
		return promoUnknown, "", err
	}
	token := htmlutil.CSRFToken(view.doc, view.resp.Body)
	result, err := p.postAuth(ctx, env, "/cart.php?a=view", url.Values{"token": {token}, "promocode": {code}, "validatepromo": {"Validate Code"}})
	if err != nil {
		return promoUnknown, "", err
	}
	if message := errorMessage(result.doc); message != "" {
		return promoRejected, message, nil
	}
	if promoApplied(result.doc, code) {
		return promoAccepted, "promo applied", nil
	}
	return promoUnknown, "promo not confirmed by page", nil
}

func promoApplied(doc *goquery.Document, code string) bool {
	if doc.Find(`a[href*="removepromo"]`).Length() > 0 {
		return true
	}
	applied := false
	doc.Find(promoCodeSelector).EachWithBreak(func(_ int, node *goquery.Selection) bool {
		applied = strings.Contains(strings.ToLower(node.Text()), strings.ToLower(code))
		return !applied
	})
	return applied
}

func checkoutFormNode(doc *goquery.Document) *goquery.Selection {
	for _, selector := range []string{`#frmCheckout`, `form[name="orderfrm"]`} {
		if form := doc.Find(selector).First(); form.Length() > 0 {
			return form
		}
	}
	return doc.Find(`form[action*="a=checkout"]`).First()
}

func pickGateway(form *goquery.Selection, preferred string) (string, error) {
	var gateways []string
	form.Find(`input[name="paymentmethod"], select[name="paymentmethod"] option`).Each(func(_ int, node *goquery.Selection) {
		if value := node.AttrOr("value", ""); value != "" {
			gateways = append(gateways, value)
		}
	})
	if preferred != "" {
		for _, gateway := range gateways {
			if strings.EqualFold(gateway, preferred) {
				return gateway, nil
			}
		}
		if len(gateways) > 0 {
			return "", fmt.Errorf("gateway %q not offered, available: %s", preferred, strings.Join(gateways, ","))
		}
		return preferred, nil
	}
	if len(gateways) == 0 {
		return "", errors.New("no payment method on checkout page")
	}
	return gateways[0], nil
}

func fillTotals(doc *goquery.Document, quote *domain.Quote) {
	if money, ok := htmlutil.ParseMoney(doc.Find("#totalDueToday, .total-due-today .amt, #totalCartPrice, .order-summary .total").First().Text(), "USD"); ok {
		quote.Total = money
	}
	if money, ok := htmlutil.ParseMoney(doc.Find("#discount, .bordered-totals .discount, .promo-discount").First().Text(), "USD"); ok {
		quote.Discount = money
	}
	if money, ok := htmlutil.ParseMoney(doc.Find("#subtotal, .subtotal span:last-child").First().Text(), "USD"); ok {
		quote.Subtotal = money
	} else {
		quote.Subtotal = quote.Total
		if quote.Discount.Currency == quote.Total.Currency {
			quote.Subtotal.Cents += quote.Discount.Cents
		}
	}
}

func solvePageCaptcha(ctx context.Context, env provider.Env, doc *goquery.Document, values url.Values, pageURL, purpose string, pre *provider.Prefetch) (string, error) {
	kind, siteKey, found := htmlutil.DetectCaptcha(doc)
	if !found {
		return "", nil
	}
	challenge := solver.Challenge{
		Kind:      kind,
		SiteKey:   siteKey,
		Invisible: kind == solver.KindRecaptchaV2 && htmlutil.InvisibleRecaptcha(doc),
		PageURL:   pageURL,
		Purpose:   purpose,
	}
	solution, err := pre.Solve(ctx, env, challenge)
	if err != nil {
		return "", err
	}
	values.Set(htmlutil.CaptchaField(kind), solution.Token)
	return solution.SolvedBy, nil
}

func (p *Provider) rememberSiteKey(siteKey string) {
	p.mu.Lock()
	p.checkoutSiteKey = siteKey
	p.mu.Unlock()
}

func (p *Provider) knownSiteKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cmp.Or(p.checkoutSiteKey, defaultTurnstileSiteKey)
}

func errorMessage(doc *goquery.Document) string {
	message := ""
	doc.Find(".alert-danger, .checkout-error-feedback, .errorbox, #errorBox").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		if isHidden(node) {
			return true
		}
		message = htmlutil.CleanText(node.Text())
		return message == ""
	})
	return message
}

func isHidden(node *goquery.Selection) bool {
	for current := node; current.Length() > 0; current = current.Parent() {
		if current.HasClass("hidden") || current.HasClass("d-none") || current.HasClass("w-hidden") {
			return true
		}
		style := strings.ReplaceAll(strings.ToLower(current.AttrOr("style", "")), " ", "")
		if strings.Contains(style, "display:none") {
			return true
		}
	}
	return false
}

var (
	orderNumberPattern   = regexp.MustCompile(`(?i)(?:order number is|订单号(?:码)?(?:是|为)?|訂單(?:編號|號碼|号)(?:是|為)?)\s*[:：]?\s*(?:<[^>]+>\s*)*(\d+)`)
	invoicePattern       = regexp.MustCompile(`viewinvoice\.php\?id=(\d+)`)
	orderIDPattern       = regexp.MustCompile(`[?&]orderid=(\d+)|[?&]id=(\d+)`)
	serviceIDPattern     = regexp.MustCompile(`productdetails&(?:amp;)?id=(\d+)`)
	viewInvoiceIDPattern = regexp.MustCompile(`viewinvoice\.php\?id=(\d+)`)
)

func parseCompletion(done *page, baseURL string, quote domain.Quote) (domain.OrderResult, error) {
	result := domain.OrderResult{Total: quote.Total}
	body := string(done.resp.Body)
	if match := invoicePattern.FindStringSubmatch(done.resp.URL + " " + body); match != nil {
		result.InvoiceID = match[1]
		result.PayURL = baseURL + "/viewinvoice.php?id=" + match[1]
	}
	if match := orderNumberPattern.FindStringSubmatch(body); match != nil {
		result.OrderID = match[1]
	} else if strings.Contains(done.resp.URL, "a=complete") {
		if match := orderIDPattern.FindStringSubmatch(done.resp.URL); match != nil {
			result.OrderID = match[1] + match[2]
		}
	}
	if result.OrderID == "" && result.InvoiceID == "" {
		if message := errorMessage(done.doc); message != "" {
			if outOfStockText.MatchString(message) {
				return result, provider.ErrOutOfStock
			}
			return result, fmt.Errorf("%w: checkout rejected: %s", provider.ErrOrderRejected, message)
		}
		return result, fmt.Errorf("order confirmation not recognized at %s", done.resp.URL)
	}
	result.Message = "order placed, invoice unpaid"
	return result, nil
}

// CancelOrder 实现 provider.Canceler：只查出账单对应的服务并说明为什么不能在这里取消，从不提交取消请求。
// 未付款订单的服务是待开通（pending），DMIT 不给它开自助取消（取消页直接跳回详情页）；能自助取消的是已开通服务，
// 也就是已经付过款的。订单记录里没有付款状态，付款后仍是「已锁单」，这时提交「立即取消」会终止用户在用的机器。
func (p *Provider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	invoiceID := result.InvoiceID
	if match := viewInvoiceIDPattern.FindStringSubmatch(result.PayURL); invoiceID == "" && match != nil {
		invoiceID = match[1]
	}
	if invoiceID == "" {
		return errors.New("order has no invoice id")
	}
	service, err := p.serviceForInvoice(ctx, env, invoiceID)
	if err != nil {
		return err
	}
	if service.Status == "pending" {
		return fmt.Errorf("%w: DMIT 不支持客户自助取消待开通（pending）服务 %s；账单 %s 若未付款，到期后由商家按规则作废，急需取消请提交工单", provider.ErrNotSupported, service.ID, invoiceID)
	}
	return fmt.Errorf("%w: 服务 %s 状态为 %s，账单 %s 可能已付款，为避免误终止服务，不提交取消；确需取消请到 DMIT 客户区操作", provider.ErrNotSupported, service.ID, cmp.Or(service.Status, "未知"), invoiceID)
}

// clientService 客户区里的一项服务；Status 为空表示来源（旧版 HTML 列表）不带状态。
type clientService struct {
	ID     string
	Status string
}

// listServices 先用 DMIT 服务数据接口，失败或为空时回落到 WHMCS 标准服务列表 HTML，按 id 从新到旧排列。
func (p *Provider) listServices(ctx context.Context, env provider.Env) ([]clientService, error) {
	services, kernelErr := p.kernelServices(ctx, env)
	if kernelErr == nil && len(services) > 0 {
		return services, nil
	}
	if errors.Is(kernelErr, provider.ErrSessionExpired) {
		return nil, kernelErr
	}
	list, err := p.getAuth(ctx, env, "/clientarea.php?action=services")
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	var ids []int
	for _, match := range serviceIDPattern.FindAllSubmatch(list.resp.Body, -1) {
		if id, err := strconv.Atoi(string(match[1])); err == nil && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ids)))
	if len(ids) == 0 && kernelErr != nil {
		return nil, fmt.Errorf("list services: %w", kernelErr)
	}
	services = services[:0]
	for _, id := range ids {
		services = append(services, clientService{ID: strconv.Itoa(id)})
	}
	return services, nil
}

// kernelServices 读取 get_products.php：{"result":"success","data":{"items":[{"id":1002,"status":"pending",...}]}}。
// 经 FlareSolverr 取回时 JSON 会被浏览器包进 <pre>，两种形态都要认。
func (p *Provider) kernelServices(ctx context.Context, env provider.Env) ([]clientService, error) {
	loaded, err := p.getAuth(ctx, env, kernelProductsPath)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(string(loaded.resp.Body))
	if !strings.HasPrefix(raw, "{") {
		raw = strings.TrimSpace(loaded.doc.Find("pre").First().Text())
		if raw == "" {
			raw = strings.TrimSpace(loaded.doc.Find("body").Text())
		}
	}
	var payload struct {
		Result string `json:"result"`
		Data   struct {
			Items []struct {
				ID     json.Number `json:"id"`
				Status string      `json:"status"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("parse %s: %w", kernelProductsPath, err)
	}
	if payload.Result != "" && payload.Result != "success" {
		return nil, fmt.Errorf("%s returned result=%s", kernelProductsPath, payload.Result)
	}
	services := make([]clientService, 0, len(payload.Data.Items))
	for _, item := range payload.Data.Items {
		if _, err := strconv.Atoi(item.ID.String()); err != nil {
			continue
		}
		services = append(services, clientService{ID: item.ID.String(), Status: strings.ToLower(strings.TrimSpace(item.Status))})
	}
	sort.SliceStable(services, func(i, j int) bool {
		a, _ := strconv.Atoi(services[i].ID)
		b, _ := strconv.Atoi(services[j].ID)
		return a > b
	})
	return services, nil
}

func (p *Provider) serviceForInvoice(ctx context.Context, env provider.Env, invoiceID string) (clientService, error) {
	services, err := p.listServices(ctx, env)
	if err != nil {
		return clientService{}, err
	}
	for i, service := range services {
		if i == maxServicesScanned {
			break
		}
		detail, err := p.getAuth(ctx, env, "/clientarea.php?action=productdetails&id="+service.ID)
		if err != nil {
			return clientService{}, err
		}
		if strings.Contains(string(detail.resp.Body), "viewinvoice.php?id="+invoiceID+`"`) || strings.Contains(string(detail.resp.Body), "viewinvoice.php?id="+invoiceID+"&") {
			return service, nil
		}
	}
	return clientService{}, fmt.Errorf("no service found for invoice %s among the latest %d services", invoiceID, min(len(services), maxServicesScanned))
}
