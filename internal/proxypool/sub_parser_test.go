package proxypool

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/proxypool/internal/jsonval"
)

const testUUID = "11111111-1111-4111-8111-111111111111"

func mustLink(t *testing.T, link string) ParsedNode {
	t.Helper()
	node, err := ParseLink(link)
	if err != nil {
		t.Fatalf("ParseLink(%q): %v", link, err)
	}
	return node
}

// normalize round-trips through JSON so []string and []any, int and float64 compare equal.
func normalize(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertJSONEqual(t *testing.T, got, want any) {
	t.Helper()
	if g, w := normalize(t, got), normalize(t, want); !reflect.DeepEqual(g, w) {
		t.Fatalf("got %#v\nwant %#v", g, w)
	}
}

func TestSSLegacyURLSafeUserinfo(t *testing.T) {
	token := strings.TrimRight(base64.URLEncoding.EncodeToString([]byte("aes-256-gcm:pass123")), "=")
	node := mustLink(t, "ss://"+token+"@1.2.3.4:8388#SS%20JP")
	if node.Name != "SS JP" {
		t.Fatalf("name = %q", node.Name)
	}
	assertJSONEqual(t, node.Outbound, map[string]any{
		"type": "shadowsocks", "server": "1.2.3.4", "server_port": 8388, "method": "aes-256-gcm", "password": "pass123",
	})
}

func TestSSSIP002PlainUserinfo(t *testing.T) {
	ob := mustLink(t, "ss://2022-blake3-aes-128-gcm:YctPZ6U7xPPcU%2Bgp3u%2BRIQ%3D%3D@5.6.7.8:443#x").Outbound
	if ob["method"] != "2022-blake3-aes-128-gcm" || ob["password"] != "YctPZ6U7xPPcU+gp3u+RIQ==" ||
		ob["server"] != "5.6.7.8" || ob["server_port"] != 443 {
		t.Fatalf("outbound = %#v", ob)
	}
}

func TestSSPluginQuery(t *testing.T) {
	query := "plugin=obfs-local%3Bobfs%3Dhttp%3Bobfs-host%3Dbing.com"
	ob := mustLink(t, "ss://aes-256-gcm:pass123@1.2.3.4:8388?"+query+"#p").Outbound
	if ob["plugin"] != "obfs-local" || ob["plugin_opts"] != "obfs=http;obfs-host=bing.com" {
		t.Fatalf("outbound = %#v", ob)
	}
}

func TestVmessWSEarlyData(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{
		"ps": "HK", "add": "hk.example.com", "port": "443", "id": testUUID, "aid": "0", "net": "ws",
		"host": "cdn.example.com", "path": "/ray?ed=2048", "tls": "tls", "sni": "cdn.example.com", "fp": "chrome",
	})
	ob := mustLink(t, "vmess://"+base64.StdEncoding.EncodeToString(payload)).Outbound
	if ob["type"] != "vmess" || ob["uuid"] != testUUID {
		t.Fatalf("outbound = %#v", ob)
	}
	assertJSONEqual(t, ob["transport"], map[string]any{
		"type": "ws", "path": "/ray", "max_early_data": 2048,
		"early_data_header_name": "Sec-WebSocket-Protocol", "headers": map[string]any{"Host": "cdn.example.com"},
	})
	tls := ob["tls"].(map[string]any)
	if tls["enabled"] != true || tls["server_name"] != "cdn.example.com" {
		t.Fatalf("tls = %#v", tls)
	}
	assertJSONEqual(t, tls["utls"], map[string]any{"enabled": true, "fingerprint": "chrome"})
}

func TestVlessRealityTCP(t *testing.T) {
	link := "vless://" + testUUID + "@us.example.com:443?security=reality&sni=www.microsoft.com" +
		"&pbk=PUBKEY&sid=abcd&type=tcp&flow=xtls-rprx-vision#R"
	ob := mustLink(t, link).Outbound
	if ob["flow"] != "xtls-rprx-vision" || ob["packet_encoding"] != "xudp" {
		t.Fatalf("outbound = %#v", ob)
	}
	tls := ob["tls"].(map[string]any)
	assertJSONEqual(t, tls["reality"], map[string]any{"enabled": true, "public_key": "PUBKEY", "short_id": "abcd"})
	if tls["utls"].(map[string]any)["fingerprint"] != "chrome" {
		t.Fatalf("utls = %#v", tls["utls"])
	}
	if _, ok := ob["transport"]; ok {
		t.Fatal("unexpected transport")
	}
}

func TestVlessGRPC(t *testing.T) {
	ob := mustLink(t, "vless://"+testUUID+"@grpc.example.com:443?security=tls&type=grpc&serviceName=gun").Outbound
	assertJSONEqual(t, ob["transport"], map[string]any{"type": "grpc", "service_name": "gun"})
}

func TestTrojanDefaultsToTLS(t *testing.T) {
	ob := mustLink(t, "trojan://s3cret@tr.example.com:443#T").Outbound
	if ob["password"] != "s3cret" || ob["tls"].(map[string]any)["enabled"] != true {
		t.Fatalf("outbound = %#v", ob)
	}
}

func TestHysteria2Link(t *testing.T) {
	for _, scheme := range []string{"hysteria2", "hy2"} {
		t.Run(scheme, func(t *testing.T) {
			link := scheme + "://pw@hy.example.com:443?sni=hy.example.com&obfs=salamander" +
				"&obfs-password=x&insecure=1&mport=20000-30000#H"
			ob := mustLink(t, link).Outbound
			if ob["type"] != "hysteria2" {
				t.Fatalf("type = %v", ob["type"])
			}
			assertJSONEqual(t, ob["server_ports"], []any{"20000:30000"})
			assertJSONEqual(t, ob["obfs"], map[string]any{"type": "salamander", "password": "x"})
			if ob["tls"].(map[string]any)["insecure"] != true {
				t.Fatalf("tls = %#v", ob["tls"])
			}
		})
	}
}

func TestTUICLink(t *testing.T) {
	ob := mustLink(t, "tuic://"+testUUID+":pw@tu.example.com:443?congestion_control=bbr&sni=tu.example.com").Outbound
	if ob["uuid"] != testUUID || ob["password"] != "pw" || ob["congestion_control"] != "bbr" {
		t.Fatalf("outbound = %#v", ob)
	}
	assertJSONEqual(t, ob["tls"].(map[string]any)["alpn"], []any{"h3"})
}

func TestSocksPlainAndBase64Userinfo(t *testing.T) {
	token := base64.StdEncoding.EncodeToString([]byte("user:pw"))
	expected := map[string]any{
		"type": "socks", "version": "5", "username": "user", "password": "pw", "server": "9.9.9.9", "server_port": 1080,
	}
	for _, link := range []string{"socks5://user:pw@9.9.9.9:1080", "socks://" + token + "@9.9.9.9:1080"} {
		ob := mustLink(t, link).Outbound
		for k, v := range expected {
			if ob[k] != v {
				t.Fatalf("%s: %s = %#v, want %#v", link, k, ob[k], v)
			}
		}
	}
}

func TestHTTPSProxyEnablesTLS(t *testing.T) {
	ob := mustLink(t, "https://u:p@hp.example.com:443").Outbound
	if ob["type"] != "http" {
		t.Fatalf("type = %v", ob["type"])
	}
	assertJSONEqual(t, ob["tls"], map[string]any{"enabled": true, "server_name": "hp.example.com"})
}

func TestUnsupportedEntriesAreSkipped(t *testing.T) {
	text := strings.Join([]string{
		"ssr://example",
		"vless://" + testUUID + "@xh.example.com:443?type=xhttp#X",
		"mystery://nope",
		"trojan://pw@bad.example.com:99999#bad",
		"trojan://pw@good.example.com:443#ok",
	}, "\n")
	result, err := ParseSubscription(text)
	if err != nil {
		t.Fatal(err)
	}
	if result.Fmt != "links" {
		t.Fatalf("fmt = %q", result.Fmt)
	}
	if len(result.Nodes) != 1 || result.Nodes[0].Outbound["server"] != "good.example.com" {
		t.Fatalf("nodes = %#v", result.Nodes)
	}
	want := []string{
		"ssr links are not supported",
		"transport 'xhttp' is not supported by sing-box",
		"unknown link scheme",
		"port out of range",
	}
	if !reflect.DeepEqual(result.Skipped, want) {
		t.Fatalf("skipped = %#v", result.Skipped)
	}
}

func TestInfoPseudoNodesAreCountedAndDropped(t *testing.T) {
	result, err := ParseSubscription("trojan://pw@a.example.com:443#剩余流量：10GB\ntrojan://pw@b.example.com:443#Expire: 2027-01-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Nodes) != 0 || result.InfoNodes != 2 {
		t.Fatalf("result = %#v", result)
	}
}

func TestBase64BlobAndPlainLines(t *testing.T) {
	lines := "ss://aes-256-gcm:pass123@1.2.3.4:8388#a\ntrojan://pw@tr.example.com:443#b"
	wrapped, err := ParseSubscription(base64.StdEncoding.EncodeToString([]byte(lines)))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := ParseSubscription(lines)
	if err != nil {
		t.Fatal(err)
	}
	if wrapped.Fmt != "base64" || len(wrapped.Nodes) != 2 || plain.Fmt != "links" || len(plain.Nodes) != 2 {
		t.Fatalf("wrapped = %#v, plain = %#v", wrapped, plain)
	}
}

func TestClashYAML(t *testing.T) {
	text := `
proxies:
  - name: obfs-ss
    type: ss
    server: 1.2.3.4
    port: 8388
    cipher: aes-256-gcm
    password: pass123
    plugin: obfs
    plugin-opts:
      mode: tls
      host: bing.com
  - name: ws-vless
    type: vless
    server: v.example.com
    port: 443
    uuid: 11111111-1111-4111-8111-111111111111
    network: ws
    tls: true
    ws-opts:
      path: /ray
      headers:
        Host: cdn.example.com
  - name: hy2
    type: hysteria2
    server: hy.example.com
    port: 443
    password: pw
    skip-cert-verify: true
  - name: wg
    type: wireguard
    server: wg.example.com
    port: 51820
`
	result, err := ParseSubscription(text)
	if err != nil {
		t.Fatal(err)
	}
	if result.Fmt != "clash" || len(result.Nodes) != 3 || len(result.Skipped) != 1 {
		t.Fatalf("result = %#v", result)
	}
	by := map[string]map[string]any{}
	for _, n := range result.Nodes {
		by[n.Outbound["server"].(string)] = n.Outbound
	}
	if by["1.2.3.4"]["plugin_opts"] != "obfs=tls;obfs-host=bing.com" {
		t.Fatalf("ss = %#v", by["1.2.3.4"])
	}
	tr := by["v.example.com"]["transport"].(map[string]any)
	if tr["type"] != "ws" || tr["headers"].(map[string]any)["Host"] != "cdn.example.com" {
		t.Fatalf("transport = %#v", tr)
	}
	if by["hy.example.com"]["tls"].(map[string]any)["insecure"] != true {
		t.Fatalf("hy2 = %#v", by["hy.example.com"])
	}
}

func TestClashYAMLAnchorsAndYAML11Bools(t *testing.T) {
	text := `
base: &base
  type: trojan
  port: 443
  password: pw
  skip-cert-verify: yes
proxies:
  - <<: *base
    name: a
    server: a.example.com
  - <<: *base
    name: b
    server: b.example.com
    port: 8443
`
	result, err := ParseSubscription(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Nodes) != 2 {
		t.Fatalf("result = %#v", result)
	}
	if result.Nodes[1].Outbound["server_port"] != 8443 {
		t.Fatalf("explicit key must override merge: %#v", result.Nodes[1].Outbound)
	}
	if result.Nodes[0].Outbound["tls"].(map[string]any)["insecure"] != true {
		t.Fatalf("tls = %#v", result.Nodes[0].Outbound["tls"])
	}
}

func TestClashYAMLBillionLaughs(t *testing.T) {
	var b strings.Builder
	b.WriteString("a0: &a0 [lol, lol, lol, lol, lol, lol, lol, lol, lol, lol]\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [", i, i)
		for j := 0; j < 10; j++ {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*a%d", i-1)
		}
		b.WriteString("]\n")
	}
	b.WriteString("proxies:\n  - {name: x, type: trojan, server: x.example.com, port: 443, password: *a12}\n")
	done := make(chan error, 1)
	go func() {
		_, err := ParseSubscription(b.String())
		done <- err
	}()
	select {
	case err := <-done:
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("err = %v, want a parse error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("billion-laughs YAML was not rejected in time")
	}
	// Shared anchors are built once and stay within the budget.
	if _, err := yamlSafeLoad("a: &a [1, 2]\nb: [*a, *a, *a]\n"); err != nil {
		t.Fatal(err)
	}
}

func TestSingboxJSONDropsTagAndDetour(t *testing.T) {
	doc, _ := json.Marshal(map[string]any{"outbounds": []any{
		map[string]any{"type": "vless", "tag": "a", "server": "x.example.com", "server_port": 443, "uuid": testUUID, "detour": "y"},
		map[string]any{"type": "direct", "tag": "direct"},
		map[string]any{"type": "selector", "tag": "s"},
	}})
	result, err := ParseSubscription(string(doc))
	if err != nil {
		t.Fatal(err)
	}
	if result.Fmt != "sing-box" || len(result.Nodes) != 1 {
		t.Fatalf("result = %#v", result)
	}
	node := result.Nodes[0]
	if node.Name != "a" || node.Outbound["uuid"] != testUUID {
		t.Fatalf("node = %#v", node)
	}
	for _, k := range []string{"tag", "detour"} {
		if _, ok := node.Outbound[k]; ok {
			t.Fatalf("%s kept", k)
		}
	}
}

func TestEmptyAndGarbageSubscriptionsFail(t *testing.T) {
	for _, text := range []string{"", "hello world"} {
		_, err := ParseSubscription(text)
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("ParseSubscription(%q) err = %v", text, err)
		}
	}
}

func TestNodeKeyIgnoresKeyOrder(t *testing.T) {
	left := map[string]any{
		"type": "trojan", "server": "h.example.com", "server_port": 443, "password": "p",
		"tls": map[string]any{"enabled": true, "server_name": "h.example.com"},
	}
	right := map[string]any{
		"tls":      map[string]any{"server_name": "h.example.com", "enabled": true},
		"password": "p", "server_port": 443, "server": "h.example.com", "type": "trojan",
	}
	if NodeKey(left) != NodeKey(right) {
		t.Fatal("keys differ")
	}
	changed := map[string]any{}
	for k, v := range left {
		changed[k] = v
	}
	changed["password"] = "other"
	if NodeKey(left) == NodeKey(changed) {
		t.Fatal("keys equal")
	}
}

// The key must equal Python's sha256(json.dumps(ob, sort_keys=True, separators=(",", ":"),
// ensure_ascii=False)) so stored ids keep matching after the port.
func TestNodeKeyMatchesPython(t *testing.T) {
	ob := map[string]any{
		"type": "trojan", "server": "h.example.com", "server_port": 443, "password": "p\"é<>&\n",
		"tls": map[string]any{"enabled": true, "alpn": []string{"h2", "http/1.1"}},
	}
	want := `{"password":"p\"é<>&\n","server":"h.example.com","server_port":443,"tls":{"alpn":["h2","http/1.1"],"enabled":true},"type":"trojan"}`
	if got := string(canonicalJSON(ob)); got != want {
		t.Fatalf("canonical = %s", got)
	}
	// Computed with CPython 3.12 from the same dict.
	if got := NodeKey(ob); got != "3cbdca374ac217fff39fd33e667529de964dd99a137ee7dd7da6fd206531418d" {
		t.Fatalf("key = %s", got)
	}
}

func TestParseUserinfoHeader(t *testing.T) {
	expected := map[string]int{"upload": 1, "download": 2, "total": 3, "expire": 1700000000}
	for _, raw := range []string{
		"upload=1; download=2; total=3; expire=1700000000",
		"upload=1; nope; download=2; foo=bar; total=3; expire=1700000000; garbage",
	} {
		if got := ParseUserinfoHeader(raw); !reflect.DeepEqual(got, expected) {
			t.Fatalf("%q -> %#v", raw, got)
		}
	}
}

func TestPythonHelpers(t *testing.T) {
	floats := []struct {
		in   float64
		want string
	}{{443, "443.0"}, {1.5, "1.5"}, {1e16, "1e+16"}, {1e15, "1000000000000000.0"}, {0.0001, "0.0001"}, {0.00001, "1e-05"}, {-2.5e-7, "-2.5e-07"}}
	for _, c := range floats {
		if got := pyFloatRepr(c.in); got != c.want {
			t.Errorf("pyFloatRepr(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	ports := []struct {
		in   any
		port int
		err  string
	}{
		{"443", 443, ""}, {443, 443, ""}, {" 4_43 ", 443, ""}, {"４４３", 443, ""}, {443.0, 0, "invalid port"},
		{nil, 0, "invalid port"}, {"0", 0, "port out of range"}, {"99999999999999999999", 0, "port out of range"},
	}
	for _, c := range ports {
		got, err := parsePort(c.in)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("parsePort(%#v) err = %v, want %s", c.in, err, c.err)
			}
		} else if err != nil || got != c.port {
			t.Errorf("parsePort(%#v) = %d, %v", c.in, got, err)
		}
	}
	if got := pyUnquote("a%20b%E4%B8%AD%zz%E4"); got != "a b中%zz�" {
		t.Errorf("pyUnquote = %q", got)
	}
	if got := jsonval.SplitLines("a\r\nb\rc\n\nd e\n"); !reflect.DeepEqual(got, []string{"a", "b", "c", "", "d", "e"}) {
		t.Errorf("pySplitlines = %#v", got)
	}
	if got := CleanName("  \x01名字\x7f ", "fb"); got != "名字" {
		t.Errorf("CleanName = %q", got)
	}
	if got := CleanName(strings.Repeat("节", 100), "fb"); len([]rune(got)) != MaxNameLen {
		t.Errorf("CleanName length = %d", len([]rune(got)))
	}
	if got := CleanName(nil, "fb"); got != "fb" {
		t.Errorf("CleanName(nil) = %q", got)
	}
}
