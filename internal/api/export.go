package api

import (
	"crypto/subtle"
	"net/http"
)

// handleExportCredentials lets mailhub mirror sites and account credentials read-only.
// It is off unless RESTOCKD_EXPORT_TOKEN is set, and uses that token instead of the admin session.
func (s *Server) exportAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if s.export == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.export)) != 1 {
		writeError(w, http.StatusNotFound, "not found")
		return false
	}
	return true
}

// handleExportDeleteAccount lets mailhub remove an account whose mailbox was transferred away (same token as export).
func (s *Server) handleExportDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if !s.exportAuthorized(w, r) {
		return
	}
	if err := s.engine.DeleteAccount(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExportCredentials(w http.ResponseWriter, r *http.Request) {
	if !s.exportAuthorized(w, r) {
		return
	}
	sites, err := s.store.ListSites(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	accounts, err := s.store.ListAccounts(r.Context(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	type siteOut struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
	}
	type accountOut struct {
		ID       string `json:"id"`
		SiteID   string `json:"site_id"`
		Label    string `json:"label"`
		Username string `json:"username"`
		Password string `json:"password"`
		Status   string `json:"status"`
	}
	out := struct {
		Sites    []siteOut    `json:"sites"`
		Accounts []accountOut `json:"accounts"`
	}{Sites: []siteOut{}, Accounts: []accountOut{}}
	for _, site := range sites {
		out.Sites = append(out.Sites, siteOut{ID: site.ID, Name: site.Name, BaseURL: site.BaseURL})
	}
	for _, a := range accounts {
		if a.Credentials.Username == "" {
			continue // cookie-only accounts have no login to share
		}
		out.Accounts = append(out.Accounts, accountOut{ID: a.ID, SiteID: a.SiteID, Label: a.Label,
			Username: a.Credentials.Username, Password: a.Credentials.Password, Status: string(a.Status)})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
