package akile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// apiClient answers by the path of the request.
type apiClient struct {
	replies map[string]string
	reqs    []*fetch.Request
}

func (c *apiClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	path, _, _ := strings.Cut(strings.TrimPrefix(req.URL, "https://api.akile.ai"), "?")
	body, ok := c.replies[path]
	if !ok {
		return &fetch.Response{StatusCode: 404, URL: req.URL}, nil
	}
	return &fetch.Response{StatusCode: 200, Body: []byte(body), URL: req.URL}, nil
}

func orderEnv(t *testing.T) (*Provider, provider.Env, *apiClient) {
	t.Helper()
	store, err := os.ReadFile("../../../testdata/akile/store_v3.json")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "akile", Kind: Kind})
	if err != nil {
		t.Fatal(err)
	}
	session, err := fetch.NewSession("https://akile.ai", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	client := &apiClient{replies: map[string]string{
		storePath:                         string(store),
		"/api/v1/user/login":              `{"status_code":0,"data":{"token":"jwt"}}`,
		"/api/v1/user/info":               `{"status_code":0,"data":{"username":"u","email":"me@example.com","money":1250}}`,
		"/api/v1/store/makeOrder":         `{"status_code":0,"data":{"id":77,"order_no":"2026A","order_price":2499}}`,
		"/api/v1/order/GetOrderByOrderNo": `{"status_code":0,"data":{"id":77,"order_status":"1"}}`,
		"/api/v1/order/cancel":            `{"status_code":0}`,
	}}
	return inst.(*Provider), provider.Env{Client: client, Session: session}, client
}

func TestLoginOrderCancel(t *testing.T) {
	ctx := context.Background()
	p, env, client := orderEnv(t)
	info, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "pw"})
	if err != nil || info.Identity != "me@example.com" || info.Balance.Cents != 1250 {
		t.Fatalf("login: %+v %v", info, err)
	}
	result, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "821", OS: "ubuntu-22.04"})
	if err != nil || result.InvoiceID != "2026A" || result.Total.Cents != 2499 || result.PayURL != "https://akile.ai/console/finance/order/2026A" {
		t.Fatalf("order: %+v %v", result, err)
	}
	sent := client.reqs[len(client.reqs)-1]
	var body struct {
		PlanID int          `json:"order_plan_id"`
		Data   []orderField `json:"order_data"`
	}
	if err := json.Unmarshal(sent.JSON, &body); err != nil || sent.Header.Get("Authorization") != "jwt" {
		t.Fatalf("request: %v %v", err, sent.Header)
	}
	fields := map[string]string{}
	for _, field := range body.Data {
		fields[field.Key] = field.Value
	}
	if body.PlanID != 821 || fields["system_name"] != "Ubuntu 22" || fields["node_name"] != "JPIIJ" || !strings.Contains(fields["plan_info"], `"JPIIJ-Standard"`) {
		t.Fatalf("body: %d %v", body.PlanID, fields)
	}
	if err := p.CancelOrder(ctx, env, result); err != nil {
		t.Fatal(err)
	}
}

func TestOrderErrors(t *testing.T) {
	ctx := context.Background()
	p, env, client := orderEnv(t)
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "821"}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("no token: %v", err)
	}
	client.replies["/api/v1/user/login"] = `{"status_code":1,"status_msg":"密码错误"}`
	if _, err := p.Login(ctx, env, domain.Credentials{}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("bad password: %v", err)
	}
	client.replies["/api/v1/user/login"] = `{"status_code":0,"data":{"token":"jwt"}}`
	if _, err := p.Login(ctx, env, domain.Credentials{}); err != nil {
		t.Fatal(err)
	}
	client.replies["/api/v1/store/makeOrder"] = `{"status_code":1,"status_msg":"套餐库存不足"}`
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "821"}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out: %v", err)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "821", Cycle: domain.CycleTriennially}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("cycle: %v", err)
	}
	client.replies["/api/v1/order/GetOrderByOrderNo"] = `{"status_code":0,"data":{"id":77,"order_status":"2"}}`
	if err := p.CancelOrder(ctx, env, domain.OrderResult{InvoiceID: "2026A"}); err == nil {
		t.Fatal("a paid order must not be cancelled")
	}
}
