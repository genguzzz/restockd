package flawlessnode

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/provider/paymenter"
)

// Ordering: GET /deploy?region=&net=&type=&size=&term= (login needed) preselects the plan in the Livewire component
// "quick-deploy.deploy-page". Setting tos and the hostname and calling deploy() creates the order in one request and
// redirects to /invoices/<id>?pay=1. The invoice stays unpaid for 10 minutes, then the site cancels the order.
var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Orderer        = (*Provider)(nil)

	invoicePattern = regexp.MustCompile(`/invoices/(\d+)`)
	osPattern      = regexp.MustCompile(`selectCheckoutValue\('virtfusion_os',\s*'([^']+)'\)`)
	soldOutText    = regexp.MustCompile(`(?i)out of stock|sold out|no longer available|not available|缺货|售罄|库存不足|无货|暂不可用`)
	hostnameJunk   = regexp.MustCompile(`[^a-z0-9-]+`)
)

const deployComponent = "quick-deploy.deploy-page"

// Login implements provider.Authenticator.
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	return p.panel.Authenticator().Login(ctx, env, creds)
}

// CheckSession implements provider.SessionChecker.
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	return p.panel.SessionChecker().CheckSession(ctx, env)
}

type deployState struct {
	Size     string `json:"size"`
	Term     string `json:"term"`
	CouponID any    `json:"couponId"`
	// Quoted is "USD|10.00|10.00": currency, price before and after the promo code.
	Quoted string `json:"quoted"`
}

type deployForm struct {
	component *paymenter.Component
	updates   map[string]any
	quote     domain.Quote
	summary   string
}

func termOf(cycle domain.BillingCycle) (string, bool) {
	term, ok := map[domain.BillingCycle]string{
		"":                       "recurring:1:month",
		domain.CycleMonthly:      "recurring:1:month",
		domain.CycleQuarterly:    "recurring:3:month",
		domain.CycleSemiannually: "recurring:6:month",
		domain.CycleAnnually:     "recurring:1:year",
	}[cycle]
	return term, ok
}

// pageOf returns the order page of a plan, from the last catalog or a fresh one.
func (p *Provider) pageOf(ctx context.Context, env provider.Env, slug string) (*url.URL, []domain.Price, error) {
	for attempt := range 2 {
		p.mu.Lock()
		product, ok := p.products[slug]
		p.mu.Unlock()
		if ok {
			page, err := url.Parse(product.URL)
			return page, product.Prices, err
		}
		if attempt == 0 {
			if _, err := p.Catalog(ctx, env); err != nil {
				return nil, nil, err
			}
		}
	}
	return nil, nil, fmt.Errorf("%w: %s is no longer listed", provider.ErrOutOfStock, slug)
}

func (p *Provider) prepare(ctx context.Context, env provider.Env, spec domain.OrderSpec) (*deployForm, error) {
	page, prices, err := p.pageOf(ctx, env, spec.ProductID)
	if err != nil {
		return nil, err
	}
	// Yearly-only plans exist: without an explicit cycle take the first one offered.
	cycle := spec.Cycle
	if cycle == "" && len(prices) > 0 {
		cycle = prices[0].Cycle
	}
	term, ok := termOf(cycle)
	if !ok {
		return nil, fmt.Errorf("%w: cycle %s not supported", provider.ErrOrderRejected, cycle)
	}
	query := page.Query()
	query.Set("term", term)
	component, ok, err := p.panel.Open(ctx, env, page.Path+"?"+query.Encode(), deployComponent)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("component %s not found on the deploy page", deployComponent)
	}
	var state deployState
	if err := component.Data(&state); err != nil {
		return nil, fmt.Errorf("deploy page state: %w", err)
	}
	if state.Size != spec.ProductID {
		// The page falls back to another plan when the requested one cannot be bought.
		return nil, fmt.Errorf("%w: the deploy page does not offer %s", provider.ErrOutOfStock, spec.ProductID)
	}
	if state.Term != term {
		return nil, fmt.Errorf("%w: cycle %s not offered (page chose %s)", provider.ErrOrderRejected, cycle, state.Term)
	}
	if coupon := strings.TrimSpace(spec.Coupon); coupon != "" {
		outcome, err := component.Call(ctx, map[string]any{"promo": coupon}, "applyPromo")
		if err != nil {
			return nil, err
		}
		if err := component.Data(&state); err != nil {
			return nil, err
		}
		if state.CouponID == nil {
			return nil, fmt.Errorf("%w: %s: %s", provider.ErrCouponInvalid, coupon, cmp.Or(outcome.Error, "not accepted"))
		}
	}
	quote, err := p.quoteOf(state.Quoted)
	if err != nil {
		return nil, err
	}
	// Account credit is never spent automatically.
	form := &deployForm{component: component, quote: quote, updates: map[string]any{
		"tos": true, "useCredits": false, "checkoutValues.virtfusion_hostname": hostnameFor(spec.Hostname),
	}}
	osName := "default"
	if want := strings.TrimSpace(spec.OS); want != "" {
		value, ok := pickOS(component.Doc, want)
		if !ok {
			return nil, fmt.Errorf("%w: OS %q not offered", provider.ErrOrderRejected, want)
		}
		form.updates["checkoutValues.virtfusion_os"] = value
		osName = want
	}
	form.summary = fmt.Sprintf("%s %s os=%s", state.Size, state.Term, osName)
	return form, nil
}

func (p *Provider) quoteOf(quoted string) (domain.Quote, error) {
	parts := strings.Split(quoted, "|")
	if len(parts) == 3 {
		before, ok1 := htmlutil.ParseMoney(parts[1]+" "+parts[0], p.currency)
		after, ok2 := htmlutil.ParseMoney(parts[2]+" "+parts[0], p.currency)
		if ok1 && ok2 {
			return domain.Quote{Subtotal: before, Total: after, Discount: domain.Money{Cents: before.Cents - after.Cents, Currency: before.Currency}, CouponValid: true}, nil
		}
	}
	return domain.Quote{}, fmt.Errorf("unexpected price on the deploy page: %q", quoted)
}

// pickOS matches a template id, "Debian" (its default version) or "Debian 13". Versions are only rendered for the
// family that is selected by default.
func pickOS(doc *goquery.Document, want string) (string, bool) {
	compact := func(text string) string {
		return strings.ToLower(strings.NewReplacer(" ", "", "-", "", "linux", "", "Linux", "").Replace(text))
	}
	target, family, found := compact(want), "", ""
	doc.Find(`[wire\:click]`).EachWithBreak(func(_ int, node *goquery.Selection) bool {
		match := osPattern.FindStringSubmatch(node.AttrOr("wire:click", ""))
		if match == nil {
			return true
		}
		label := htmlutil.CleanText(node.Text())
		if strings.HasPrefix(node.AttrOr("wire:key", ""), "os-group-") {
			if node.AttrOr("aria-checked", "") == "true" {
				family = label
			}
		} else {
			version, _, _ := strings.Cut(label, " ")
			label = family + " " + version
		}
		if match[1] == want || compact(label) == target {
			found = match[1]
			return false
		}
		return true
	})
	return found, found != ""
}

// hostnameFor: the site requires a hostname; it becomes the label of the server.
func hostnameFor(want string) string {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(want)), ".")
	if name = strings.Trim(hostnameJunk.ReplaceAllString(name, "-"), "-"); name != "" {
		return name
	}
	return "vps-" + strings.ToLower(rand.Text()[:6])
}

// Quote implements provider.Orderer.
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	form, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.Quote{}, err
	}
	return form.quote, nil
}

// PlaceOrder implements provider.Orderer; a dry run stops before deploy().
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	if spec.Qty > 1 {
		return domain.OrderResult{}, fmt.Errorf("%w: the deploy page orders one server at a time", provider.ErrOrderRejected)
	}
	form, err := p.prepare(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	if spec.DryRun {
		return domain.OrderResult{Total: form.quote.Total, Message: "dry run: stopped before submit; " + form.summary}, nil
	}
	outcome, err := form.component.Call(ctx, form.updates, "deploy")
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("deploy: %w", err)
	}
	match := invoicePattern.FindStringSubmatch(outcome.Redirect)
	if match == nil {
		message := cmp.Or(outcome.Error, "no invoice; redirect "+cmp.Or(outcome.Redirect, "none"))
		if soldOutText.MatchString(message) {
			return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOutOfStock, message)
		}
		return domain.OrderResult{}, fmt.Errorf("%w: %s", provider.ErrOrderRejected, message)
	}
	return domain.OrderResult{
		InvoiceID: match[1],
		PayURL:    p.baseURL + "/invoices/" + match[1] + "?pay=1",
		Total:     form.quote.Total,
		Message:   "order placed; pay within 10 minutes or the site cancels it: " + form.summary,
	}, nil
}
