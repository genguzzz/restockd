package akile

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// Account API (all JSON, "status_code" 0 = success, no captcha seen):
//
//   - POST /api/v1/user/login {email, password, token} returns a JWT; later requests carry it bare in Authorization.
//     The JWT is kept in the session as the cookie "akile-token" (the front end keeps it in localStorage).
//   - POST /api/v1/store/makeOrder creates an unpaid order in one request: order_plan_id, order_type "1" and
//     order_data (cycle, OS template, and the plan echoed back as plan_info).
//   - POST /api/v1/order/cancel {order_id: <numeric id>} closes an unpaid order.
var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Orderer        = (*Provider)(nil)
	_ provider.Canceler       = (*Provider)(nil)
)

const (
	tokenCookie = "akile-token"
	defaultOS   = "Debian 12"
	// passwordAfterOpen is what the shop page submits: the root password is shown once the server is running.
	passwordAfterOpen = "开通后服务器管理页面查看"
	orderOpen         = "1"
)

// osTemplates is hard-coded in the shop's front end.
var osTemplates = []domain.Choice{
	{Value: "063c07af-b200-40c0-839c-21864474saw", Label: "Debian 11"},
	{Value: "063c07af-b200-40c0-839c-1864474saw", Label: "Debian 12"},
	{Value: "063c07af-b200-40c0-839c-164474saw", Label: "Debian 13"},
	{Value: "063c07af-b200-40c0-839c-2186474saw", Label: "Ubuntu 18"},
	{Value: "063c07af-b200-40c0-839c-218674saw", Label: "Ubuntu 20"},
	{Value: "063c07af-b200-40c0-83c-218674saw", Label: "Ubuntu 22"},
	{Value: "063c07af-b20-40c0-839c-21864474saw", Label: "RockyLinux 8"},
	{Value: "063c0af-b20-40c0-839c-21864474saw", Label: "RockyLinux 9"},
}

var (
	soldOutText     = regexp.MustCompile(`库存不足|售罄|缺货|无货|(?i)out of stock|sold out`)
	authText        = regexp.MustCompile(`登录|登陆|(?i)token|unauthori[sz]ed`)
	badPasswordText = regexp.MustCompile(`密码错误|账号|用户不存在|(?i)password`)
)

type apiReply struct {
	StatusCode int             `json:"status_code"`
	StatusMsg  string          `json:"status_msg"`
	Data       json.RawMessage `json:"data"`
}

// call sends one JSON request; a non-zero status_code is returned as *apiError.
func (p *Provider) call(ctx context.Context, env provider.Env, method, path, token string, body, out any) error {
	req := &fetch.Request{Method: method, URL: p.apiURL + path, Header: http.Header{
		"Accept": {"application/json, text/plain, */*"}, "Origin": {p.baseURL}, "Referer": {p.baseURL + "/"},
	}}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = payload
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return provider.ErrSessionExpired
	}
	if resp.StatusCode != http.StatusOK {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: req.URL}
	}
	var reply apiReply
	if err := json.Unmarshal(resp.Body, &reply); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if reply.StatusCode != 0 {
		return &apiError{message: reply.StatusMsg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(reply.Data, out)
}

type apiError struct{ message string }

func (e *apiError) Error() string { return cmp.Or(e.message, "request refused without a message") }

func sessionToken(env provider.Env) string {
	if env.Session == nil {
		return ""
	}
	return env.Session.Cookie(tokenCookie)
}

// Login implements provider.Authenticator. The site matches the login by email, not by user name.
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	var data struct {
		Token string `json:"token"`
	}
	err := p.call(ctx, env, http.MethodPost, "/api/v1/user/login", "", map[string]string{"email": creds.Username, "password": creds.Password, "token": ""}, &data)
	var refused *apiError
	if errors.As(err, &refused) {
		if badPasswordText.MatchString(refused.message) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, refused.message)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if data.Token == "" {
		return provider.SessionInfo{}, errors.New("login: no token in the reply")
	}
	env.Session.SetCookies([]*http.Cookie{{Name: tokenCookie, Value: data.Token, Path: "/", Secure: true, Expires: time.Now().Add(365 * 24 * time.Hour)}})
	return p.CheckSession(ctx, env)
}

// CheckSession implements provider.SessionChecker.
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	token := sessionToken(env)
	if token == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	var user struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Money    int64  `json:"money"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/api/v1/user/info", token, nil, &user); err != nil {
		var refused *apiError
		if errors.As(err, &refused) && authText.MatchString(refused.message) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrSessionExpired, refused.message)
		}
		return provider.SessionInfo{}, err
	}
	balance := cny(user.Money)
	return provider.SessionInfo{Identity: cmp.Or(user.Email, user.Username), Balance: &balance}, nil
}

// storedPlan is what makeOrder needs about a plan; raw is the plan exactly as the store returned it.
type storedPlan struct {
	area, node string
	plan       plan
	raw        json.RawMessage
}

// rememberPlans keeps the plans of the last catalog so that an order does not have to fetch the store first.
func (p *Provider) rememberPlans(body []byte) error {
	var payload struct {
		Data struct {
			Areas []struct {
				Name  string `json:"area_name"`
				Nodes []struct {
					Name  string            `json:"group_name"`
					Plans []json.RawMessage `json:"plans"`
				} `json:"nodes"`
			} `json:"areas"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return err
	}
	plans := map[string]storedPlan{}
	for _, a := range payload.Data.Areas {
		for _, n := range a.Nodes {
			for _, raw := range n.Plans {
				item := storedPlan{area: a.Name, node: n.Name, raw: raw}
				if err := json.Unmarshal(raw, &item.plan); err != nil {
					return err
				}
				plans[strconv.Itoa(item.plan.ID)] = item
			}
		}
	}
	p.mu.Lock()
	p.plans = plans
	p.mu.Unlock()
	return nil
}

func (p *Provider) findPlan(ctx context.Context, env provider.Env, id string) (storedPlan, error) {
	for attempt := range 2 {
		p.mu.Lock()
		item, ok := p.plans[id]
		p.mu.Unlock()
		if ok {
			return item, nil
		}
		if attempt == 0 {
			if _, err := p.Catalog(ctx, env); err != nil {
				return storedPlan{}, err
			}
		}
	}
	return storedPlan{}, fmt.Errorf("%w: plan %s is no longer listed", provider.ErrOutOfStock, id)
}

func pickPrice(prices []priceData, want domain.BillingCycle) (priceData, domain.BillingCycle, error) {
	for _, item := range prices {
		if cycle, ok := cycleOf(item.Cycle); ok && (want == "" || cycle == want) {
			return item, cycle, nil
		}
	}
	return priceData{}, "", fmt.Errorf("%w: cycle %q not offered", provider.ErrOrderRejected, want)
}

func pickOS(want string) (domain.Choice, error) {
	want = strings.TrimSpace(want)
	compact := func(text string) string {
		return strings.ToLower(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(text))
	}
	target := compact(cmp.Or(want, defaultOS))
	for _, item := range osTemplates {
		if item.Value == want || compact(item.Label) == target {
			return item, nil
		}
	}
	// "ubuntu-22.04" for the template "Ubuntu 22".
	for _, item := range osTemplates {
		if strings.HasPrefix(target, compact(item.Label)) {
			return item, nil
		}
	}
	return domain.Choice{}, fmt.Errorf("%w: OS %q not offered", provider.ErrOrderRejected, want)
}

func quoteOf(price priceData, qty int) domain.Quote {
	total := cny(price.Price * int64(max(qty, 1)))
	return domain.Quote{Subtotal: total, Total: total, Discount: cny(0), CouponValid: true}
}

// Quote implements provider.Orderer.
func (p *Provider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	if coupon := strings.TrimSpace(spec.Coupon); coupon != "" {
		return domain.Quote{}, fmt.Errorf("%w: %s: Akile coupons belong to an account and cannot be typed in", provider.ErrCouponInvalid, coupon)
	}
	item, err := p.findPlan(ctx, env, spec.ProductID)
	if err != nil {
		return domain.Quote{}, err
	}
	price, _, err := pickPrice(item.plan.Prices, spec.Cycle)
	if err != nil {
		return domain.Quote{}, err
	}
	return quoteOf(price, spec.Qty), nil
}

type orderField struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// PlaceOrder implements provider.Orderer: one makeOrder request per server, no cart. A dry run stops before it.
func (p *Provider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	quote, err := p.Quote(ctx, env, spec)
	if err != nil {
		return domain.OrderResult{}, err
	}
	item, err := p.findPlan(ctx, env, spec.ProductID)
	if err != nil {
		return domain.OrderResult{}, err
	}
	price, cycle, err := pickPrice(item.plan.Prices, spec.Cycle)
	if err != nil {
		return domain.OrderResult{}, err
	}
	system, err := pickOS(spec.OS)
	if err != nil {
		return domain.OrderResult{}, err
	}
	summary := fmt.Sprintf("%s %s os=%s", item.plan.Name, cycle, system.Label)
	if spec.DryRun {
		// makeOrder has no preview, so a dry run proves the session, the plan and the options.
		if _, err := p.CheckSession(ctx, env); err != nil {
			return domain.OrderResult{}, err
		}
		return domain.OrderResult{Total: quote.Total, Message: "dry run: stopped before submit; " + summary}, nil
	}
	token := sessionToken(env)
	if token == "" {
		return domain.OrderResult{}, provider.ErrSessionExpired
	}
	body := map[string]any{
		"order_plan_id": item.plan.ID,
		"order_type":    "1",
		"order_data": []orderField{
			{"password", "系统密码", passwordAfterOpen},
			{"template_uuid", "系统模板", system.Value},
			{"cycle", "周期", strconv.Itoa(price.Cycle)},
			{"system_name", "系统名称", system.Label},
			{"area_name", "地区", item.area},
			{"node_name", "节点", item.node},
			{"plan_info", "套餐信息", string(item.raw)},
		},
	}
	var out domain.OrderResult
	for i := range max(spec.Qty, 1) {
		order, err := p.makeOrder(ctx, env, token, body)
		if err != nil {
			if i > 0 {
				err = fmt.Errorf("order %d/%d: %w", i+1, spec.Qty, err)
			}
			return out, err
		}
		if i == 0 {
			out.OrderID, out.InvoiceID = strconv.Itoa(order.ID), order.No
			out.PayURL = p.baseURL + "/console/finance/order/" + url.PathEscape(order.No)
		} else {
			out.OrderID += "," + strconv.Itoa(order.ID)
			out.InvoiceID += "," + order.No
		}
		out.Total.Cents += order.Price
		out.Total.Currency = "CNY"
	}
	out.Message = "order placed (unpaid): " + summary
	return out, nil
}

type createdOrder struct {
	ID    int    `json:"id"`
	No    string `json:"order_no"`
	Price int64  `json:"order_price"`
}

func (p *Provider) makeOrder(ctx context.Context, env provider.Env, token string, body any) (createdOrder, error) {
	var order createdOrder
	err := p.call(ctx, env, http.MethodPost, "/api/v1/store/makeOrder", token, body, &order)
	var refused *apiError
	switch {
	case errors.As(err, &refused) && soldOutText.MatchString(refused.message):
		return order, fmt.Errorf("%w: %s", provider.ErrOutOfStock, refused.message)
	case errors.As(err, &refused) && authText.MatchString(refused.message):
		return order, fmt.Errorf("%w: %s", provider.ErrSessionExpired, refused.message)
	case errors.As(err, &refused):
		return order, fmt.Errorf("%w: %s", provider.ErrOrderRejected, refused.message)
	case err != nil:
		return order, err
	case order.No == "":
		return order, fmt.Errorf("%w: accepted, but the reply has no order number; check the order list", provider.ErrOrderRejected)
	}
	return order, nil
}

// CancelOrder implements provider.Canceler.
func (p *Provider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	token := sessionToken(env)
	if token == "" {
		return provider.ErrSessionExpired
	}
	if result.InvoiceID == "" {
		return errors.New("cancel: the order has no order number")
	}
	for _, number := range strings.Split(result.InvoiceID, ",") {
		var order struct {
			ID     int    `json:"id"`
			Status string `json:"order_status"`
		}
		if err := p.call(ctx, env, http.MethodGet, "/api/v1/order/GetOrderByOrderNo?orderNo="+url.QueryEscape(number), token, nil, &order); err != nil {
			return fmt.Errorf("cancel %s: %w", number, err)
		}
		if order.Status != orderOpen {
			return fmt.Errorf("cancel %s: order is not unpaid (status %s)", number, order.Status)
		}
		if err := p.call(ctx, env, http.MethodPost, "/api/v1/order/cancel", token, map[string]int{"order_id": order.ID}, nil); err != nil {
			return fmt.Errorf("cancel %s: %w", number, err)
		}
	}
	return nil
}
