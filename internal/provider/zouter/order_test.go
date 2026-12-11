package zouter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/idcsmart"
	"github.com/genguzzz/restockd/internal/solver"
)

type stubSolver struct {
	mu         sync.Mutex
	challenges []solver.Challenge
}

func (s *stubSolver) Name() string              { return "stub" }
func (s *stubSolver) Supports(solver.Kind) bool { return true }
func (s *stubSolver) Solve(_ context.Context, ch solver.Challenge) (solver.Solution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.challenges = append(s.challenges, ch)
	return solver.Solution{Token: "ts-token"}, nil
}

// consoleSite 模拟 /api/console/v1 的登录与下单接口（样本取自 console.zouter.io 商品 24）。
type consoleSite struct {
	t        *testing.T
	mu       sync.Mutex
	bodies   map[string]map[string]any
	settled  bool
	badLogin bool
}

func raw(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "zouter", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *consoleSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, apiPrefix)
	var body map[string]any
	if data, _ := io.ReadAll(r.Body); len(data) > 0 {
		_ = json.Unmarshal(data, &body)
	}
	f.mu.Lock()
	f.bodies[path] = body
	f.mu.Unlock()
	authed := r.Header.Get("Authorization") == "Bearer jwt-1"
	w.Header().Set("Content-Type", "application/json")
	write := func(s string) { _, _ = io.WriteString(w, s) }
	switch path {
	case "/common":
		write(`{"status":200,"msg":"ok","data":{"captcha_client_login":"1","currency_code":"CNY"}}`)
	case "/captcha":
		_, _ = w.Write(raw(f.t, "captcha-turnstile.json"))
	case "/login":
		if f.badLogin {
			write(`{"status":400,"msg":"账号或密码错误"}`)
			return
		}
		write(`{"status":200,"msg":"登录成功","data":{"jwt":"jwt-1"}}`)
	case "/account":
		if !authed {
			w.WriteHeader(http.StatusUnauthorized)
			write(`{"status":401,"msg":"请登录"}`)
			return
		}
		write(`{"status":200,"msg":"ok","data":{"account":{"id":6210634,"username":"zouter01","email":"zouter01@example.org","credit":"12.50"}}}`)
	case "/product/24/mf_cloud/order_page":
		_, _ = w.Write(raw(f.t, "order_page-24.json"))
	case "/product/24/mf_cloud/line/19":
		_, _ = w.Write(raw(f.t, "line-19.json"))
	case "/product/24/mf_cloud/image":
		_, _ = w.Write(raw(f.t, "image-24.json"))
	case "/product/24/mf_cloud/duration":
		write(`{"status":200,"msg":"ok","data":[{"id":81,"name":"月","price":"19.98","num":1,"unit":"month"},{"id":82,"name":"年","price":"199.80","num":12,"unit":"month"}]}`)
	case "/product/24/config_option":
		_, _ = w.Write(raw(f.t, "config_option-24.json"))
	case "/product/settle":
		if !authed {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.settled = true
		write(`{"status":200,"msg":"ok","data":{"order_id":9876}}`)
	default:
		http.NotFound(w, r)
	}
}

func newConsole(t *testing.T) (*Provider, provider.Env, *consoleSite, *stubSolver) {
	t.Helper()
	fake := &consoleSite{t: t, bodies: map[string]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "zouter", Name: "Zouter", Kind: Kind, BaseURL: server.URL}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := fetch.NewSession(server.URL, nil, "")
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	slv := &stubSolver{}
	return instance.(*Provider), provider.Env{Site: site, Client: client, Session: session, Solver: slv}, fake, slv
}

func TestLoginWithTurnstile(t *testing.T) {
	p, env, fake, slv := newConsole(t)
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "zouter01@example.org", Password: "Secret!99"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "zouter01@example.org" || info.Balance == nil || info.Balance.Cents != 1250 || info.Balance.Currency != "CNY" {
		t.Fatalf("info = %+v balance %v", info, info.Balance)
	}
	if len(slv.challenges) != 1 || slv.challenges[0].Kind != solver.KindTurnstile || slv.challenges[0].SiteKey != "0x4AAAAAAB-8Bz7x4JmXAtip" {
		t.Fatalf("challenges = %+v", slv.challenges)
	}
	login := fake.bodies["/login"]
	enc, _ := idcsmart.EncryptPassword("Secret!99")
	if login["password"] != enc || login["token"] != "ts-token" || !strings.HasPrefix(login["captcha"].(string), "@") {
		t.Fatalf("login body = %v", login)
	}
	if sessionJWT(env.Session) != "jwt-1" {
		t.Fatal("jwt not stored in session")
	}

	fake.badLogin = true
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "x", Password: "y"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("bad login err = %v", err)
	}
}

func TestPlaceOrderDryRunAndSettle(t *testing.T) {
	p, env, fake, _ := newConsole(t)
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "24", DryRun: true}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("no session err = %v", err)
	}
	saveSessionJWT(env.Session, "jwt-1")

	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "24", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if fake.settled || result.OrderID != "" || result.Total.Cents != 1998 || result.Total.Currency != "CNY" || !strings.Contains(result.Message, "dry run") {
		t.Fatalf("dry run result = %+v settled=%v", result, fake.settled)
	}
	cfg := fake.bodies["/product/24/config_option"]["config_options"].(map[string]any)
	want := map[string]any{"cpu": 1.0, "memory": 1.0, "data_center_id": 19.0, "line_id": 19.0, "flow": 4096.0, "bw": 2500.0, "duration_id": 81.0, "image_id": 1098.0, "peak_defence": "100"}
	for key, value := range want {
		if cfg[key] != value {
			t.Fatalf("config %s = %v, want %v (config %v)", key, cfg[key], value, cfg)
		}
	}
	if disk := cfg["system_disk"].(map[string]any); disk["size"] != 30.0 || disk["disk_type"] != "SSD" {
		t.Fatalf("system_disk = %v", disk)
	}

	result, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "24", Cycle: domain.CycleAnnually, Options: map[string]string{"cpu": "2"}})
	if err != nil {
		t.Fatal(err)
	}
	if !fake.settled || result.OrderID != "9876" || !strings.HasSuffix(result.PayURL, "/orders/order/pay?id=9876") {
		t.Fatalf("order result = %+v", result)
	}
	settle := fake.bodies["/product/settle"]
	cfg = settle["config_options"].(map[string]any)
	custom := settle["customfield"].(map[string]any)
	if cfg["duration_id"] != 82.0 || cfg["cpu"] != 2.0 || settle["product_id"] != 24.0 || custom["scene"] != "new" || custom["billing_cycle_time"] != 2678400.0 {
		t.Fatalf("settle body = %v", settle)
	}

	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "24", Cycle: domain.CycleQuarterly}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("unsupported cycle err = %v", err)
	}
}
