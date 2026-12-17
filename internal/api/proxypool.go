package api

import (
	"context"
	"net/http"

	"github.com/genguzzz/restockd/internal/proxypool"
)

func (s *Server) proxyPoolRoutes() {
	s.mux.HandleFunc("GET /api/egress", s.auth(s.handleEgressExits))
	s.mux.HandleFunc("GET /api/proxypool", s.auth(s.handleProxyPool))
	s.mux.HandleFunc("POST /api/proxypool/subscriptions", s.auth(s.handleAddProxySubscription))
	s.mux.HandleFunc("PUT /api/proxypool/subscriptions/{id}", s.auth(s.handleUpdateProxySubscription))
	s.mux.HandleFunc("DELETE /api/proxypool/subscriptions/{id}", s.auth(s.handleDeleteProxySubscription))
	s.mux.HandleFunc("POST /api/proxypool/subscriptions/{id}/refresh", s.auth(s.handleRefreshProxySubscription))
	s.mux.HandleFunc("POST /api/proxypool/import", s.auth(s.handleImportProxyNodes))
	s.mux.HandleFunc("PUT /api/proxypool/nodes/{id}", s.auth(s.handleUpdateProxyNode))
	s.mux.HandleFunc("POST /api/proxypool/nodes/delete", s.auth(s.handleDeleteProxyNodes))
	s.mux.HandleFunc("POST /api/proxypool/nodes/test", s.auth(s.handleTestProxyNodes))
}

func (s *Server) handleEgressExits(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"exits": s.engine.EgressExits()})
}

func (s *Server) handleProxyPool(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.ProxyPoolView())
}

// 下载订阅失败时订阅已保存：返回订阅本身（last_error 里是原因），界面照常显示。
func (s *Server) handleAddProxySubscription(w http.ResponseWriter, r *http.Request) {
	var in proxypool.SubscriptionInput
	if !decode(w, r, &in) {
		return
	}
	sub, err := s.engine.AddProxySubscription(context.WithoutCancel(r.Context()), in)
	if err != nil && sub.ID == "" {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Server) handleUpdateProxySubscription(w http.ResponseWriter, r *http.Request) {
	var in proxypool.SubscriptionInput
	if !decode(w, r, &in) {
		return
	}
	sub, err := s.engine.UpdateProxySubscription(context.WithoutCancel(r.Context()), r.PathValue("id"), in)
	if err != nil && sub.ID == "" {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Server) handleDeleteProxySubscription(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.DeleteProxySubscription(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRefreshProxySubscription(w http.ResponseWriter, r *http.Request) {
	sub, err := s.engine.RefreshProxySubscription(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil && sub.ID == "" {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sub)
}

func (s *Server) handleImportProxyNodes(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if !decode(w, r, &in) {
		return
	}
	result, err := s.engine.ImportProxyNodes(r.Context(), in.Text)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleUpdateProxyNode(w http.ResponseWriter, r *http.Request) {
	var in proxypool.NodeInput
	if !decode(w, r, &in) {
		return
	}
	node, err := s.engine.UpdateProxyNode(r.Context(), r.PathValue("id"), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, node)
}

func (s *Server) handleDeleteProxyNodes(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &in) {
		return
	}
	deleted, err := s.engine.DeleteProxyNodes(r.Context(), in.IDs)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"deleted": deleted})
}

func (s *Server) handleTestProxyNodes(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &in) {
		return
	}
	results, err := s.engine.TestProxyNodes(context.WithoutCancel(r.Context()), in.IDs)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
