package sixclouds

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// Login and ordering use the no-JavaScript path of the site's Next.js server actions: each form carries hidden
// $ACTION_* fields (they change with every site release, so the page is always read first) and is posted back to its
// own URL as multipart/form-data. No captcha on either form.
//
//   - /login: email, password. Success is a 303 to /portal with the cookie "sid"; failure is the page with role="alert".
//   - /shop/<pid>?planSubId=<sub>&cycle=<cycle>: planSubId, cycle, os, rootpw, qty, promo, accept. Success is a 303 to
//     /ordered?order=<id>&invoice=<id>; the unpaid invoice is payable at /pay/<invoice> and lapses after a day.
//   - The site has no way for a customer to cancel an unpaid order.
var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Orderer        = (*Provider)(nil)

	soldOutText = regexp.MustCompile(`缺货|售罄|库存不足|无货|(?i)out of stock|sold out`)
	couponText  = regexp.MustCompile(`优惠码|(?i)promo|coupon`)
)

const maxQty = 20

type page struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func (p *Provider) load(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: cmp.Or(resp.URL, req.URL)}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	return &page{resp: resp, doc: doc}, nil
}

// submit posts a server-action form. Redirects are followed, so the outcome is in the final URL.
func (p *Provider) submit(ctx context.Context, env provider.Env, target string, values url.Values) (*page, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, value := range values[name] {
			if err := writer.WriteField(name, value); err != nil {
				return nil, err
			}
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return p.load(ctx, env, &fetch.Request{Method: http.MethodPost, URL: target, JSON: body.Bytes(), Header: http.Header{
		"Content-Type": {writer.FormDataContentType()}, "Origin": {p.baseURL}, "Referer": {target},
	}})
}

// formWith returns the form that holds the given field.
func formWith(doc *goquery.Document, field string) *goquery.Selection {
	form := doc.Find("form").FilterFunction(func(_ int, s *goquery.Selection) bool {
		return s.Find(fmt.Sprintf("[name=%q]", field)).Length() > 0
	}).First()
	if form.Length() == 0 {
		return nil
	}
	return form
}

func alertText(doc *goquery.Document) string {
	return htmlutil.CleanText(doc.Find(`main [role="alert"], form [role="alert"], [role="alert"]`).First().Text())
}

func pathOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.Path, "/")
}

// Login implements provider.Authenticator.
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginURL := p.baseURL + "/login"
	loaded, err := p.load(ctx, env, &fetch.Request{Method: http.MethodGet, URL: loginURL})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if strings.HasPrefix(pathOf(loaded.resp.URL), "/portal") {
		return p.CheckSession(ctx, env)
	}
	form := formWith(loaded.doc, "password")
	if form == nil {
		return provider.SessionInfo{}, errors.New("login form not found")
	}
	values := htmlutil.FormValues(form)
	values.Set("email", creds.Username)
	values.Set("password", creds.Password)
	result, err := p.submit(ctx, env, loginURL, values)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if pathOf(result.resp.URL) == "/login" {
		message := alertText(result.doc)
		if strings.Contains(message, "密码") {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %s", cmp.Or(message, "still on the login page"))
	}
	info, err := p.CheckSession(ctx, env)
	info.Identity = cmp.Or(creds.Username, info.Identity)
	return info, err
}

// CheckSession implements provider.SessionChecker: /portal redirects visitors to /login.
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	loaded, err := p.load(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + "/portal"})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if !strings.HasPrefix(pathOf(loaded.resp.URL), "/portal") || formWith(loaded.doc, "password") != nil {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	info := provider.SessionInfo{}
	if card := htmlutil.CleanText(loaded.doc.Find(`a[href="/portal/invoices"]:contains("账户余额")`).First().Text()); card != "" {
		if money, ok := htmlutil.ParseMoney(card, currency); ok {
			info.Balance = &money
		}
	}
	return info, nil
}

type orderForm struct {
	url    string
	values url.Values
	total  domain.Money
	cycle  domain.BillingCycle
	osName string
}

// osLabels maps the os radio values to "Debian 12"-style names: the radios only show the version, the family is on the
// button of the group they sit in.
func osLabels(form *goquery.Selection) []domain.Choice {
	var out []domain.Choice
	family := ""
	form.Find(`button[type="button"], input[name="os"]`).Each(func(_ int, node *goquery.Selection) {
		if goquery.NodeName(node) == "button" {
			if name, _, ok := strings.Cut(spaced(node), " 个版本"); ok {
				family = strings.TrimSpace(strings.TrimRight(name, "0123456789 "))
			}
			return
		}
		out = append(out, domain.Choice{Value: node.AttrOr("value", ""), Label: strings.TrimSpace(family + " " + spaced(node.Closest("label")))})
	})
	return out
}

// spaced is the text of a node with a space between its text nodes.
func spaced(node *goquery.Selection) string {
	var parts []string
	node.Find("*").AddSelection(node).Contents().Each(func(_ int, child *goquery.Selection) {
		if goquery.NodeName(child) == "#text" {
			parts = append(parts, child.Text())
		}
	})
	return htmlutil.CleanText(strings.Join(parts, " "))
}

func pickOS(choices []domain.Choice, want string) (domain.Choice, bool) {
	compact := func(text string) string {
		return strings.ToLower(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(text))
	}
	for _, item := range choices {
		if item.Value == want || compact(item.Label) == compact(want) {
			return item, true
		}
	}
	return domain.Choice{}, false
}

func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*orderForm, error) {
	pid, sub, _ := strings.Cut(spec.ProductID, "-")
	if _, err := strconv.Atoi(pid); err != nil {
		return nil, fmt.Errorf("%w: bad product id %q", provider.ErrOrderRejected, spec.ProductID)
	}
	cycle := cmp.Or(spec.Cycle, domain.CycleMonthly)
	query := url.Values{"cycle": {string(cycle)}}
	if sub != "" {
		query.Set("planSubId", sub)
	}
	target := p.baseURL + "/shop/" + pid + "?" + query.Encode()
	loaded, err := p.load(ctx, env, &fetch.Request{Method: http.MethodGet, URL: target})
	if err != nil {
		return nil, err
	}
	if pathOf(loaded.resp.URL) == "/login" {
		return nil, provider.ErrSessionExpired
	}
	form := formWith(loaded.doc, "cycle")
	if form == nil {
		text := htmlutil.CleanText(loaded.doc.Find("main").Text())
		if soldOutText.MatchString(text) {
			return nil, fmt.Errorf("%w: no order form on the product page", provider.ErrOutOfStock)
		}
		if loaded.doc.Find(`main a[href^="/login"]`).Length() > 0 {
			return nil, provider.ErrSessionExpired
		}
		return nil, fmt.Errorf("order form not found on %s", target)
	}
	if sub != "" {
		radio := form.Find(fmt.Sprintf(`input[name="planSubId"][value=%q]`, sub))
		if radio.Length() == 0 && form.Find(`input[name="planSubId"]`).Length() > 0 {
			return nil, fmt.Errorf("%w: plan %s is no longer offered", provider.ErrOutOfStock, sub)
		}
		if _, disabled := radio.Attr("disabled"); disabled {
			return nil, fmt.Errorf("%w: plan %s", provider.ErrOutOfStock, sub)
		}
	}
	cycleRadio := form.Find(fmt.Sprintf(`input[name="cycle"][value=%q]`, string(cycle)))
	if cycleRadio.Length() == 0 {
		return nil, fmt.Errorf("%w: cycle %s not offered", provider.ErrOrderRejected, cycle)
	}
	out := &orderForm{url: target, cycle: cycle, values: htmlutil.FormValues(form)}
	price, ok := htmlutil.ParseMoney(regexp.MustCompile(`¥\s*[\d,.]+`).FindString(spaced(cycleRadio.Closest("label"))), currency)
	if !ok {
		return nil, fmt.Errorf("price of cycle %s not found", cycle)
	}
	qty := min(max(spec.Qty, 1), maxQty)
	out.total = domain.Money{Cents: price.Cents * int64(qty), Currency: currency}
	if sub != "" {
		out.values.Set("planSubId", sub)
	}
	out.values.Set("cycle", string(cycle))
	out.values.Set("qty", strconv.Itoa(qty))
	out.values.Set("promo", strings.TrimSpace(spec.Coupon))
	out.values.Set("accept", "on")
	out.values.Set("rootpw", randomPassword())
	choices := osLabels(form)
	if want := strings.TrimSpace(spec.OS); want != "" {
		choice, ok := pickOS(choices, want)
		if !ok {
			return nil, fmt.Errorf("%w: OS %q not offered", provider.ErrOrderRejected, want)
		}
		out.values.Set("os", choice.Value)
	}
	if choice, ok := pickOS(choices, out.values.Get("os")); ok {
		out.osName = choice.Label
	}
	return out, nil
}

// randomPassword is what the order page's script does; the site mails the password with the server details.
func randomPassword() string { return rand.Text()[:14] + "a1" }

// Quote implements provider.Orderer. Promo codes are only checked by the site when the order is submitted.
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	form, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	quote := domain.Quote{Subtotal: form.total, Total: form.total, Discount: domain.Money{Currency: currency}, CouponValid: spec.Coupon == ""}
	if spec.Coupon != "" {
		quote.Message = "the site checks promo codes only when the order is submitted"
	}
	return quote, nil
}

// PlaceOrder implements provider.Orderer: one form post, up to 20 servers per order.
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	form, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	summary := fmt.Sprintf("%s os=%s qty=%s", form.cycle, form.osName, form.values.Get("qty"))
	if spec.DryRun {
		return domain.OrderResult{Total: form.total, Message: "dry run: stopped before submit; " + summary}, nil
	}
	result, err := p.submit(ctx, env, form.url, form.values)
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("submit order: %w", err)
	}
	return p.outcome(result, form.total, summary)
}

func (p *Provider) outcome(result *page, total domain.Money, summary string) (domain.OrderResult, error) {
	landed, err := url.Parse(result.resp.URL)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if landed.Path == "/login" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	if invoice := landed.Query().Get("invoice"); landed.Path == "/ordered" && invoice != "" {
		return domain.OrderResult{
			OrderID:   landed.Query().Get("order"),
			InvoiceID: invoice,
			PayURL:    p.baseURL + "/pay/" + url.PathEscape(invoice),
			Total:     total,
			Message:   "order placed (unpaid invoice, root password comes with the delivery mail): " + summary,
		}, nil
	}
	message := cmp.Or(alertText(result.doc), "no message; landed on "+landed.Path)
	switch {
	case soldOutText.MatchString(message):
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
	case couponText.MatchString(message):
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrCouponInvalid, message)
	}
	return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
}
