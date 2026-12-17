package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/egress"
	"github.com/genguzzz/restockd/internal/proxypool"
	"github.com/genguzzz/restockd/internal/store"
)

type nopRunner struct{}

func (nopRunner) Status() map[string]any      { return map[string]any{"running": true, "version": "test"} }
func (nopRunner) Apply(map[string]any) string { return "" }
func (nopRunner) Shutdown()                   {}

// 订阅节点和整组都成为出口；节点被机场删掉后，站点出口列表里的它被清掉，整组保留。
func TestProxySubscriptionExits(t *testing.T) {
	body := "trojan://pw@a.example.com:443?sni=a.example.com#A\ntrojan://pw@b.example.com:443?sni=b.example.com#B"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng, err := New(Options{Store: st, ProxyRunner: nopRunner{}, ProxyPortBase: 31000})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()

	sub, err := eng.AddProxySubscription(ctx, proxypool.SubscriptionInput{Name: "机场", URL: srv.URL + "/sub?token=x"})
	if err != nil || sub.NodeCount != 2 || strings.Contains(sub.URLMasked, "token") {
		t.Fatalf("add: %v %+v", err, sub)
	}
	view := eng.ProxyPoolView()
	nodeA, nodeB := view.Nodes[0].ID, view.Nodes[1].ID
	if view.Nodes[0].Type != "trojan" || view.Nodes[0].Port != 443 || view.Nodes[0].SourceName != "机场" {
		t.Fatalf("node view: %+v", view.Nodes[0])
	}
	var kinds []string
	for _, exit := range eng.EgressExits() {
		kinds = append(kinds, exit.Kind)
	}
	if strings.Join(kinds, ",") != "direct,group,node,node" {
		t.Fatalf("exits: %v", kinds)
	}
	routes, err := eng.egress.Routes("s", []string{sub.GroupID})
	if err != nil || len(routes) != 2 || routes[0].ID != nodeA || routes[0].Proxy != "socks5://127.0.0.1:31000" {
		t.Fatalf("group routes: %v %+v", err, routes)
	}

	site, err := eng.SaveSite(ctx, domain.Site{ID: "s1", Kind: "fake", Name: "S", BaseURL: "https://fake.test", Config: map[string]string{}, Egress: []string{nodeB, sub.GroupID, "direct"}})
	if err != nil {
		t.Fatal(err)
	}
	body = "trojan://pw@a.example.com:443?sni=a.example.com#A"
	if _, err := eng.RefreshProxySubscription(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	site, err = st.GetSite(ctx, site.ID)
	if err != nil || strings.Join(site.Egress, ",") != sub.GroupID+",direct" {
		t.Fatalf("site egress after node removal: %v %v", err, site.Egress)
	}
	if err := eng.SaveSettings(ctx, func() Settings { s := eng.Settings(); s.Egress.Default = []string{sub.GroupID}; return s }()); err != nil {
		t.Fatalf("default may reference a subscription group: %v", err)
	}
	bad := eng.Settings()
	bad.Egress.Proxies = append(bad.Egress.Proxies, egress.Proxy{ID: "node-x", URL: "socks5://127.0.0.1:1", Enabled: true})
	if err := eng.SaveSettings(ctx, bad); err == nil {
		t.Fatal("manual proxy ids must not use the node- prefix")
	}
}
