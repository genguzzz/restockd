package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
	"github.com/genguzzz/restockd/internal/store"
)

// ---- providers ----

type providerDTO struct {
	provider.Meta
	DefaultIntervalSec int `json:"default_interval_sec"`
	// SuggestedIntervalSec 建议最短间隔（0 = 无建议），仅提示，不限制。
	SuggestedIntervalSec int `json:"suggested_interval_sec"`
}

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	metas := provider.List()
	out := make([]providerDTO, 0, len(metas))
	for _, meta := range metas {
		out = append(out, providerDTO{Meta: meta, DefaultIntervalSec: int(meta.DefaultInterval.Seconds()), SuggestedIntervalSec: int(meta.SuggestedInterval.Seconds())})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- sites ----

// siteDTO 计数不含隐藏商品，隐藏的单独计 hidden_count。
type siteDTO struct {
	domain.Site
	ProductCount int `json:"product_count"`
	InStockCount int `json:"in_stock_count"`
	HiddenCount  int `json:"hidden_count"`
}

func (s *Server) siteDTO(ctx context.Context, site domain.Site) siteDTO {
	counts, _ := s.store.CountProducts(ctx, site.ID, site.HiddenProducts)
	return siteDTO{Site: site, ProductCount: counts.Visible, InStockCount: counts.InStock, HiddenCount: counts.Hidden}
}

// handleHideProduct 隐藏（hidden=true）/ 取消隐藏商品，返回更新后的站点。
func (s *Server) handleHideProduct(hidden bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		site, err := s.engine.SetProductHidden(r.Context(), r.PathValue("id"), r.PathValue("product_id"), hidden)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.siteDTO(r.Context(), site))
	}
}

func (s *Server) handleListSites(w http.ResponseWriter, r *http.Request) {
	sites, err := s.store.ListSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]siteDTO, 0, len(sites))
	for _, site := range sites {
		out = append(out, s.siteDTO(r.Context(), site))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSaveSite(w http.ResponseWriter, r *http.Request) {
	var site domain.Site
	if !decode(w, r, &site) {
		return
	}
	if id := r.PathValue("id"); id != "" {
		site.ID = id
	}
	if site.Config == nil {
		site.Config = map[string]string{}
	}
	saved, err := s.engine.SaveSite(r.Context(), site)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.siteDTO(r.Context(), saved))
}

func (s *Server) handleDeleteSite(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.DeleteSite(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePollSite(w http.ResponseWriter, r *http.Request) {
	products, err := s.engine.PollNow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "products": products})
}

func (s *Server) handlePollProduct(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("id")
	productID := r.PathValue("product_id")
	result, err := s.engine.PollProduct(r.Context(), siteID, productID)
	if err != nil {
		writeErr(w, err)
		return
	}
	payload := map[string]any{"ok": true, "scope": result.Scope, "products": result.Products}
	if result.Product != nil {
		dto, err := s.buildProductDTO(r.Context(), *result.Product)
		if err != nil {
			writeErr(w, err)
			return
		}
		payload["product"] = dto
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) buildProductDTO(ctx context.Context, product domain.Product) (productDTO, error) {
	watches, err := s.store.ListWatches(ctx, product.SiteID)
	if err != nil {
		return productDTO{}, err
	}
	orders, err := s.store.LatestOrders(ctx, product.SiteID)
	if err != nil {
		return productDTO{}, err
	}
	histories, err := s.store.StockHistories(ctx, product.SiteID, time.Now())
	if err != nil {
		return productDTO{}, err
	}
	site, err := s.store.GetSite(ctx, product.SiteID)
	if err != nil {
		return productDTO{}, err
	}
	key := store.ProductKey{SiteID: product.SiteID, ProductID: product.ID}
	dto := productDTO{Product: normalizeProductForAPI(product), Hidden: site.Hidden(product.ID)}
	for _, watch := range watches {
		if watch.ProductID == product.ID {
			dto.Watched = true
			break
		}
	}
	markSince := time.Now().Add(-s.engine.Settings().Orders.MarkTTL())
	if state, ok := orders[key]; ok && !state.Last.CreatedAt.Before(markSince) {
		last := state.Last
		dto.LastOrder = &orderSummary{OrderID: last.ID, SiteID: last.SiteID, ProductName: last.ProductName, Status: last.Status, CreatedAt: last.CreatedAt, Total: &last.Result.Total, PayURL: last.Result.PayURL, PayQRs: last.Result.PayQRs, Paid: last.Result.Paid, InvoiceID: last.Result.InvoiceID, Error: last.Error}
	}
	if state, ok := orders[key]; ok && !state.LastPlacedAt.Before(markSince) {
		dto.LastPlacedAt = &state.LastPlacedAt
	}
	if history, ok := histories[key]; ok {
		dto.StockHistory = &history
	}
	return dto, nil
}

// ---- products ----

// normalizeProductForAPI 确保非空切片字段序列化为 [] 而非 null（避免前端空指针渲染崩溃）。
func normalizeProductForAPI(p domain.Product) domain.Product {
	if p.Prices == nil {
		p.Prices = []domain.Price{}
	}
	return p
}

type productDTO struct {
	domain.Product
	Watched bool `json:"watched"`
	// Hidden 只在 include_hidden=1 时可能为 true（默认不列出隐藏商品）。
	Hidden bool `json:"hidden,omitempty"`
	// LastOrder 该商品最近一单（任意状态，含试下单）；LastPlacedAt 最近成功锁单时间。都只给下单标记有效期内的。
	LastOrder    *orderSummary `json:"last_order,omitempty"`
	LastPlacedAt *time.Time    `json:"last_placed_at,omitempty"`
	// StockHistory 补货概况（当前 / 上一段在售期、近 30 天补货次数）；从未在售过为空。
	StockHistory *domain.StockHistory `json:"stock_history,omitempty"`
}

type orderSummary struct {
	OrderID     string             `json:"order_id,omitempty"`
	SiteID      string             `json:"site_id,omitempty"`
	ProductName string             `json:"product_name,omitempty"`
	Status      domain.OrderStatus `json:"status"`
	CreatedAt   time.Time          `json:"created_at"`
	Total       *domain.Money      `json:"total,omitempty"`
	PayURL      string             `json:"pay_url,omitempty"`
	PayQRs      []domain.PayQR     `json:"pay_qrs,omitempty"`
	Paid        bool               `json:"paid,omitempty"`
	InvoiceID   string             `json:"invoice_id,omitempty"`
	Error       string             `json:"error,omitempty"`
}

func (s *Server) handleListProducts(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("id")
	if siteID == "" {
		siteID = r.URL.Query().Get("site_id")
	}
	products, err := s.store.ListProducts(r.Context(), siteID)
	if err != nil {
		writeErr(w, err)
		return
	}
	watches, err := s.store.ListWatches(r.Context(), siteID)
	if err != nil {
		writeErr(w, err)
		return
	}
	orders, err := s.store.LatestOrders(r.Context(), siteID)
	if err != nil {
		writeErr(w, err)
		return
	}
	histories, err := s.store.StockHistories(r.Context(), siteID, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	sites, err := s.store.ListSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	watched, hidden := map[store.ProductKey]bool{}, map[store.ProductKey]bool{}
	disabled := map[string]bool{}
	for _, watch := range watches {
		watched[store.ProductKey{SiteID: watch.SiteID, ProductID: watch.ProductID}] = true
	}
	for _, site := range sites {
		disabled[site.ID] = !site.Enabled
		for _, id := range site.HiddenProducts {
			hidden[store.ProductKey{SiteID: site.ID, ProductID: id}] = true
		}
	}
	status := r.URL.Query().Get("status")
	region := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("region")))
	line := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("line")))
	category := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("category")))
	keyword := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	includeHidden := r.URL.Query().Get("include_hidden") == "1"
	// 下单标记有效期外的订单不再标到商品上（也不再触发防重复确认）。
	markSince := time.Now().Add(-s.engine.Settings().Orders.MarkTTL())
	out := make([]productDTO, 0, len(products))
	for _, product := range products {
		key := store.ProductKey{SiteID: product.SiteID, ProductID: product.ID}
		if hidden[key] && !includeHidden {
			continue
		}
		// 已停用站点的商品是过期快照：不按站点查询时不展示。
		if disabled[product.SiteID] && siteID == "" {
			continue
		}
		if status != "" && string(product.Stock.Status) != status {
			continue
		}
		if region != "" && strings.ToLower(product.Region) != region {
			continue
		}
		if line != "" && strings.ToLower(product.Line) != line {
			continue
		}
		if category != "" {
			catPath := strings.ToLower(strings.Join(product.Category, "/"))
			if catPath != category && !strings.HasPrefix(catPath, category+"/") {
				continue
			}
		}
		// 关键词也匹配商品 ID、分类、地区与线路（如 isp-att-xxs，名字里的 AT&T 搜 att 搜不到）。
		if keyword != "" {
			haystack := strings.ToLower(strings.Join([]string{product.ID, product.Name, product.Group, strings.Join(product.Category, " "), product.Region, product.Line, product.Specs.Location}, " "))
			if !strings.Contains(haystack, keyword) {
				continue
			}
		}
		dto := productDTO{Product: normalizeProductForAPI(product), Watched: watched[key], Hidden: hidden[key]}
		if state, ok := orders[key]; ok && !state.Last.CreatedAt.Before(markSince) {
			last := state.Last
			dto.LastOrder = &orderSummary{OrderID: last.ID, SiteID: last.SiteID, ProductName: last.ProductName, Status: last.Status, CreatedAt: last.CreatedAt, Total: &last.Result.Total, PayURL: last.Result.PayURL, PayQRs: last.Result.PayQRs, Paid: last.Result.Paid, InvoiceID: last.Result.InvoiceID, Error: last.Error}
		}
		if state, ok := orders[key]; ok && !state.LastPlacedAt.Before(markSince) {
			dto.LastPlacedAt = &state.LastPlacedAt
		}
		if history, ok := histories[key]; ok {
			dto.StockHistory = &history
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleStockHistory 商品的在售期列表（最新在前），?limit= 默认 100。
func (s *Server) handleStockHistory(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	windows, err := s.store.StockWindows(r.Context(), r.PathValue("id"), r.PathValue("product_id"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	if windows == nil {
		windows = []domain.StockWindow{}
	}
	writeJSON(w, http.StatusOK, windows)
}

// stockProductDTO 补货统计里商品的展示信息（商品可能已下架，此时只有 ID）。
type stockProductDTO struct {
	SiteID   string             `json:"site_id"`
	ID       string             `json:"id"`
	Name     string             `json:"name"`
	Group    string             `json:"group,omitempty"`
	Category []string           `json:"category,omitempty"`
	Region   string             `json:"region,omitempty"`
	Line     string             `json:"line,omitempty"`
	URL      string             `json:"url,omitempty"`
	Status   domain.StockStatus `json:"status"`
	Price    string             `json:"price,omitempty"`
}

// handleQueryStockWindows 补货统计：跨站点 / 商品查询在售期，附带涉及商品的展示信息。
// ?site_id=a,b&product_id=x,y&since=<unix ms>&until=<unix ms>&limit=
func (s *Server) handleQueryStockWindows(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	splitList := func(key string) []string {
		var out []string
		for _, value := range query[key] {
			for _, part := range strings.Split(value, ",") {
				if part = strings.TrimSpace(part); part != "" {
					out = append(out, part)
				}
			}
		}
		return out
	}
	unixMilli := func(key string) (time.Time, bool) {
		text := query.Get(key)
		if text == "" {
			return time.Time{}, true
		}
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil || value < 0 {
			return time.Time{}, false
		}
		return time.UnixMilli(value), true
	}
	since, ok1 := unixMilli("since")
	until, ok2 := unixMilli("until")
	if !ok1 || !ok2 {
		writeError(w, http.StatusBadRequest, "since / until must be unix milliseconds")
		return
	}
	filter := store.StockWindowFilter{SiteIDs: splitList("site_id"), ProductIDs: splitList("product_id"), Since: since, Until: until, Limit: queryInt(r, "limit", 0)}
	windows, truncated, err := s.store.QueryStockWindows(r.Context(), filter)
	if err != nil {
		writeErr(w, err)
		return
	}
	if windows == nil {
		windows = []domain.StockWindow{}
	}
	siteID := ""
	if len(filter.SiteIDs) == 1 {
		siteID = filter.SiteIDs[0]
	}
	products, err := s.store.ListProducts(r.Context(), siteID)
	if err != nil {
		writeErr(w, err)
		return
	}
	needed := map[store.ProductKey]bool{}
	for _, window := range windows {
		needed[store.ProductKey{SiteID: window.SiteID, ProductID: window.ProductID}] = true
	}
	productsOut := []stockProductDTO{}
	for _, product := range products {
		if !needed[store.ProductKey{SiteID: product.SiteID, ProductID: product.ID}] {
			continue
		}
		productsOut = append(productsOut, stockProductDTO{SiteID: product.SiteID, ID: product.ID, Name: product.Name, Group: product.Group, Category: product.Category,
			Region: product.Region, Line: product.Line, URL: product.URL, Status: product.Stock.Status, Price: product.PriceSummary()})
	}
	writeJSON(w, http.StatusOK, map[string]any{"windows": windows, "products": productsOut, "truncated": truncated})
}

// ---- accounts ----

// accountDTO 账号的对外视图：Cookie 与凭据只回名称 / 用户名 / 是否有密码。
type accountDTO struct {
	domain.Account
	Username    string   `json:"username,omitempty"`
	HasPassword bool     `json:"has_password"`
	CookieNames []string `json:"cookie_names"`
}

func newAccountDTO(account domain.Account) accountDTO {
	names := make([]string, 0, len(account.Cookies))
	for _, cookie := range account.Cookies {
		names = append(names, cookie.Name)
	}
	return accountDTO{Account: account, Username: account.Credentials.Username, HasPassword: account.Credentials.Password != "", CookieNames: names}
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListAccounts(r.Context(), r.URL.Query().Get("site_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]accountDTO, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, newAccountDTO(account))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSaveAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SiteID     string               `json:"site_id"`
		Label      string               `json:"label"`
		UserAgent  string               `json:"user_agent"`
		Defaults   domain.OrderDefaults `json:"defaults"`
		CookiesRaw string               `json:"cookies_raw"`
		Priority   *int                 `json:"priority"`
		Phone      *string              `json:"phone"`
		// 托管凭据：username 省略表示不修改；password 省略或掩码不修改，空串清除。
		Username *string `json:"username"`
		Password *string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	input := engine.AccountInput{ID: r.PathValue("id"), SiteID: body.SiteID, Label: body.Label, UserAgent: body.UserAgent, Defaults: body.Defaults, Priority: body.Priority, Phone: body.Phone, Username: body.Username, Password: body.Password}
	if strings.TrimSpace(body.CookiesRaw) != "" {
		cookies, err := fetch.ParseCookies(body.CookiesRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "cookies: "+err.Error())
			return
		}
		input.Cookies = cookies
	}
	saved, err := s.engine.SaveAccount(r.Context(), input)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newAccountDTO(saved))
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.DeleteAccount(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSetCookies(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Raw       string `json:"raw"`
		UserAgent string `json:"user_agent"`
	}
	if !decode(w, r, &body) {
		return
	}
	cookies, err := fetch.ParseCookies(body.Raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	account, err := s.engine.SetCookies(r.Context(), r.PathValue("id"), cookies, strings.TrimSpace(body.UserAgent))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cookie_names": newAccountDTO(account).CookieNames})
}

// handleLoginAccount 用托管凭据立即登录；站点侧失败 502（账号状态同步更新），无凭据 / 站点不支持 400。
func (s *Server) handleLoginAccount(w http.ResponseWriter, r *http.Request) {
	account, err := s.engine.LoginAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newAccountDTO(account))
}

// handleCheckAccount 站点侧的校验结果记在返回的账号状态里；站点类型不支持校验时 400。
func (s *Server) handleCheckAccount(w http.ResponseWriter, r *http.Request) {
	account, err := s.engine.CheckAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newAccountDTO(account))
}

// ---- watches ----

func (s *Server) handleListWatches(w http.ResponseWriter, r *http.Request) {
	watches, err := s.store.ListWatches(r.Context(), r.URL.Query().Get("site_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, watches)
}

func (s *Server) handleSaveWatch(w http.ResponseWriter, r *http.Request) {
	var watch domain.Watch
	if !decode(w, r, &watch) {
		return
	}
	if id := r.PathValue("id"); id != "" {
		watch.ID = id
	}
	saved, err := s.engine.SaveWatch(r.Context(), watch)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleDeleteWatch(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.DeleteWatch(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleQuote(w http.ResponseWriter, r *http.Request) {
	quote, err := s.engine.QuoteWatch(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, quote)
}

// handleOrder 手动锁单在后台上下文执行：浏览器断开不应中断已提交到站点的流程。
func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DryRun bool `json:"dry_run"`
		Force  bool `json:"force"`
	}
	if !decode(w, r, &body) {
		return
	}
	orders, err := s.engine.OrderWatchBatch(context.WithoutCancel(r.Context()), r.PathValue("id"), body.DryRun, body.Force)
	writeOrderBatch(w, orders, err)
}

// handleOrderProduct 不经关注规则直接对商品锁单 / 试下单，支持多号并行，执行方式同 handleOrder。
func (s *Server) handleOrderProduct(w http.ResponseWriter, r *http.Request) {
	var body engine.ProductOrderInput
	if !decode(w, r, &body) {
		return
	}
	orders, err := s.engine.OrderProductBatch(context.WithoutCancel(r.Context()), r.PathValue("id"), r.PathValue("product_id"), body)
	writeOrderBatch(w, orders, err)
}

type orderBatchDTO struct {
	domain.Order
	Orders []domain.Order `json:"orders"`
}

// writeOrderBatch 单笔订单保持原样 JSON；多号并行返回主订单字段并附带全部 orders 列表；
// 24 小时内全部防重拦截返回 409 与已有订单；其余前置错误按 writeErr 映射。
func writeOrderBatch(w http.ResponseWriter, orders []domain.Order, err error) {
	var duplicate *engine.DuplicateOrderError
	if len(orders) == 0 && errors.As(err, &duplicate) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "order": duplicate.Existing})
		return
	}
	if len(orders) == 0 {
		writeErr(w, err)
		return
	}
	if len(orders) == 1 {
		writeJSON(w, http.StatusOK, orders[0])
		return
	}
	primary := orders[0]
	for _, ord := range orders {
		if ord.Status == domain.OrderPlaced || ord.Status == domain.OrderDryRun {
			primary = ord
			break
		}
	}
	writeJSON(w, http.StatusOK, orderBatchDTO{Order: primary, Orders: orders})
}

// ---- orders / events ----

func (s *Server) handleListOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.OrderFilter{SiteID: q.Get("site_id"), ProductID: q.Get("product_id"), AccountID: q.Get("account_id"), WatchID: q.Get("watch_id")}
	orders, err := s.store.ListOrdersFiltered(r.Context(), filter, queryInt(r, "limit", 100))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, orders)
}

// handleCancelOrder 在站点取消已锁单的未付款订单；站点不允许取消时 400 并说明原因。
func (s *Server) handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	order, err := s.engine.CancelOrder(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

// handleRefreshOrderPayQR 按需刷新或切换支付方式重新提取订单支付二维码（兼容空/Chunked 请求体，客户端断连不中断写库）。
func (s *Server) handleRefreshOrderPayQR(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Gateway string `json:"gateway"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &body); err != nil {
				writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
		}
	}
	order, err := s.engine.RefreshOrderPayQRs(context.WithoutCancel(r.Context()), r.PathValue("id"), body.Gateway)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

// handleOrderPayQRPNG 输出订单第 index 张支付二维码的本地生成 PNG 图片（严格参数校验与安全响应头）。
func (s *Server) handleOrderPayQRPNG(w http.ResponseWriter, r *http.Request) {
	idx := 0
	if rawIdx := strings.TrimSpace(r.URL.Query().Get("index")); rawIdx != "" {
		parsed, err := strconv.Atoi(rawIdx)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid index")
			return
		}
		idx = parsed
	}
	size := payqr.DefaultPNGSize
	if rawSize := strings.TrimSpace(r.URL.Query().Get("size")); rawSize != "" {
		parsed, err := strconv.Atoi(rawSize)
		if err != nil || parsed < 128 || parsed > 1024 {
			writeError(w, http.StatusBadRequest, "invalid size (must be 128..1024)")
			return
		}
		size = parsed
	}
	order, err := s.store.GetOrder(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if order.Status != domain.OrderPlaced || order.Result.Paid {
		writeError(w, http.StatusNotFound, "order has nothing to pay")
		return
	}
	qrs := order.Result.PayQRs
	if len(qrs) == 0 && order.Result.PayURL != "" {
		baseURL := ""
		if site, siteErr := s.store.GetSite(r.Context(), order.SiteID); siteErr == nil {
			baseURL = site.BaseURL
		}
		qrs = payqr.FallbackFromPayURL(order.Result.PayURL, baseURL, order.Spec.Gateway)
	}
	if idx >= len(qrs) {
		writeError(w, http.StatusNotFound, "pay qr not found")
		return
	}
	png, err := payqr.EncodePNG(qrs[idx].Content, size)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.store.ListEvents(r.Context(), r.URL.Query().Get("site_id"), queryInt(r, "limit", 200))
	if err != nil {
		writeErr(w, err)
		return
	}
	if events == nil {
		events = []domain.Event{}
	}
	writeJSON(w, http.StatusOK, events)
}

// handleStream SSE：订阅总线，25 秒注释行保活。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	messages, unsubscribe := s.engine.Bus().Subscribe()
	defer unsubscribe()
	defer s.engine.ViewerStreamOpened()() // 连接期间视为有人在看，无关注站点保持较高频率
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.streamsDone:
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case message, open := <-messages:
			if !open {
				return
			}
			payload := message.Payload
			switch item := payload.(type) {
			case domain.Site:
				payload = s.siteDTO(r.Context(), item)
			case domain.Account:
				payload = newAccountDTO(item)
			}
			data, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", message.Name, data)
			flusher.Flush()
		}
	}
}

// ---- challenges ----

func (s *Server) handleListChallenges(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Broker().List())
}

func (s *Server) handleSolveChallenge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token      string `json:"token"`
		CookiesRaw string `json:"cookies_raw"`
		UserAgent  string `json:"user_agent"`
	}
	if !decode(w, r, &body) {
		return
	}
	solution := solver.Solution{Token: strings.TrimSpace(body.Token), UserAgent: strings.TrimSpace(body.UserAgent)}
	if strings.TrimSpace(body.CookiesRaw) != "" {
		cookies, err := fetch.ParseCookies(body.CookiesRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "cookies: "+err.Error())
			return
		}
		solution.Cookies = cookies
	}
	if solution.Token == "" && len(solution.Cookies) == 0 {
		writeError(w, http.StatusBadRequest, "token or cookies_raw required")
		return
	}
	if err := s.engine.Broker().Submit(r.PathValue("id"), solution); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleCancelChallenge(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.Broker().Cancel(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- settings ----

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Settings().Redacted())
}

// handlePutSettings 整体覆盖；打码字段原样传回表示不修改。
func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var incoming engine.Settings
	if !decode(w, r, &incoming) {
		return
	}
	if err := s.engine.SaveSettings(r.Context(), incoming); err != nil {
		writeErr(w, err)
		return
	}
	s.handleGetSettings(w, r)
}

func (s *Server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": s.engine.TestNotify(r.Context())})
}

func (s *Server) handleTestEgress(w http.ResponseWriter, r *http.Request) {
	probe, err := s.engine.TestEgress(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, probe)
}

// ---- stats ----

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	since := time.Now().Add(-24 * time.Hour)
	sites, _ := s.store.ListSites(ctx)
	products, inStock := 0, 0 // 不含隐藏商品与已停用站点
	for _, site := range sites {
		if !site.Enabled {
			continue // 已停用站点的商品不计入
		}
		counts, _ := s.store.CountProducts(ctx, site.ID, site.HiddenProducts)
		products += counts.Visible
		inStock += counts.InStock
	}
	watches, _ := s.store.ListWatches(ctx, "")
	orders24h, _ := s.store.CountPlacedSince(ctx, since)
	events24h, _ := s.store.CountEventsSince(ctx, since)
	autoWatches := 0
	for _, watch := range watches {
		if watch.Enabled && watch.AutoOrder {
			autoWatches++
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{
		"sites": len(sites), "products": products, "in_stock": inStock, "watches": len(watches), "auto_watches": autoWatches,
		"orders_24h": orders24h, "pending_challenges": len(s.engine.Broker().List()), "events_24h": events24h,
	})
}

// ---- static ----

// handleStatic 内嵌前端：命中文件直接返回，其余路径回落 index.html（前端 history 路由）。
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if s.static == nil {
		writeError(w, http.StatusNotFound, "web ui not embedded")
		return
	}
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	if info, err := fs.Stat(s.static, name); err != nil || info.IsDir() {
		name = "index.html"
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFileFS(w, r, s.static, name)
}

func (s *Server) handleVerifyPhone(w http.ResponseWriter, r *http.Request) {
	account, err := s.engine.VerifyAccountPhone(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newAccountDTO(account))
}

// handleSLA 站点轮询可用性：?hours=72&buckets=72&site_id=（指定站点时附异常轮询明细）。
func (s *Server) handleSLA(w http.ResponseWriter, r *http.Request) {
	report, err := s.engine.SLA(r.Context(), queryInt(r, "hours", 72), queryInt(r, "buckets", 72), r.URL.Query().Get("site_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
