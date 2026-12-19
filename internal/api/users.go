package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/store"
)

// Ordinary users (Telegram login): follow products and get restock pushes from the public bot. They can
// never place orders: every admin endpoint stays behind s.auth (the admin password session), and user
// endpoints only touch the caller's own subscriptions.

const (
	userCookie     = "restockd_user"
	userSessionTTL = 90 * 24 * time.Hour
)

func (s *Server) userRoutes() {
	s.mux.HandleFunc("POST /api/user/login", s.handleUserLoginStart)
	// POST, token in the body: a GET that sets the session cookie could be triggered by a plain link (login
	// CSRF), and tokens in URLs end up in proxy / CDN access logs.
	s.mux.HandleFunc("POST /api/user/login/poll", s.handleUserLoginPoll)
	s.mux.HandleFunc("POST /api/user/login/resume", s.handleUserLoginResume)
	s.mux.HandleFunc("POST /api/user/logout", s.handleUserLogout)
	s.mux.HandleFunc("GET /api/user/me", s.userAuth(s.handleUserMe))
	s.mux.HandleFunc("PUT /api/user/me", s.userAuth(s.handleUserUpdate))
	s.mux.HandleFunc("GET /api/user/subs", s.userAuth(s.handleUserSubs))
	s.mux.HandleFunc("POST /api/user/subs", s.userAuth(s.handleUserSubscribe))
	s.mux.HandleFunc("DELETE /api/user/subs/{site_id}/{product_id}", s.userAuth(s.handleUserUnsubscribe))
	s.mux.HandleFunc("POST /api/user/test", s.userAuth(s.handleUserTest))
	s.mux.HandleFunc("GET /api/user/sites", s.userAuth(s.handleUserSites))
	s.mux.HandleFunc("POST /api/user/sites", s.userAuth(s.handleUserFollowSite))
	s.mux.HandleFunc("DELETE /api/user/sites/{site_id}", s.userAuth(s.handleUserUnfollowSite))
	s.mux.HandleFunc("GET /api/feedback", s.auth(s.handleListFeedback))
	s.mux.HandleFunc("PUT /api/feedback/{id}", s.auth(s.handleUpdateFeedback))
	s.mux.HandleFunc("GET /api/public/products", s.handlePublicProducts)
	// admin
	s.mux.HandleFunc("GET /api/users", s.auth(s.handleListUsers))
	s.mux.HandleFunc("PUT /api/users/{id}", s.auth(s.handleAdminUpdateUser))
	s.mux.HandleFunc("DELETE /api/users/{id}", s.auth(s.handleAdminDeleteUser))
	s.mux.HandleFunc("GET /api/public-bot", s.auth(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.engine.PublicBotStatus())
	}))
}

// ---- user session ----

func (s *Server) signUser(id string, expires int64) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("user|" + id + "|" + strconv.FormatInt(expires, 10)))
	return id + "." + strconv.FormatInt(expires, 10) + "." + hex.EncodeToString(mac.Sum(nil))
}

// sessionUser returns the signed-in ordinary user (re-checked in the database, so disabling or deleting a
// user ends their sessions at once).
func (s *Server) sessionUser(r *http.Request) (domain.User, bool) {
	cookie, err := r.Cookie(userCookie)
	if err != nil {
		return domain.User{}, false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 3 {
		return domain.User{}, false
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > expires || !hmac.Equal([]byte(cookie.Value), []byte(s.signUser(parts[0], expires))) {
		return domain.User{}, false
	}
	user, err := s.engine.ActiveUser(r.Context(), parts[0])
	return user, err == nil
}

type userHandler func(http.ResponseWriter, *http.Request, domain.User)

func (s *Server) userAuth(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.users.allow(clientIP(r), time.Now()) {
			writeError(w, http.StatusTooManyRequests, "too many requests, try later")
			return
		}
		user, ok := s.sessionUser(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		_ = s.store.TouchUser(r.Context(), user.ID) // usage stats: last active (written at most every 5 minutes)
		next(w, r, user)
	}
}

func setUserCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: userCookie, Value: value, Path: "/", Expires: expires, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (s *Server) handleUserLoginStart(w http.ResponseWriter, r *http.Request) {
	if !s.users.allow(clientIP(r), time.Now()) {
		writeError(w, http.StatusTooManyRequests, "too many requests, try later")
		return
	}
	var body struct {
		Redirect string `json:"redirect"`
	}
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}
	token, link, expires, err := s.engine.StartLogin(s.engine.LoginOrigin(r.Host), body.Redirect)
	if err != nil {
		if errors.Is(err, engine.ErrBotUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "Telegram 登录暂不可用")
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "url": link, "expires_at": expires})
}

func (s *Server) handleUserLoginPoll(w http.ResponseWriter, r *http.Request) {
	if !s.users.allow(clientIP(r), time.Now()) {
		writeError(w, http.StatusTooManyRequests, "too many requests, try later")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	state, userID, reason := s.engine.PollLogin(body.Token)
	if state == engine.LoginDone {
		expires := time.Now().Add(userSessionTTL)
		setUserCookie(w, r, s.signUser(userID, expires.Unix()), expires)
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": string(state), "reason": reason})
}

// handleUserLoginResume opens the one-time "back to the site" link from the bot: logs this browser in.
func (s *Server) handleUserLoginResume(w http.ResponseWriter, r *http.Request) {
	if !s.users.allow(clientIP(r), time.Now()) {
		writeError(w, http.StatusTooManyRequests, "too many requests, try later")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	userID, redirect, ok := s.engine.ResumeLogin(body.Code)
	if !ok {
		writeError(w, http.StatusGone, "链接已失效，请重新登录")
		return
	}
	if _, err := s.engine.ActiveUser(r.Context(), userID); err != nil {
		writeError(w, http.StatusForbidden, "账号不可用")
		return
	}
	expires := time.Now().Add(userSessionTTL)
	setUserCookie(w, r, s.signUser(userID, expires.Unix()), expires)
	writeJSON(w, http.StatusOK, map[string]string{"redirect": redirect})
}

func (s *Server) handleUserLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: userCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUserMe(w http.ResponseWriter, _ *http.Request, user domain.User) {
	status := s.engine.PublicBotStatus()
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "sub_limit": s.engine.Settings().PublicBot.Limit(), "bot_username": status["username"]})
}

func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request, user domain.User) {
	var body struct {
		Notify *bool `json:"notify"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Notify != nil {
		if err := s.store.SetUserFlag(r.Context(), user.ID, store.UserNotify, *body.Notify); err != nil {
			writeErr(w, err)
			return
		}
		user.Notify = *body.Notify
	}
	writeJSON(w, http.StatusOK, user)
}

type userSubDTO struct {
	domain.UserSub
	SiteName string            `json:"site_name"`
	Product  *publicProductDTO `json:"product,omitempty"`
}

func (s *Server) handleUserSubs(w http.ResponseWriter, r *http.Request, user domain.User) {
	subs, err := s.store.ListUserSubs(r.Context(), user.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	sites, clean, err := s.publicSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	names := map[string]string{}
	visible := map[string]domain.Site{}
	for _, site := range sites {
		names[site.ID] = publicSiteName(site)
		visible[site.ID] = site
	}
	out := make([]userSubDTO, 0, len(subs))
	for _, sub := range subs {
		item := userSubDTO{UserSub: sub, SiteName: names[sub.SiteID]}
		// Disabled sites and hidden products: keep the follow (it resumes if they come back) but show no details.
		if site, ok := visible[sub.SiteID]; !ok || site.Hidden(sub.ProductID) {
			out = append(out, item)
			continue
		}
		if product, err := s.store.GetProduct(r.Context(), sub.SiteID, sub.ProductID); err == nil {
			dto := toPublicProduct(product, clean, nil)
			item.Product = &dto
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUserSubscribe(w http.ResponseWriter, r *http.Request, user domain.User) {
	var body struct {
		SiteID    string `json:"site_id"`
		ProductID string `json:"product_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	sub, err := s.engine.Subscribe(r.Context(), user.ID, body.SiteID, body.ProductID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Server) handleUserUnsubscribe(w http.ResponseWriter, r *http.Request, user domain.User) {
	if err := s.store.RemoveUserSub(r.Context(), user.ID, r.PathValue("site_id"), r.PathValue("product_id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUserTest(w http.ResponseWriter, r *http.Request, user domain.User) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.engine.SendUserTest(ctx, user.ID); err != nil {
		if errors.Is(err, engine.ErrBotUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "推送 bot 暂不可用")
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- public products ----

// publicProductDTO is a product as anyone may see it: no order state, no config options, merchant links only.
type publicProductDTO struct {
	SiteID       string               `json:"site_id"`
	SiteName     string               `json:"site_name,omitempty"`
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Group        string               `json:"group,omitempty"`
	Category     []string             `json:"category,omitempty"`
	Region       string               `json:"region,omitempty"`
	Line         string               `json:"line,omitempty"`
	URL          string               `json:"url,omitempty"`
	Specs        domain.Specs         `json:"specs"`
	Prices       []domain.Price       `json:"prices"`
	Stock        domain.Stock         `json:"stock"`
	FetchedAt    time.Time            `json:"fetched_at"`
	StockHistory *domain.StockHistory `json:"stock_history,omitempty"`
}

func toPublicProduct(product domain.Product, clean *sanitizer, history *domain.StockHistory) publicProductDTO {
	product = normalizeProductForAPI(product)
	// Stock.Reason is provider diagnostics (probe errors through proxies, redirect targets): never public.
	product.Stock.Reason = ""
	return publicProductDTO{SiteID: product.SiteID, ID: product.ID, Name: product.Name, Group: product.Group, Category: product.Category,
		Region: product.Region, Line: product.Line, URL: clean.productURL(product.URL), Specs: product.Specs, Prices: product.Prices,
		Stock: product.Stock, FetchedAt: product.FetchedAt, StockHistory: history}
}

// handlePublicProducts GET /api/public/products — every visible product of enabled sites (cached 30 s);
// filtering and search happen in the browser.
func (s *Server) handlePublicProducts(w http.ResponseWriter, r *http.Request) {
	s.public.serve(w, r, "products", func(ctx context.Context) (any, int, error) {
		sites, clean, err := s.publicSites(ctx)
		if err != nil {
			return nil, 0, err
		}
		visible := map[string]domain.Site{}
		siteList := make([]publicSite, 0, len(sites))
		for _, site := range sites {
			visible[site.ID] = site
			siteList = append(siteList, publicSite{ID: site.ID, Name: publicSiteName(site)})
		}
		products, err := s.store.ListProducts(ctx, "")
		if err != nil {
			return nil, 0, err
		}
		histories, err := s.store.StockHistories(ctx, "", time.Now())
		if err != nil {
			return nil, 0, err
		}
		out := make([]publicProductDTO, 0, len(products))
		for _, product := range products {
			site, ok := visible[product.SiteID]
			if !ok || site.Hidden(product.ID) {
				continue
			}
			var history *domain.StockHistory
			if h, ok := histories[store.ProductKey{SiteID: product.SiteID, ProductID: product.ID}]; ok {
				history = &h
			}
			dto := toPublicProduct(product, clean, history)
			dto.SiteName = publicSiteName(site)
			out = append(out, dto)
		}
		return map[string]any{"products": out, "sites": siteList}, http.StatusOK, nil
	})
}

// ---- admin: users ----

type topProductDTO struct {
	store.ProductFollowers
	SiteName    string `json:"site_name"`
	ProductName string `json:"product_name"`
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	stats, err := s.store.UserStats(r.Context(), time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	sites, err := s.store.ListSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	siteNames := map[string]string{}
	for _, site := range sites {
		siteNames[site.ID] = publicSiteName(site)
	}
	top := make([]topProductDTO, 0, len(stats.TopProducts))
	for _, item := range stats.TopProducts {
		dto := topProductDTO{ProductFollowers: item, SiteName: siteNames[item.SiteID], ProductName: item.ProductID}
		if product, err := s.store.GetProduct(r.Context(), item.SiteID, item.ProductID); err == nil && product.Name != "" {
			dto.ProductName = product.Name
		}
		top = append(top, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users, "bot": s.engine.PublicBotStatus(), "stats": stats, "top_products": top})
}

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Disabled *bool `json:"disabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Disabled != nil {
		if err := s.store.SetUserFlag(r.Context(), r.PathValue("id"), store.UserDisabled, *body.Disabled); err != nil {
			writeErr(w, err)
			return
		}
	}
	user, err := s.store.GetUser(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

func (s *Server) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteUser(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- site follows (whole site: any product restock pushes) ----

type userSiteDTO struct {
	SiteID    string    `json:"site_id"`
	SiteName  string    `json:"site_name"`
	CreatedAt time.Time `json:"created_at"`
	// Available false when the site was disabled (follow kept, no pushes meanwhile).
	Available bool `json:"available"`
}

func (s *Server) handleUserSites(w http.ResponseWriter, r *http.Request, user domain.User) {
	follows, err := s.store.UserSiteSubs(r.Context(), user.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	sites, _, err := s.publicSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	names := map[string]string{}
	for _, site := range sites {
		names[site.ID] = publicSiteName(site)
	}
	out := make([]userSiteDTO, 0, len(follows))
	for id, at := range follows {
		name, ok := names[id]
		out = append(out, userSiteDTO{SiteID: id, SiteName: name, CreatedAt: at, Available: ok})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUserFollowSite(w http.ResponseWriter, r *http.Request, user domain.User) {
	var body struct {
		SiteID string `json:"site_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := s.engine.FollowSite(r.Context(), user.ID, body.SiteID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUserUnfollowSite(w http.ResponseWriter, r *http.Request, user domain.User) {
	if err := s.store.RemoveSiteSub(r.Context(), user.ID, r.PathValue("site_id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- admin: feedback received by the public bot ----

func (s *Server) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListFeedback(r.Context(), min(max(queryInt(r, "limit", 200), 1), 1000))
	if err != nil {
		writeErr(w, err)
		return
	}
	open := 0
	for _, item := range items {
		if !item.Handled {
			open++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "open": open})
}

func (s *Server) handleUpdateFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Handled bool `json:"handled"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := s.store.SetFeedbackHandled(r.Context(), id, body.Handled); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
