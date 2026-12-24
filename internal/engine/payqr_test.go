package engine

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/store"
)

type qrFakeProvider struct{}

var qrFakeState struct {
	mu           sync.Mutex
	qrs          []domain.PayQR
	invoiceID    string
	err          error
	lastReq      provider.PayQRRequest
	onResolve    func()
	placeInvoice string
	paid         bool
}

func init() {
	provider.Register(provider.Meta{
		Kind: "fake_qr",
		Name: "FakeQR",
		Caps: provider.Capabilities{Catalog: true, Order: true, Cancel: true, PayQR: true},
	}, func(site domain.Site) (provider.Provider, error) {
		return qrFakeProvider{}, nil
	})
}

func (qrFakeProvider) Meta() provider.Meta {
	return provider.Meta{Kind: "fake_qr", Name: "FakeQR", Caps: provider.Capabilities{Catalog: true, Order: true, Cancel: true, PayQR: true}}
}

func (qrFakeProvider) Catalog(ctx context.Context, env provider.Env) (domain.Catalog, error) {
	return domain.Catalog{Products: []domain.Product{product("p1", domain.StockIn, 1190)}}, nil
}

func (qrFakeProvider) Quote(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.Quote, error) {
	return domain.Quote{Total: domain.Money{Cents: 1190, Currency: "USD"}}, nil
}

func (qrFakeProvider) PlaceOrder(ctx context.Context, env provider.Env, spec domain.OrderSpec) (domain.OrderResult, error) {
	qrFakeState.mu.Lock()
	inv, paid := qrFakeState.placeInvoice, qrFakeState.paid
	qrFakeState.mu.Unlock()
	if inv == "" {
		inv = "inv-200"
	}
	return domain.OrderResult{
		OrderID:   "ord-100",
		InvoiceID: inv,
		PayURL:    "https://fakeqr.test/viewinvoice.php?id=" + inv,
		Total:     domain.Money{Cents: 1190, Currency: "USD"},
		Paid:      paid,
	}, nil
}

func (qrFakeProvider) CancelOrder(ctx context.Context, env provider.Env, result domain.OrderResult) error {
	return nil
}

func (qrFakeProvider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	qrFakeState.mu.Lock()
	qrFakeState.lastReq = req
	hook := qrFakeState.onResolve
	qrFakeState.mu.Unlock()
	if hook != nil {
		hook()
	}
	qrFakeState.mu.Lock()
	defer qrFakeState.mu.Unlock()
	if qrFakeState.err != nil {
		return provider.PayQRResolution{}, qrFakeState.err
	}
	return provider.PayQRResolution{
		QRs:       append([]domain.PayQR(nil), qrFakeState.qrs...),
		InvoiceID: qrFakeState.invoiceID,
	}, nil
}

type qrCaptureNotifier struct {
	mu   sync.Mutex
	msgs []notify.Message
	ch   chan notify.Message
}

func (c *qrCaptureNotifier) Name() string { return "capture" }
func (c *qrCaptureNotifier) Send(ctx context.Context, msg notify.Message) error {
	if msg.Event != string(domain.EventOrder) {
		return nil // 后台轮询也可能发补货等通知，这里只看订单
	}
	c.mu.Lock()
	c.msgs = append(c.msgs, msg)
	c.mu.Unlock()
	select {
	case c.ch <- msg:
	default:
	}
	return nil
}

func TestOrderEnrichPayQRAndNotifyPNG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng, err := New(Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()

	capNotif := &qrCaptureNotifier{ch: make(chan notify.Message, 8)}
	eng.Hub().SetNotifiers([]notify.Notifier{capNotif}, nil)

	site, err := eng.SaveSite(ctx, domain.Site{ID: "fqr", Kind: "fake_qr", Name: "FakeQR", BaseURL: "https://fakeqr.test", Enabled: true, Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	account, err := eng.SaveAccount(ctx, AccountInput{SiteID: site.ID, Label: "main", Cookies: []*http.Cookie{{Name: "sid", Value: "ok"}}})
	if err != nil {
		t.Fatal(err)
	}
	watch, err := eng.SaveWatch(ctx, domain.Watch{SiteID: site.ID, ProductID: "p1", AccountID: account.ID, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 原生支付宝二维码提取成功 + 自动回写缺失的 InvoiceID → 落库并带 PNG 推送通知
	qrFakeState.mu.Lock()
	qrFakeState.err = nil
	qrFakeState.onResolve = nil
	qrFakeState.placeInvoice = ""
	qrFakeState.invoiceID = "inv-backfill-99"
	qrFakeState.qrs = []domain.PayQR{{
		Kind:    domain.PayQRAlipay,
		Label:   "支付宝扫码",
		Gateway: "antom_alipay_cn",
		Content: "https://qr.alipay.com/bax_engine_test",
		Native:  true,
		Note:    "扫码直付",
	}}
	qrFakeState.mu.Unlock()

	placed, err := eng.OrderWatch(ctx, watch.ID, false, true)
	if err != nil || placed.Status != domain.OrderPlaced {
		t.Fatalf("order failed: %v %+v", err, placed)
	}
	select {
	case msg := <-capNotif.ch:
		if len(msg.QRs) != 1 || len(msg.QRs[0].PNG) == 0 || msg.QRs[0].Kind != domain.PayQRAlipay {
			t.Fatalf("expected notification with PNG QR, got %+v", msg.QRs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for notification")
	}
	// 提码在后台进行：通知发出时已写库。
	if placed, err = st.GetOrder(ctx, placed.ID); err != nil {
		t.Fatal(err)
	}
	if len(placed.Result.PayQRs) != 1 || placed.Result.PayQRs[0].Kind != domain.PayQRAlipay || !placed.Result.PayQRs[0].Native {
		t.Fatalf("expected native alipay qr on order, got %+v", placed.Result.PayQRs)
	}

	// 2. RefreshOrderPayQRs 按指定微信网关切换刷新；空结果时不覆盖已有原生码
	qrFakeState.mu.Lock()
	qrFakeState.qrs = []domain.PayQR{{
		Kind:    domain.PayQRWechat,
		Label:   "微信扫码",
		Gateway: "qianjimiao.wechat",
		Content: "weixin://wxpay/bizpayurl?pr=wxRefresh",
		Native:  true,
	}}
	qrFakeState.mu.Unlock()

	refreshed, err := eng.RefreshOrderPayQRs(ctx, placed.ID, "qianjimiao.wechat")
	if err != nil {
		t.Fatalf("RefreshOrderPayQRs failed: %v", err)
	}
	if len(refreshed.Result.PayQRs) != 1 || refreshed.Result.PayQRs[0].Kind != domain.PayQRWechat {
		t.Fatalf("expected wechat qr after refresh, got %+v", refreshed.Result.PayQRs)
	}
	qrFakeState.mu.Lock()
	lastGW := qrFakeState.lastReq.Gateway
	qrFakeState.qrs = nil
	qrFakeState.mu.Unlock()
	if lastGW != "qianjimiao.wechat" {
		t.Fatalf("expected gateway qianjimiao.wechat passed to resolver, got %q", lastGW)
	}
	kept, err := eng.RefreshOrderPayQRs(ctx, placed.ID, "")
	if err != nil || len(kept.Result.PayQRs) != 1 || kept.Result.PayQRs[0].Kind != domain.PayQRWechat {
		t.Fatalf("empty refresh must preserve existing native QR, got %v %+v", err, kept.Result.PayQRs)
	}

	// 3. 提码失败时绝不影响锁单成功，自动回落 PayURL 兜底二维码并照常通知
	qrFakeState.mu.Lock()
	qrFakeState.err = errors.New("cashier timeout")
	qrFakeState.qrs = nil
	qrFakeState.mu.Unlock()

	placed2, err := eng.OrderWatch(ctx, watch.ID, false, true)
	if err != nil || placed2.Status != domain.OrderPlaced {
		t.Fatalf("qr failure must not fail order: %v %+v", err, placed2)
	}
	if len(placed2.Result.PayQRs) != 1 || placed2.Result.PayQRs[0].Kind != domain.PayQRInvoice || placed2.Result.PayQRs[0].Content != placed2.Result.PayURL {
		t.Fatalf("expected fallback invoice qr, got %+v", placed2.Result.PayQRs)
	}
	select {
	case msg := <-capNotif.ch:
		if len(msg.QRs) != 1 || len(msg.QRs[0].PNG) == 0 || msg.QRs[0].Kind != domain.PayQRInvoice {
			t.Fatalf("expected fallback PNG QR in notification, got %+v", msg.QRs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fallback notification")
	}

	// 4. 竞态回归：提码期间订单被 CancelOrder 取消后，enrichOrderPayQRs 绝不复活为 placed
	resolveEntered := make(chan struct{})
	releaseResolve := make(chan struct{})
	qrFakeState.mu.Lock()
	qrFakeState.err = nil
	qrFakeState.qrs = []domain.PayQR{{Kind: domain.PayQRAlipay, Label: "支付宝扫码", Content: "https://qr.alipay.com/bax_late", Native: true}}
	qrFakeState.onResolve = func() {
		close(resolveEntered)
		<-releaseResolve
	}
	qrFakeState.mu.Unlock()

	var placed3 domain.Order
	var order3Err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		placed3, order3Err = eng.OrderWatch(ctx, watch.ID, false, true)
	}()

	<-resolveEntered
	orders, _ := st.ListOrders(ctx, 10)
	latestID := ""
	for _, order := range orders { // 同一毫秒内的订单顺序不定，按 ID 排除前两单
		if order.ID != placed.ID && order.ID != placed2.ID {
			latestID = order.ID
		}
	}
	if _, err := eng.CancelOrder(ctx, latestID); err != nil {
		t.Fatalf("concurrent CancelOrder failed: %v", err)
	}
	close(releaseResolve)
	<-done
	eng.payQRWG.Wait()
	if order3Err != nil {
		t.Fatalf("OrderWatch err: %v", order3Err)
	}
	stored, err := st.GetOrder(ctx, latestID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.OrderCancelled || stored.CancelledAt.IsZero() {
		t.Fatalf("late enrichOrderPayQRs must not resurrect cancelled order: %+v (returned=%+v)", stored, placed3)
	}
	qrFakeState.mu.Lock()
	qrFakeState.onResolve = nil
	qrFakeState.mu.Unlock()

	// 5. 余额已付清的订单：不提码、不附二维码，手动刷新被拒绝
	for len(capNotif.ch) > 0 {
		<-capNotif.ch
	}
	qrFakeState.mu.Lock()
	qrFakeState.paid = true
	qrFakeState.lastReq = provider.PayQRRequest{}
	qrFakeState.mu.Unlock()
	defer func() { qrFakeState.paid = false }()
	paid, err := eng.OrderWatch(ctx, watch.ID, false, true)
	if err != nil || paid.Status != domain.OrderPlaced || len(paid.Result.PayQRs) != 0 || qrFakeState.lastReq.Result.InvoiceID != "" {
		t.Fatalf("paid order must not get payment qrs: %v %+v", err, paid.Result)
	}
	select {
	case msg := <-capNotif.ch:
		if len(msg.QRs) != 0 || !strings.Contains(msg.Body, "账单已付清") {
			t.Fatalf("unexpected paid notice: %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for paid notification")
	}
	if _, err := eng.RefreshOrderPayQRs(ctx, paid.ID, ""); err == nil {
		t.Fatal("refreshing a paid order must fail")
	}
}

type qrFixture struct {
	eng     *Engine
	st      *store.Store
	dbPath  string
	site    domain.Site
	watch   domain.Watch
	notices chan notify.Message
}

func newQRFixture(t *testing.T) qrFixture {
	t.Helper()
	ctx := context.Background()
	f := qrFixture{dbPath: filepath.Join(t.TempDir(), "test.db"), notices: make(chan notify.Message, 8)}
	var err error
	if f.st, err = store.Open(f.dbPath); err != nil {
		t.Fatal(err)
	}
	if f.eng, err = New(Options{Store: f.st}); err != nil {
		t.Fatal(err)
	}
	if err := f.eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.eng.Stop(); f.st.Close() })
	f.eng.Hub().SetNotifiers([]notify.Notifier{&qrCaptureNotifier{ch: f.notices}}, nil)
	if f.site, err = f.eng.SaveSite(ctx, domain.Site{ID: "fqr", Kind: "fake_qr", Name: "FakeQR", BaseURL: "https://fakeqr.test", Enabled: true, Config: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	account, err := f.eng.SaveAccount(ctx, AccountInput{SiteID: f.site.ID, Label: "main", Cookies: []*http.Cookie{{Name: "sid", Value: "ok"}}})
	if err != nil {
		t.Fatal(err)
	}
	if f.watch, err = f.eng.SaveWatch(ctx, domain.Watch{SiteID: f.site.ID, ProductID: "p1", AccountID: account.ID, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	setFakeQR(nil, nil, nil)
	t.Cleanup(func() { setFakeQR(nil, nil, nil) })
	return f
}

func setFakeQR(qrs []domain.PayQR, err error, hook func()) {
	qrFakeState.mu.Lock()
	defer qrFakeState.mu.Unlock()
	qrFakeState.qrs, qrFakeState.err, qrFakeState.onResolve = qrs, err, hook
	qrFakeState.invoiceID, qrFakeState.placeInvoice, qrFakeState.paid = "", "", false
}

func (f qrFixture) place(t *testing.T) domain.Order {
	t.Helper()
	order, err := f.eng.OrderWatch(context.Background(), f.watch.ID, false, true)
	if err != nil || order.Status != domain.OrderPlaced {
		t.Fatalf("place: %v %+v", err, order)
	}
	// 提码在后台进行：等它写完库再返回库里的订单。
	f.eng.payQRWG.Wait()
	if order, err = f.st.GetOrder(context.Background(), order.ID); err != nil {
		t.Fatal(err)
	}
	return order
}

func (f qrFixture) notice(t *testing.T) notify.Message {
	t.Helper()
	select {
	case msg := <-f.notices:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("no notification")
		return notify.Message{}
	}
}

// 锁单后第一次保存失败时库里还是 pending：不能当成用户取消而漏掉付款通知。
func TestPayQRNotifiesWhenFirstSaveFailed(t *testing.T) {
	f := newQRFixture(t)
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)") // 引擎同时也在写库
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER block_placed BEFORE UPDATE ON orders WHEN json_extract(NEW.data,'$.status')='placed' BEGIN SELECT RAISE(ABORT,'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	setFakeQR([]domain.PayQR{{Kind: domain.PayQRAlipay, Content: "https://qr.alipay.com/bax1", Native: true}}, nil, func() {
		if _, err := db.Exec(`DROP TRIGGER block_placed`); err != nil {
			t.Errorf("drop trigger: %v", err)
		}
	})
	order := f.place(t)
	if msg := f.notice(t); len(msg.QRs) != 1 || msg.URL == "" {
		t.Fatalf("notice: %+v", msg)
	}
	if stored, err := f.st.GetOrder(context.Background(), order.ID); err != nil || stored.Status != domain.OrderPlaced || len(stored.Result.PayQRs) != 1 {
		t.Fatalf("order must be saved again: %v %+v", err, stored)
	}
}

func TestRefreshKeepsLiveNativeQR(t *testing.T) {
	f := newQRFixture(t)
	ctx := context.Background()
	expires := time.Now().Add(10 * time.Minute).UTC()
	native := domain.PayQR{Kind: domain.PayQRAlipay, Content: "https://qr.alipay.com/bax1", Native: true, FetchedAt: time.Now().UTC(), ExpiresAt: expires}
	setFakeQR([]domain.PayQR{native}, nil, nil)
	order := f.place(t)

	// 只取到账单页链接：保留原来的码。
	setFakeQR([]domain.PayQR{{Kind: domain.PayQRInvoice, Content: "https://fakeqr.test/i/1"}}, nil, nil)
	for _, gateway := range []string{"", "alipay"} {
		got, err := f.eng.RefreshOrderPayQRs(ctx, order.ID, gateway)
		if err != nil || len(got.Result.PayQRs) != 1 || got.Result.PayQRs[0].Content != native.Content {
			t.Fatalf("gateway %q: %v %+v", gateway, err, got.Result.PayQRs)
		}
	}
	// 还是同一张码：有效期不能往后延。
	again := native
	again.FetchedAt, again.ExpiresAt = time.Now().Add(time.Minute), expires.Add(time.Hour)
	setFakeQR([]domain.PayQR{again}, nil, nil)
	got, err := f.eng.RefreshOrderPayQRs(ctx, order.ID, "")
	if err != nil || !got.Result.PayQRs[0].ExpiresAt.Equal(expires) {
		t.Fatalf("same code must keep its expiry: %v %+v", err, got.Result.PayQRs)
	}
	// 站点上已付清：标为已付清，不再有二维码。
	setFakeQR(nil, provider.ErrInvoicePaid, nil)
	got, err = f.eng.RefreshOrderPayQRs(ctx, order.ID, "")
	if err != nil || !got.Result.Paid || len(got.Result.PayQRs) != 0 {
		t.Fatalf("paid: %v %+v", err, got.Result)
	}
}

func TestPaidInvoiceNoticeHasNoQR(t *testing.T) {
	f := newQRFixture(t)
	setFakeQR(nil, provider.ErrInvoicePaid, nil)
	order := f.place(t)
	if msg := f.notice(t); !order.Result.Paid || len(msg.QRs) != 0 || strings.Contains(msg.Body, "请尽快支付") {
		t.Fatalf("paid=%v notice=%+v", order.Result.Paid, msg)
	}
}

// 自动提码期间用户手动切换了支付方式：以手动结果为准；手动刷新期间也能取消订单。
func TestManualRefreshWinsAndDoesNotBlockCancel(t *testing.T) {
	f := newQRFixture(t)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	setFakeQR([]domain.PayQR{{Kind: domain.PayQRAlipay, Content: "https://qr.alipay.com/auto", Native: true}}, nil, func() {
		close(entered)
		<-release
	})
	done := make(chan domain.Order, 1)
	go func() {
		order, _ := f.eng.OrderWatch(ctx, f.watch.ID, false, true)
		done <- order
	}()
	<-entered
	orders, err := f.st.ListOrders(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	manual := domain.PayQR{Kind: domain.PayQRCashier, Content: "https://cashier.example/wechat", FetchedAt: time.Now().UTC()}
	latest := orders[0]
	latest.Result.PayQRs = []domain.PayQR{manual}
	if err := f.st.SaveOrder(ctx, latest); err != nil {
		t.Fatal(err)
	}
	close(release)
	order := <-done
	f.eng.payQRWG.Wait()
	order, _ = f.st.GetOrder(ctx, order.ID)
	if len(order.Result.PayQRs) != 1 || order.Result.PayQRs[0].Content != manual.Content {
		t.Fatalf("manual result must win: %+v", order.Result.PayQRs)
	}

	setFakeQR(nil, nil, func() {
		if _, err := f.eng.CancelOrder(ctx, latest.ID); err != nil {
			t.Errorf("cancel while refreshing: %v", err)
		}
	})
	if _, err := f.eng.RefreshOrderPayQRs(ctx, latest.ID, ""); err == nil {
		t.Fatal("refresh of an order cancelled meanwhile must fail")
	}
	if stored, _ := f.st.GetOrder(ctx, latest.ID); stored.Status != domain.OrderCancelled {
		t.Fatalf("refresh resurrected a cancelled order: %s", stored.Status)
	}
}

func TestClosedInvoiceNoticeDoesNotAskForPayment(t *testing.T) {
	f := newQRFixture(t)
	setFakeQR(nil, provider.ErrInvoiceClosed, nil)
	f.place(t)
	if msg := f.notice(t); len(msg.QRs) != 0 || strings.Contains(msg.Body, "请尽快支付") || !strings.Contains(msg.Body, "请登录核对") {
		t.Fatalf("notice=%+v", msg)
	}
}

// 提码在后台：卡住时也不占着关注的锁单锁，cooldown 0 的关注可以接着锁下一单，通知等提码完再发。
func TestPayQRDoesNotHoldWatchLock(t *testing.T) {
	f := newQRFixture(t)
	entered, release := make(chan struct{}, 2), make(chan struct{})
	setFakeQR([]domain.PayQR{{Kind: domain.PayQRAlipay, Content: "https://qr.alipay.com/slow", Native: true}}, nil, func() {
		entered <- struct{}{}
		<-release
	})
	ctx := context.Background()
	first, err := f.eng.OrderWatch(ctx, f.watch.ID, false, true)
	if err != nil || first.Status != domain.OrderPlaced {
		t.Fatalf("first: %v %+v", err, first)
	}
	<-entered
	second, err := f.eng.OrderWatch(ctx, f.watch.ID, false, true)
	if err != nil || second.Status != domain.OrderPlaced {
		t.Fatalf("second order must not wait for the first one's QR: %v", err)
	}
	select {
	case msg := <-f.notices:
		t.Fatalf("notice sent before QR extraction finished: %+v", msg)
	default:
	}
	close(release)
	f.notice(t)
	f.notice(t)
	f.eng.payQRWG.Wait()
}

func TestOrderNoticeNamesAccount(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng, err := New(Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAccount(ctx, domain.Account{ID: "a1", SiteID: "s", Label: "main", Identity: "u+1@example.com"}); err != nil {
		t.Fatal(err)
	}
	msg := notify.Message{Body: "应付 3.00 USD"}
	eng.addAccountToNotice(ctx, "a1", &msg)
	if msg.Body != "账号 u+1@example.com\n应付 3.00 USD" || len(msg.Links) != 0 {
		t.Fatalf("unexpected notice without a template: %+v", msg)
	}
	accounts := AccountSettings{LinkTemplate: "https://desk.example.com/admin/m/{username}"}
	if got := accounts.accountLink("u+1@example.com"); got != "https://desk.example.com/admin/m/u+1@example.com" {
		t.Fatalf("unexpected link %q", got)
	}
	if err := (Settings{Accounts: accounts}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"javascript:{username}", "https://desk.example.com/"} {
		if err := (Settings{Accounts: AccountSettings{LinkTemplate: bad}}).Validate(); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
