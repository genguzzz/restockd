//go:build with_quic && with_utls

package proxypool

import "testing"

// With the release build tags, every protocol sub_parser emits is accepted by the linked
// sing-box (QUIC for Hysteria2/TUIC, uTLS for REALITY/fingerprints).
func TestEmbeddedAcceptsAllParsedProtocols(t *testing.T) {
	links := []string{
		"hysteria2://pw@h.example.com:443?sni=h.example.com#hy2",
		"tuic://11111111-1111-1111-1111-111111111111:pw@t.example.com:443?congestion_control=bbr&alpn=h3&sni=t.example.com#tuic",
		"vless://11111111-1111-1111-1111-111111111111@v.example.com:443?security=reality&sni=www.example.com&fp=chrome&pbk=SbVKOEMjK0sIlbwg4akyBg5mL5KZwwB-ed4eEE7YnRc&sid=6ba85179e30d4fc2&type=tcp&flow=xtls-rprx-vision#reality",
		"trojan://pw@tr.example.com:443?sni=tr.example.com&fp=firefox#trojan",
		"anytls://pw@a.example.com:443?sni=a.example.com#anytls",
	}
	r := NewSingBoxRunner()
	for i, link := range links {
		n, err := ParseLink(link)
		if err != nil {
			t.Fatalf("%s: %v", link, err)
		}
		cfg := BuildSingboxConfig([]map[string]any{{"id": "n", "local_port": 20000 + i, "outbound": n.Outbound}})
		if msg := r.Check(cfg); msg != "" {
			t.Errorf("%s: %s", link, msg)
		}
	}
}
