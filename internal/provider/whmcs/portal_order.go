package whmcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Client area of the custom front end (SixtyNet since 2026-12). WHMCS still runs behind it, but none of its pages are
// reachable. Plain server-rendered forms, no captcha:
//
//   - POST /account/login: csrf, email, password. Success lands on /account/.
//   - GET /account/order/<pid>?cycle=&o<id>=&promo= prices the selection and renders #order-form (csrf, once and the
//     selection as hidden fields). A sold-out plan has no #order-form.
//   - POST the form plus method and tos=on: the order and its unpaid invoice are created and the reply is the hand-over
//     to the payment provider, with the invoice in #pay-form[data-back]. A refusal lands back on the order page.
//   - Customers cannot cancel an unpaid order.
const portalAccount = "/account"

var (
	portalInvoicePattern = regexp.MustCompile(`/account/invoices/(\d+)`)
	portalTotalPattern   = regexp.MustCompile(`Invoice #\d+\s*·\s*([^<]+)`)
	portalSoldOutPattern = regexp.MustCompile(`(?i)sold out|out of stock|售罄|缺货`)
)

type portalState int

const (
	portalUnknown portalState = iota
	portalNo
	portalYes
)

// notePortal records which front end a product group page came from.
func (p *Provider) notePortal(isPortal bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.portal = portalNo
	if isPortal {
		p.portal = portalYes
	}
}

// usesPortal reports whether the site runs the custom front end. Before the first poll it is looked up; when that
// fails the site is treated as a normal WHMCS, whose own requests then report the problem.
func (p *Provider) usesPortal(ctx context.Context, env provider.Env) bool {
	p.mu.Lock()
	state := p.portal
	p.mu.Unlock()
	if state == portalUnknown {
		group, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.GroupURL(p.groups[0])})
		var httpErr *fetch.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound && p.useRouteParam(p.groups[0]) {
			// No short URLs, like in Catalog: the front end only maps index.php?rp=/store/<group>.
			group, err = fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.GroupURL(p.groups[0])})
		}
		if err != nil {
			return false
		}
		isPortal := group.doc.Find(portalBadge).Length() > 0
		p.notePortal(isPortal)
		return isPortal
	}
	return state == portalYes
}

// portalLoginPage: visitors are redirected to /account/login.
func portalLoginPage(loaded *page) bool {
	return strings.Contains(loaded.resp.URL, portalAccount+"/login")
}

func portalAlert(doc *goquery.Document) string {
	return htmlutil.CleanText(doc.Find("main .alert").First().Text())
}

func (p *Provider) portalLogin(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginURL := p.baseURL + portalAccount + "/login"
	loaded, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: loginURL})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if !portalLoginPage(loaded) {
		return p.portalSession(ctx, env)
	}
	form := passwordForm(loaded.doc)
	if form == nil {
		return provider.SessionInfo{}, errors.New("login form not found")
	}
	values := htmlutil.FormValues(form)
	values.Set("email", creds.Username)
	values.Set("password", creds.Password)
	result, err := p.portalPost(ctx, env, loginURL, values)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if portalLoginPage(result) {
		message := cmp.Or(portalAlert(result.doc), "still on login page")
		if transient := regexp.MustCompile(`(?i)too many|try again later|expired`); transient.MatchString(message) {
			return provider.SessionInfo{}, fmt.Errorf("login: %s", message)
		}
		if result.doc.Find(`main input[name="code"]`).Length() > 0 {
			return provider.SessionInfo{}, fmt.Errorf("%w: two-step sign-in is enabled", provider.ErrAccountAction)
		}
		return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	return p.portalSession(ctx, env)
}

func (p *Provider) portalPost(ctx context.Context, env provider.Env, target string, values url.Values) (*page, error) {
	return fetchPage(ctx, env, &fetch.Request{Method: http.MethodPost, URL: target, Form: values, Header: http.Header{
		"Origin": {p.baseURL}, "Referer": {target},
	}})
}

func (p *Provider) portalSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	area, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + portalAccount + "/"})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if portalLoginPage(area) {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	info := provider.SessionInfo{}
	area.doc.Find("main dt").Each(func(_ int, term *goquery.Selection) {
		value := htmlutil.CleanText(term.NextFiltered("dd").Text())
		switch htmlutil.CleanText(term.Text()) {
		case "Email":
			info.Identity = value
		case "Credit balance":
			if money, ok := htmlutil.ParseMoney(value, p.currency); ok {
				info.Balance = &money
			}
		}
	})
	return info, nil
}

// portalOption finds the value of a product option: spec keys are the field name ("o41") or its label.
func portalOption(form *goquery.Selection, key, want string) (field, value string, err error) {
	sel := form.Find("select").FilterFunction(func(_ int, s *goquery.Selection) bool {
		label := form.Find(fmt.Sprintf("label[for=%q]", s.AttrOr("id", ""))).Text()
		return s.AttrOr("name", "") == key || strings.EqualFold(htmlutil.CleanText(label), key)
	}).First()
	if sel.Length() == 0 {
		return "", "", fmt.Errorf("%w: option %q not offered", provider.ErrOrderRejected, key)
	}
	sel.Find("option").EachWithBreak(func(_ int, option *goquery.Selection) bool {
		label, _, _ := strings.Cut(htmlutil.CleanText(option.Text()), " (+")
		if option.AttrOr("value", "") == want || strings.EqualFold(label, want) {
			value = option.AttrOr("value", "")
			return false
		}
		return true
	})
	if value == "" {
		return "", "", fmt.Errorf("%w: %s has no choice %q", provider.ErrOrderRejected, key, want)
	}
	return sel.AttrOr("name", ""), value, nil
}

// portalCheckout opens the order page with the selection applied and returns the form that places the order.
func (p *Provider) portalCheckout(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*goquery.Selection, *page, domain.Quote, error) {
	orderURL := p.baseURL + portalAccount + "/order/" + url.PathEscape(spec.ProductID)
	open := func(query url.Values) (*page, error) {
		target := orderURL
		if len(query) > 0 {
			target += "?" + query.Encode()
		}
		loaded, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: target})
		if err == nil && portalLoginPage(loaded) {
			return nil, provider.ErrSessionExpired
		}
		return loaded, err
	}
	query := url.Values{}
	if spec.Cycle != "" {
		query.Set("cycle", string(spec.Cycle))
	}
	if coupon := strings.TrimSpace(spec.Coupon); coupon != "" {
		query.Set("promo", coupon)
	}
	loaded, err := open(query)
	if err != nil {
		return nil, nil, domain.Quote{}, err
	}
	if len(spec.Options) > 0 {
		config := loaded.doc.Find(`form[method="get"]`).First()
		for key, want := range spec.Options {
			field, value, err := portalOption(config, key, want)
			if err != nil {
				return nil, nil, domain.Quote{}, err
			}
			query.Set(field, value)
		}
		if loaded, err = open(query); err != nil {
			return nil, nil, domain.Quote{}, err
		}
	}
	form := loaded.doc.Find("#order-form")
	if form.Length() == 0 {
		message := cmp.Or(portalAlert(loaded.doc), "no order form on the page")
		if portalSoldOutPattern.MatchString(message) {
			return nil, nil, domain.Quote{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return nil, nil, domain.Quote{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	if got := form.Find(`input[name="cycle"]`).AttrOr("value", ""); spec.Cycle != "" && got != string(spec.Cycle) {
		return nil, nil, domain.Quote{}, fmt.Errorf("%w: cycle %s not offered (page chose %s)", provider.ErrOrderRejected, spec.Cycle, got)
	}
	total, ok := htmlutil.ParseMoney(loaded.doc.Find("aside tr.total .num").First().Text(), p.currency)
	if !ok {
		return nil, nil, domain.Quote{}, errors.New("price not found on the order page")
	}
	quote := domain.Quote{Subtotal: total, Total: total, Discount: domain.Money{Currency: total.Currency}, CouponValid: true}
	discounted := false
	loaded.doc.Find("aside tbody tr").Each(func(_ int, row *goquery.Selection) {
		if !strings.EqualFold(htmlutil.CleanText(row.Find("td").First().Text()), "Discount") {
			return
		}
		if money, ok := htmlutil.ParseMoney(row.Find(".num").Text(), p.currency); ok {
			money.Cents = max(money.Cents, -money.Cents)
			quote.Discount, discounted = money, true
			quote.Subtotal.Cents = total.Cents + money.Cents
		}
	})
	if spec.Coupon != "" && !discounted {
		return nil, nil, domain.Quote{}, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, spec.Coupon, cmp.Or(portalAlert(loaded.doc), "no discount applied"))
	}
	return form, loaded, quote, nil
}

func (p *Provider) portalPlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	if spec.Qty > 1 {
		return domain.OrderResult{}, fmt.Errorf("%w: the site orders one server at a time", provider.ErrOrderRejected)
	}
	form, loaded, quote, err := p.portalCheckout(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	values := htmlutil.FormValues(form)
	if spec.Gateway != "" {
		known := form.Find(`select[name="method"] option`).FilterFunction(func(_ int, option *goquery.Selection) bool {
			return strings.EqualFold(option.AttrOr("value", ""), spec.Gateway)
		})
		if known.Length() == 0 {
			return domain.OrderResult{}, fmt.Errorf("%w: payment method %q not offered", provider.ErrOrderRejected, spec.Gateway)
		}
		values.Set("method", known.First().AttrOr("value", ""))
	} else if alipay := form.Find(`select[name="method"] option:contains("Alipay")`).First(); alipay.Length() > 0 {
		values.Set("method", alipay.AttrOr("value", ""))
	}
	values.Set("tos", "on")
	if spec.DryRun {
		return domain.OrderResult{Total: quote.Total, Message: "dry run: stopped before submit; gateway=" + values.Get("method")}, nil
	}
	done, err := p.portalPost(ctx, env, htmlutil.Resolve(loaded.resp.URL, form.AttrOr("action", "")), values)
	if err != nil {
		return domain.OrderResult{}, err
	}
	return p.portalOutcome(done, quote)
}

func (p *Provider) portalOutcome(done *page, quote domain.Quote) (domain.OrderResult, error) {
	if portalLoginPage(done) {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	reference := done.doc.Find("#pay-form").AttrOr("data-back", "") + " " + done.resp.URL
	if match := portalInvoicePattern.FindStringSubmatch(reference); match != nil {
		result := domain.OrderResult{
			InvoiceID: match[1],
			PayURL:    p.baseURL + portalAccount + "/invoices/" + match[1],
			Total:     quote.Total,
			Message:   "order placed (unpaid invoice)",
		}
		// The invoice adds the fee of the payment method.
		if total := portalTotalPattern.FindStringSubmatch(done.doc.Find("main").Text()); total != nil {
			if money, ok := htmlutil.ParseMoney(total[1], p.currency); ok {
				result.Total = money
			}
		}
		return result, nil
	}
	message := cmp.Or(portalAlert(done.doc), "no invoice; landed on "+done.resp.URL)
	if portalSoldOutPattern.MatchString(message) {
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
	}
	return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
}
