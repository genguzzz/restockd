package proxypool

// Port of backend/sub_parser.py: parse proxy subscriptions into sing-box outbounds.
//
// Accepted input, auto-detected:
//
//   - share links, one per line, plain or base64-wrapped: ss, vmess, vless, trojan, hysteria2/hy2,
//     tuic, anytls, socks/socks5, http/https;
//   - Clash / Mihomo YAML with a "proxies:" list;
//   - sing-box JSON with an "outbounds" list.
//
// Every node becomes Node{Name, Outbound} where Outbound is a sing-box outbound without a tag.
// NodeKey hashes the connection-relevant fields so the same server imported twice (from two
// subscriptions, or under two names) is recognised as a duplicate.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/genguzzz/restockd/internal/proxypool/internal/jsonval"
	"github.com/genguzzz/restockd/internal/proxypool/internal/pyurl"
)

// SupportedTypes are the sing-box outbound types a node may have.
var SupportedTypes = []string{"shadowsocks", "vmess", "vless", "trojan", "hysteria2", "tuic", "anytls", "socks", "http"}

const MaxNameLen = 80

// InfoNodeRE matches pseudo nodes that only display quota or expiry; they point nowhere useful.
var InfoNodeRE = regexp.MustCompile(`(?i)(剩余流量|流量剩余|已用流量|套餐到期|到期时间|过期时间|距离下次重置|官网|官方网站|` +
	`expire|traffic|remaining|reset|website)`)

var (
	ctrlRE      = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	hostRE      = regexp.MustCompile(`^[A-Za-z0-9._\-:\[\]%]+$`)
	edSearchRE  = regexp.MustCompile(`[?&]ed=(\p{Nd}+)`)
	proxiesRE   = regexp.MustCompile(`(?m)^proxies[\s\x0b\x1c-\x1f\x{85}\p{Z}]*:`)
	ipvFutureRE = regexp.MustCompile(`^v[a-fA-F0-9]+\..+$`)
)

// SSMethods are the shadowsocks ciphers sing-box supports.
var SSMethods = map[string]bool{
	"aes-128-gcm": true, "aes-192-gcm": true, "aes-256-gcm": true, "chacha20-ietf-poly1305": true,
	"xchacha20-ietf-poly1305": true, "2022-blake3-aes-128-gcm": true, "2022-blake3-aes-256-gcm": true,
	"2022-blake3-chacha20-poly1305": true, "aes-128-ctr": true, "aes-192-ctr": true, "aes-256-ctr": true,
	"aes-128-cfb": true, "aes-192-cfb": true, "aes-256-cfb": true, "chacha20-ietf": true, "xchacha20": true,
	"rc4-md5": true, "none": true,
}

// UnsupportedSchemes are share-link schemes sing-box cannot serve.
var UnsupportedSchemes = map[string]bool{
	"ssr": true, "wireguard": true, "wg": true, "hysteria": true, "juicity": true, "naive+https": true,
	"brook": true, "snell": true,
}

// ParseError means one entry could not be turned into a sing-box outbound.
type ParseError struct{ Msg string }

func (e *ParseError) Error() string { return e.Msg }

func parseErr(format string, a ...any) error { return &ParseError{Msg: fmt.Sprintf(format, a...)} }

// errMalformed stands for the TypeError/ValueError/AttributeError/KeyError cases Python reports
// as "malformed entry".
var errMalformed = errors.New("malformed entry")

// Node is one parsed proxy: a display name and a sing-box outbound without a tag.
type ParsedNode struct {
	Name     string         `json:"name"`
	Outbound map[string]any `json:"outbound"`
}

// ParseResult is the outcome of ParseSubscription.
type ParseResult struct {
	Nodes     []ParsedNode
	Skipped   []string
	InfoNodes int
	Fmt       string
}

func isSupportedType(t string) bool {
	for _, s := range SupportedTypes {
		if s == t {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------ helpers

// CleanName strips control characters and whitespace, falls back, and caps the length.
func CleanName(raw any, fallback string) string {
	name := jsonval.Strip(ctrlRE.ReplaceAllString(strOr(raw), ""))
	if name == "" {
		name = fallback
	}
	return jsonval.TruncRunes(name, MaxNameLen)
}

func parseHost(raw any) (string, error) {
	host := strings.Trim(jsonval.Strip(strOr(raw)), "[]")
	if host == "" || !hostRE.MatchString(host) || len([]rune(host)) > 253 {
		return "", parseErr("invalid server address")
	}
	return host, nil
}

func parsePort(raw any) (int, error) {
	n, err := pyIntFromString(jsonval.Strip(pyStr(raw)))
	if err != nil {
		return 0, parseErr("invalid port")
	}
	if !n.IsInt64() || n.Int64() < 1 || n.Int64() > 65535 {
		return 0, parseErr("port out of range")
	}
	return int(n.Int64()), nil
}

func truthyFlag(raw any) bool {
	switch strings.ToLower(jsonval.Strip(strOr(raw))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func first(query map[string][]string, keys ...string) string {
	for _, k := range keys {
		if vals := query[k]; len(vals) > 0 && vals[0] != "" {
			return vals[0]
		}
	}
	return ""
}

func parseALPN(raw any) []string {
	out := []string{}
	if list, ok := raw.([]any); ok {
		for _, a := range list {
			if s := jsonval.Strip(pyStr(a)); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	if list, ok := raw.([]string); ok {
		for _, a := range list {
			if s := jsonval.Strip(a); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	for _, a := range strings.Split(strOr(raw), ",") {
		if s := jsonval.Strip(a); s != "" {
			out = append(out, s)
		}
	}
	return out
}

type tlsOpts struct {
	enabled     bool
	sni         string
	insecure    bool
	alpn        []string
	fingerprint string
	realityPBK  string
	realitySID  string
}

func makeTLS(o tlsOpts) map[string]any {
	if !o.enabled {
		return nil
	}
	tls := map[string]any{"enabled": true}
	if o.sni != "" {
		tls["server_name"] = o.sni
	}
	if o.insecure {
		tls["insecure"] = true
	}
	if len(o.alpn) > 0 {
		tls["alpn"] = o.alpn
	}
	fp := o.fingerprint
	if o.realityPBK != "" {
		tls["reality"] = map[string]any{"enabled": true, "public_key": o.realityPBK, "short_id": o.realitySID}
		if fp == "" {
			fp = "chrome"
		}
	}
	if fp != "" {
		tls["utls"] = map[string]any{"enabled": true, "fingerprint": fp}
	}
	return tls
}

func splitHosts(host string) []string {
	out := []string{}
	for _, h := range strings.Split(host, ",") {
		if h = jsonval.Strip(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

func makeTransport(net, host, path, service, headerType string) (map[string]any, error) {
	if net == "" {
		net = "tcp"
	}
	net = strings.ToLower(jsonval.Strip(net))
	switch net {
	case "", "tcp", "raw", "none":
		if headerType == "http" {
			out := map[string]any{"type": "http"}
			if host != "" {
				out["host"] = splitHosts(host)
			}
			if path != "" {
				out["path"] = path
			}
			return out, nil
		}
		return nil, nil
	case "ws":
		if path == "" {
			path = "/"
		}
		out := map[string]any{"type": "ws", "path": path}
		if m := edSearchRE.FindStringSubmatch(path); m != nil {
			p := edSearchRE.ReplaceAllString(path, "")
			if p == "" {
				p = "/"
			}
			out["path"] = p
			ed, err := pyInt(m[1])
			if err != nil {
				return nil, err
			}
			out["max_early_data"] = ed
			out["early_data_header_name"] = "Sec-WebSocket-Protocol"
		}
		if host != "" {
			out["headers"] = map[string]any{"Host": host}
		}
		return out, nil
	case "grpc":
		if service == "" {
			service = path
		}
		return map[string]any{"type": "grpc", "service_name": service}, nil
	case "h2", "http":
		out := map[string]any{"type": "http"}
		if host != "" {
			out["host"] = splitHosts(host)
		}
		if path != "" {
			out["path"] = path
		}
		return out, nil
	case "httpupgrade":
		if path == "" {
			path = "/"
		}
		out := map[string]any{"type": "httpupgrade", "path": path}
		if host != "" {
			out["host"] = host
		}
		return out, nil
	}
	return nil, parseErr("transport '%s' is not supported by sing-box", net)
}

// isEmptyVal is `val in (None, "", [], {})`.
func isEmptyVal(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []string:
		return len(x) == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// with is _with: set the keys whose values are not empty. Pairs are key, value, key, value...
func with(out map[string]any, kv ...any) map[string]any {
	for i := 0; i+1 < len(kv); i += 2 {
		if !isEmptyVal(kv[i+1]) {
			out[kv[i].(string)] = kv[i+1]
		}
	}
	return out
}

// ------------------------------------------------------------------ share links

type linkParts struct {
	parts pyurl.Parts
	query map[string][]string
	name  string
}

// checkNetloc reproduces the ValueError urlsplit raises for bad bracketed hosts.
func checkNetloc(netloc string) error {
	ob, cb := strings.Contains(netloc, "["), strings.Contains(netloc, "]")
	if ob != cb {
		return errMalformed // Invalid IPv6 URL
	}
	if ob {
		_, after, _ := strings.Cut(netloc, "[")
		host, _, _ := strings.Cut(after, "]")
		if strings.HasPrefix(host, "v") {
			if !ipvFutureRE.MatchString(host) {
				return errMalformed
			}
		} else if a, err := netip.ParseAddr(host); err != nil || !a.Is6() {
			return errMalformed
		}
	}
	return nil
}

func splitLink(link string) (linkParts, error) {
	p := pyurl.Split(link)
	if err := checkNetloc(p.Netloc); err != nil {
		return linkParts{}, err
	}
	return linkParts{parts: p, query: parseQS(p.Query, true), name: pyUnquote(p.Fragment)}, nil
}

func hostPort(netloc string) (string, string) {
	hp := netloc
	if i := strings.LastIndex(hp, "@"); i >= 0 {
		hp = hp[i+1:]
	}
	if strings.HasPrefix(hp, "[") {
		host, rest, _ := strings.Cut(hp[1:], "]")
		return host, strings.TrimLeft(rest, ":")
	}
	if i := strings.LastIndex(hp, ":"); i >= 0 {
		return hp[:i], hp[i+1:]
	}
	return "", hp
}

func ParseSS(link string) (ParsedNode, error) {
	body := link[len("ss://"):]
	body, frag, _ := strings.Cut(body, "#")
	name := pyUnquote(frag)
	body, queryRaw, _ := strings.Cut(body, "?")
	body = strings.TrimRight(body, "/")
	if !strings.Contains(body, "@") {
		decoded, ok := tryB64Text(body)
		if !ok || decoded == "" || !strings.Contains(decoded, "@") {
			return ParsedNode{}, parseErr("malformed ss link")
		}
		body = decoded
	}
	i := strings.LastIndex(body, "@")
	userinfo, hp := pyUnquote(body[:i]), body[i+1:]
	if !strings.Contains(userinfo, ":") {
		decoded, ok := tryB64Text(userinfo)
		if !ok || decoded == "" || !strings.Contains(decoded, ":") {
			return ParsedNode{}, parseErr("malformed ss credentials")
		}
		userinfo = decoded
	}
	method, password, _ := strings.Cut(userinfo, ":")
	method = strings.ToLower(jsonval.Strip(method))
	if !SSMethods[method] {
		return ParsedNode{}, parseErr("unsupported ss method '%s'", method)
	}
	host, port := hostPort(hp)
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	sport, err := parsePort(port)
	if err != nil {
		return ParsedNode{}, err
	}
	out := map[string]any{
		"type": "shadowsocks", "server": server, "server_port": sport, "method": method, "password": password,
	}
	if pluginRaw := first(parseQS(queryRaw, false), "plugin"); pluginRaw != "" {
		plugin, opts, _ := strings.Cut(pyUnquote(pluginRaw), ";")
		if plugin == "simple-obfs" || plugin == "obfs" {
			plugin = "obfs-local"
		}
		if plugin != "obfs-local" && plugin != "v2ray-plugin" {
			return ParsedNode{}, parseErr("ss plugin '%s' is not supported", plugin)
		}
		out["plugin"] = plugin
		if opts != "" {
			out["plugin_opts"] = opts
		}
	}
	return ParsedNode{Name: name, Outbound: out}, nil
}

func ParseVmess(link string) (ParsedNode, error) {
	raw, _, _ := strings.Cut(link[len("vmess://"):], "#")
	text, ok := tryB64Text(raw)
	if !ok || text == "" {
		return ParsedNode{}, parseErr("vmess link is not base64 JSON")
	}
	v, err := decodeJSON(text)
	if err != nil {
		return ParsedNode{}, parseErr("vmess link is not base64 JSON")
	}
	cfg, ok := asMap(v)
	if !ok {
		return ParsedNode{}, parseErr("vmess link is not base64 JSON")
	}
	hostHeader := strOr(cfg["host"])
	server, err := parseHost(cfg["add"])
	if err != nil {
		return ParsedNode{}, err
	}
	port, err := parsePort(cfg["port"])
	if err != nil {
		return ParsedNode{}, err
	}
	security := "auto"
	if jsonval.Bool(cfg["scy"]) {
		security = pyStr(cfg["scy"])
	}
	aidRaw := "0"
	if jsonval.Bool(cfg["aid"]) {
		aidRaw = pyStr(cfg["aid"])
	}
	alterID := 0
	if aidRaw != "" {
		if alterID, err = pyInt(aidRaw); err != nil {
			return ParsedNode{}, err
		}
	}
	out := map[string]any{
		"type":        "vmess",
		"server":      server,
		"server_port": port,
		"uuid":        jsonval.Strip(strOr(cfg["id"])),
		"security":    security,
		"alter_id":    alterID,
	}
	if out["uuid"] == "" {
		return ParsedNode{}, parseErr("vmess uuid missing")
	}
	tlsMode := strings.ToLower(strOr(cfg["tls"]))
	tlsOn := tlsMode == "tls" || tlsMode == "1" || tlsMode == "true"
	sni := strOr(cfg["sni"])
	if sni == "" {
		sni, _, _ = strings.Cut(hostHeader, ",")
	}
	tls := makeTLS(tlsOpts{
		enabled:     tlsOn,
		sni:         sni,
		insecure:    truthyFlag(jsonval.Or(cfg["allowInsecure"], cfg["skip-cert-verify"])),
		alpn:        parseALPN(cfg["alpn"]),
		fingerprint: strOr(cfg["fp"]),
	})
	net := "tcp"
	if jsonval.Bool(cfg["net"]) {
		net = pyStr(cfg["net"])
	}
	transport, err := makeTransport(net, hostHeader, strOr(cfg["path"]), strOr(cfg["path"]), strOr(cfg["type"]))
	if err != nil {
		return ParsedNode{}, err
	}
	with(out, "tls", tls, "transport", transport)
	return ParsedNode{Name: strOr(cfg["ps"]), Outbound: out}, nil
}

func parseVLike(link, kind string) (ParsedNode, error) {
	lp, err := splitLink(link)
	if err != nil {
		return ParsedNode{}, err
	}
	q := lp.query
	host, port := hostPort(lp.parts.Netloc)
	user, _ := lp.parts.Username()
	secret := pyUnquote(user)
	if secret == "" {
		return ParsedNode{}, parseErr("%s credentials missing", kind)
	}
	security := strings.ToLower(first(q, "security"))
	tlsOn := security == "tls" || security == "reality" || security == "xtls" || (kind == "trojan" && security != "none")
	o := tlsOpts{
		enabled:     tlsOn,
		insecure:    truthyFlag(first(q, "allowInsecure", "insecure", "allow_insecure")),
		alpn:        parseALPN(first(q, "alpn")),
		fingerprint: first(q, "fp"),
	}
	if tlsOn {
		o.sni = first(q, "sni", "peer", "host")
	}
	if security == "reality" {
		o.realityPBK, o.realitySID = first(q, "pbk"), first(q, "sid")
	}
	tls := makeTLS(o)
	net := first(q, "type", "network")
	if net == "" {
		net = "tcp"
	}
	transport, err := makeTransport(net, first(q, "host"), first(q, "path"),
		first(q, "serviceName", "service_name"), first(q, "headerType"))
	if err != nil {
		return ParsedNode{}, err
	}
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	sport, err := parsePort(port)
	if err != nil {
		return ParsedNode{}, err
	}
	out := map[string]any{"type": kind, "server": server, "server_port": sport}
	if kind == "vless" {
		out["uuid"] = secret
		if flow := first(q, "flow"); flow != "" {
			out["flow"] = flow
		}
		out["packet_encoding"] = "xudp"
	} else {
		out["password"] = secret
	}
	with(out, "tls", tls, "transport", transport)
	return ParsedNode{Name: lp.name, Outbound: out}, nil
}

func ParseHysteria2(link string) (ParsedNode, error) {
	lp, err := splitLink(link)
	if err != nil {
		return ParsedNode{}, err
	}
	q := lp.query
	user, _ := lp.parts.Username()
	password := pyUnquote(user)
	if pw, _ := lp.parts.Password(); pw != "" {
		password = password + ":" + pyUnquote(pw)
	}
	hp := lp.parts.Netloc
	if i := strings.LastIndex(hp, "@"); i >= 0 {
		hp = hp[i+1:]
	}
	host, portRaw := hostPort(hp)
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	out := map[string]any{"type": "hysteria2", "server": server}
	mport := first(q, "mport")
	if strings.ContainsAny(portRaw, ",-") {
		if mport == "" {
			mport = portRaw
		}
		portRaw = portRaw[:strings.IndexAny(portRaw, ",-")]
	}
	if out["server_port"], err = parsePort(portRaw); err != nil {
		return ParsedNode{}, err
	}
	if mport != "" {
		ports := []string{}
		for _, r := range strings.Split(mport, ",") {
			if r = jsonval.Strip(r); r == "" {
				continue
			}
			r = strings.ReplaceAll(r, "-", ":")
			if !strings.Contains(r, ":") {
				r = r + ":" + r
			}
			ports = append(ports, r)
		}
		out["server_ports"] = ports
	}
	if password != "" {
		out["password"] = password
	}
	if obfs := first(q, "obfs"); obfs != "" && obfs != "none" {
		out["obfs"] = map[string]any{"type": obfs, "password": first(q, "obfs-password", "obfs_password")}
	}
	out["tls"] = makeTLS(tlsOpts{
		enabled:  true,
		sni:      first(q, "sni", "peer"),
		insecure: truthyFlag(first(q, "insecure", "allowInsecure")),
		alpn:     parseALPN(first(q, "alpn")),
	})
	return ParsedNode{Name: lp.name, Outbound: out}, nil
}

func ParseTUIC(link string) (ParsedNode, error) {
	lp, err := splitLink(link)
	if err != nil {
		return ParsedNode{}, err
	}
	q := lp.query
	host, port := hostPort(lp.parts.Netloc)
	user, _ := lp.parts.Username()
	uuid := pyUnquote(user)
	if uuid == "" {
		return ParsedNode{}, parseErr("tuic uuid missing")
	}
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	sport, err := parsePort(port)
	if err != nil {
		return ParsedNode{}, err
	}
	pw, _ := lp.parts.Password()
	out := map[string]any{"type": "tuic", "server": server, "server_port": sport, "uuid": uuid, "password": pyUnquote(pw)}
	with(out,
		"congestion_control", first(q, "congestion_control", "congestion-control"),
		"udp_relay_mode", first(q, "udp_relay_mode", "udp-relay-mode"))
	alpn := parseALPN(first(q, "alpn"))
	if len(alpn) == 0 {
		alpn = []string{"h3"}
	}
	out["tls"] = makeTLS(tlsOpts{
		enabled:  true,
		sni:      first(q, "sni"),
		insecure: truthyFlag(first(q, "allow_insecure", "allowInsecure", "insecure")),
		alpn:     alpn,
	})
	return ParsedNode{Name: lp.name, Outbound: out}, nil
}

func ParseAnyTLS(link string) (ParsedNode, error) {
	lp, err := splitLink(link)
	if err != nil {
		return ParsedNode{}, err
	}
	q := lp.query
	host, port := hostPort(lp.parts.Netloc)
	user, _ := lp.parts.Username()
	password := pyUnquote(user)
	if password == "" {
		return ParsedNode{}, parseErr("anytls password missing")
	}
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	sport, err := parsePort(port)
	if err != nil {
		return ParsedNode{}, err
	}
	out := map[string]any{"type": "anytls", "server": server, "server_port": sport, "password": password}
	out["tls"] = makeTLS(tlsOpts{
		enabled:     true,
		sni:         first(q, "sni", "peer"),
		insecure:    truthyFlag(first(q, "insecure", "allowInsecure")),
		alpn:        parseALPN(first(q, "alpn")),
		fingerprint: first(q, "fp"),
	})
	return ParsedNode{Name: lp.name, Outbound: out}, nil
}

func ParseSocksHTTP(link string) (ParsedNode, error) {
	lp, err := splitLink(link)
	if err != nil {
		return ParsedNode{}, err
	}
	scheme := strings.ToLower(lp.parts.Scheme)
	host, port := hostPort(lp.parts.Netloc)
	rawUser, _ := lp.parts.Username()
	rawPw, hasPw := lp.parts.Password()
	user, password := pyUnquote(rawUser), pyUnquote(rawPw)
	if user != "" && !hasPw {
		// v2rayN writes socks://base64(user:pass)@host:port
		if decoded, ok := tryB64Text(user); ok && strings.Contains(decoded, ":") {
			user, password, _ = strings.Cut(decoded, ":")
		}
	}
	server, err := parseHost(host)
	if err != nil {
		return ParsedNode{}, err
	}
	sport, err := parsePort(port)
	if err != nil {
		return ParsedNode{}, err
	}
	var out map[string]any
	switch scheme {
	case "socks", "socks5", "socks5h":
		out = map[string]any{"type": "socks", "server": server, "server_port": sport, "version": "5"}
	default:
		out = map[string]any{"type": "http", "server": server, "server_port": sport}
		if scheme == "https" {
			out["tls"] = map[string]any{"enabled": true, "server_name": host}
		}
	}
	with(out, "username", user, "password", password)
	return ParsedNode{Name: lp.name, Outbound: out}, nil
}

var linkParsers = map[string]func(string) (ParsedNode, error){
	"ss":        ParseSS,
	"vmess":     ParseVmess,
	"vless":     func(l string) (ParsedNode, error) { return parseVLike(l, "vless") },
	"trojan":    func(l string) (ParsedNode, error) { return parseVLike(l, "trojan") },
	"hysteria2": ParseHysteria2,
	"hy2":       ParseHysteria2,
	"tuic":      ParseTUIC,
	"anytls":    ParseAnyTLS,
	"socks":     ParseSocksHTTP,
	"socks5":    ParseSocksHTTP,
	"socks5h":   ParseSocksHTTP,
	"http":      ParseSocksHTTP,
	"https":     ParseSocksHTTP,
}

// ParseLink parses one share link.
func ParseLink(link string) (ParsedNode, error) {
	scheme := ""
	if i := strings.Index(link, "://"); i >= 0 {
		scheme = strings.ToLower(link[:i])
	}
	if UnsupportedSchemes[scheme] {
		return ParsedNode{}, parseErr("%s links are not supported", scheme)
	}
	parser := linkParsers[scheme]
	if parser == nil {
		return ParsedNode{}, parseErr("unknown link scheme")
	}
	node, err := parser(link)
	if err != nil {
		return ParsedNode{}, err
	}
	return finish(node), nil
}

// ------------------------------------------------------------------ Clash YAML

// optMap is `p.get(key) or {}` followed by attribute access: a truthy non-dict is an error.
func optMap(v any) (map[string]any, error) {
	if !jsonval.Bool(v) {
		return map[string]any{}, nil
	}
	m, ok := asMap(v)
	if !ok {
		return nil, errMalformed
	}
	return m, nil
}

func clashTLS(p map[string]any, force bool) map[string]any {
	reality, ok := asMap(p["reality-opts"])
	if !ok {
		reality = map[string]any{}
	}
	return makeTLS(tlsOpts{
		enabled:     force || jsonval.Bool(p["tls"]),
		sni:         strOr(jsonval.Or(p["servername"], p["sni"])),
		insecure:    jsonval.Bool(p["skip-cert-verify"]),
		alpn:        parseALPN(p["alpn"]),
		fingerprint: strOr(p["client-fingerprint"]),
		realityPBK:  strOr(reality["public-key"]),
		realitySID:  strOr(reality["short-id"]),
	})
}

func clashTransport(p map[string]any) (map[string]any, error) {
	net := "tcp"
	if jsonval.Bool(p["network"]) {
		net = pyStr(p["network"])
	}
	switch net {
	case "ws":
		opts, err := optMap(p["ws-opts"])
		if err != nil {
			return nil, err
		}
		headers, err := optMap(opts["headers"])
		if err != nil {
			return nil, err
		}
		path := "/"
		if jsonval.Bool(opts["path"]) {
			path = pyStr(opts["path"])
		}
		out, err := makeTransport("ws", strOr(jsonval.Or(headers["Host"], headers["host"])), path, "", "")
		if err != nil {
			return nil, err
		}
		if out != nil && jsonval.Bool(opts["max-early-data"]) {
			ed, err := pyInt(opts["max-early-data"])
			if err != nil {
				return nil, err
			}
			out["max_early_data"] = ed
			name := "Sec-WebSocket-Protocol"
			if jsonval.Bool(opts["early-data-header-name"]) {
				name = pyStr(opts["early-data-header-name"])
			}
			out["early_data_header_name"] = name
		}
		return out, nil
	case "grpc":
		opts, err := optMap(p["grpc-opts"])
		if err != nil {
			return nil, err
		}
		return makeTransport("grpc", "", "", strOr(opts["grpc-service-name"]), "")
	case "h2", "http":
		opts, err := optMap(p[net+"-opts"])
		if err != nil {
			return nil, err
		}
		hosts := jsonval.Or(opts["host"], []any{})
		path := jsonval.Or(opts["path"], "")
		if list, ok := path.([]any); ok {
			if len(list) > 0 {
				path = list[0]
			} else {
				path = ""
			}
		}
		var host string
		if list, ok := hosts.([]any); ok {
			parts := make([]string, len(list))
			for i, h := range list {
				s, ok := h.(string)
				if !ok {
					return nil, errMalformed // TypeError: sequence item: expected str instance
				}
				parts[i] = s
			}
			host = strings.Join(parts, ",")
		} else {
			host = pyStr(hosts)
		}
		return makeTransport("h2", host, pyStr(path), "", "")
	}
	return makeTransport(net, "", "", "", "")
}

// optStr is f"{opts.get(key, def)}".
func optStr(opts map[string]any, key, def string) string {
	if v, ok := opts[key]; ok {
		return pyStr(v)
	}
	return def
}

// ParseClashProxy converts one Clash/Mihomo proxy mapping.
func ParseClashProxy(p map[string]any) (ParsedNode, error) {
	kind := strings.ToLower(strOr(p["type"]))
	name := strOr(p["name"])
	server, err := parseHost(p["server"])
	if err != nil {
		return ParsedNode{}, err
	}
	port, err := parsePort(p["port"])
	if err != nil {
		return ParsedNode{}, err
	}
	base := func(t string) map[string]any {
		return map[string]any{"type": t, "server": server, "server_port": port}
	}
	var out map[string]any
	switch kind {
	case "ss":
		method := strings.ToLower(strOr(p["cipher"]))
		if !SSMethods[method] {
			return ParsedNode{}, parseErr("unsupported ss method '%s'", method)
		}
		out = base("shadowsocks")
		out["method"] = method
		out["password"] = strOr(p["password"])
		if plugin := strOr(p["plugin"]); plugin != "" {
			opts, err := optMap(p["plugin-opts"])
			if err != nil {
				return ParsedNode{}, err
			}
			switch plugin {
			case "obfs":
				out["plugin"] = "obfs-local"
				parts := []string{"obfs=" + optStr(opts, "mode", "http")}
				if jsonval.Bool(opts["host"]) {
					parts = append(parts, "obfs-host="+pyStr(opts["host"]))
				}
				out["plugin_opts"] = strings.Join(parts, ";")
			case "v2ray-plugin":
				out["plugin"] = "v2ray-plugin"
				parts := []string{"mode=" + optStr(opts, "mode", "websocket")}
				if jsonval.Bool(opts["tls"]) {
					parts = append(parts, "tls")
				}
				if jsonval.Bool(opts["host"]) {
					parts = append(parts, "host="+pyStr(opts["host"]))
				}
				if jsonval.Bool(opts["path"]) {
					parts = append(parts, "path="+pyStr(opts["path"]))
				}
				out["plugin_opts"] = strings.Join(parts, ";")
			default:
				return ParsedNode{}, parseErr("ss plugin '%s' is not supported", plugin)
			}
		}
	case "vmess":
		security := "auto"
		if jsonval.Bool(p["cipher"]) {
			security = pyStr(p["cipher"])
		}
		aid, err := pyInt(jsonval.Or(p["alterId"], 0))
		if err != nil {
			return ParsedNode{}, err
		}
		out = base("vmess")
		out["uuid"] = strOr(p["uuid"])
		out["security"] = security
		out["alter_id"] = aid
		transport, err := clashTransport(p)
		if err != nil {
			return ParsedNode{}, err
		}
		with(out, "tls", clashTLS(p, false), "transport", transport)
	case "vless":
		out = base("vless")
		out["uuid"] = strOr(p["uuid"])
		out["packet_encoding"] = "xudp"
		tls := clashTLS(p, false)
		transport, err := clashTransport(p)
		if err != nil {
			return ParsedNode{}, err
		}
		with(out, "flow", strOr(p["flow"]), "tls", tls, "transport", transport)
	case "trojan":
		out = base("trojan")
		out["password"] = strOr(p["password"])
		q := make(map[string]any, len(p)+1)
		for k, v := range p {
			q[k] = v
		}
		q["servername"] = jsonval.Or(p["sni"], p["servername"])
		tls := clashTLS(q, true)
		transport, err := clashTransport(p)
		if err != nil {
			return ParsedNode{}, err
		}
		with(out, "tls", tls, "transport", transport)
	case "hysteria2", "hy2":
		out = base("hysteria2")
		with(out, "password", strOr(jsonval.Or(p["password"], p["auth"])))
		if jsonval.Bool(p["ports"]) {
			ports := []string{}
			for _, r := range strings.Split(pyStr(p["ports"]), ",") {
				if r = jsonval.Strip(r); r != "" {
					ports = append(ports, strings.ReplaceAll(r, "-", ":"))
				}
			}
			out["server_ports"] = ports
		}
		if jsonval.Bool(p["obfs"]) {
			out["obfs"] = map[string]any{"type": pyStr(p["obfs"]), "password": strOr(p["obfs-password"])}
		}
		out["tls"] = clashTLS(p, true)
	case "tuic":
		out = base("tuic")
		out["uuid"] = strOr(p["uuid"])
		out["password"] = strOr(p["password"])
		with(out, "congestion_control", strOr(p["congestion-controller"]),
			"udp_relay_mode", strOr(p["udp-relay-mode"]))
		q := make(map[string]any, len(p)+1)
		for k, v := range p {
			q[k] = v
		}
		q["alpn"] = jsonval.Or(p["alpn"], []any{"h3"})
		out["tls"] = clashTLS(q, true)
	case "anytls":
		out = base("anytls")
		out["password"] = strOr(p["password"])
		out["tls"] = clashTLS(p, true)
	case "socks5", "socks":
		out = base("socks")
		out["version"] = "5"
		with(out, "username", strOr(p["username"]), "password", strOr(p["password"]), "tls", clashTLS(p, false))
	case "http":
		out = base("http")
		with(out, "username", strOr(p["username"]), "password", strOr(p["password"]), "tls", clashTLS(p, false))
	default:
		return ParsedNode{}, parseErr("clash type '%s' is not supported", kind)
	}
	return finish(ParsedNode{Name: name, Outbound: out}), nil
}

// ------------------------------------------------------------------ sing-box JSON

// ParseSingboxOutbound keeps a sing-box outbound minus the fields that tie it to its old config.
func ParseSingboxOutbound(ob map[string]any) (ParsedNode, error) {
	kind := strOr(ob["type"])
	if !isSupportedType(kind) {
		return ParsedNode{}, parseErr("outbound type '%s' is skipped", kind)
	}
	out := map[string]any{}
	for k, v := range ob {
		switch k {
		case "tag", "detour", "domain_resolver", "bind_interface":
			continue
		}
		out[k] = v
	}
	server, err := parseHost(out["server"])
	if err != nil {
		return ParsedNode{}, err
	}
	out["server"] = server
	port, err := parsePort(out["server_port"])
	if err != nil {
		return ParsedNode{}, err
	}
	out["server_port"] = port
	return finish(ParsedNode{Name: strOr(ob["tag"]), Outbound: out}), nil
}

// ------------------------------------------------------------------ entry points

func finish(node ParsedNode) ParsedNode {
	ob := make(map[string]any, len(node.Outbound))
	for k, v := range node.Outbound {
		if v == nil {
			continue
		}
		if m, ok := v.(map[string]any); ok && m == nil {
			continue
		}
		ob[k] = v
	}
	node.Outbound = ob
	node.Name = CleanName(node.Name, fmt.Sprintf("%s %s:%s", pyStr(ob["type"]), pyStr(ob["server"]), pyStr(ob["server_port"])))
	return node
}

// NodeKey is a stable identity for de-duplication: everything that changes where and how we
// connect (sha256 of the outbound as json.dumps(sort_keys=True, separators=(",", ":"),
// ensure_ascii=False)).
func NodeKey(outbound map[string]any) string {
	sum := sha256.Sum256(canonicalJSON(outbound))
	return hex.EncodeToString(sum[:])
}

func collect[T any](result *ParseResult, make func(T) (ParsedNode, error), items []T) {
	for _, item := range items {
		node, err := safeMake(make, item)
		if err != nil {
			var pe *ParseError
			if errors.As(err, &pe) {
				result.Skipped = append(result.Skipped, pe.Msg)
			} else {
				result.Skipped = append(result.Skipped, "malformed entry")
			}
			continue
		}
		if InfoNodeRE.MatchString(node.Name) {
			result.InfoNodes++
			continue
		}
		result.Nodes = append(result.Nodes, node)
	}
}

// safeMake turns a runtime panic on odd input into "malformed entry", like Python's broad except.
func safeMake[T any](make func(T) (ParsedNode, error), item T) (node ParsedNode, err error) {
	defer func() {
		if r := recover(); r != nil {
			node, err = ParsedNode{}, errMalformed
		}
	}()
	return make(item)
}

func parseLinks(text string) []string {
	var out []string
	for _, ln := range jsonval.SplitLines(text) {
		if s := jsonval.Strip(ln); strings.Contains(s, "://") {
			out = append(out, s)
		}
	}
	return out
}

// ParseSubscription parses any supported subscription format; it never fails on bad entries,
// only on empty or unrecognisable input.
func ParseSubscription(text string) (*ParseResult, error) {
	result := &ParseResult{Nodes: []ParsedNode{}, Skipped: []string{}}
	body := strings.TrimLeft(jsonval.Strip(text), "\ufeff")
	if body == "" {
		return nil, parseErr("subscription is empty")
	}

	if strings.HasPrefix(body, "{") {
		if data, err := decodeJSON(body); err == nil {
			if m, ok := asMap(data); ok {
				if list, ok := m["outbounds"].([]any); ok {
					result.Fmt = "sing-box"
					var obs []map[string]any
					for _, o := range list {
						if om, ok := asMap(o); ok {
							if t, ok := om["type"].(string); ok && isSupportedType(t) {
								obs = append(obs, om)
							}
						}
					}
					collect(result, ParseSingboxOutbound, obs)
					return result, nil
				}
			}
		}
	}

	if proxiesRE.MatchString(body) {
		data, err := yamlSafeLoad(body)
		if err != nil {
			return nil, parseErr("invalid Clash YAML")
		}
		if m, ok := asMap(data); ok {
			if proxies, ok := m["proxies"].([]any); ok {
				result.Fmt = "clash"
				var items []map[string]any
				for _, p := range proxies {
					if pm, ok := asMap(p); ok {
						items = append(items, pm)
					}
				}
				collect(result, ParseClashProxy, items)
				return result, nil
			}
		}
	}

	links := parseLinks(body)
	if len(links) == 0 {
		if decoded, ok := tryB64Text(body); ok && decoded != "" {
			links = parseLinks(decoded)
			result.Fmt = "base64"
		}
	} else {
		result.Fmt = "links"
	}
	if len(links) == 0 {
		return nil, parseErr("no share links, Clash proxies or sing-box outbounds found")
	}
	collect(result, ParseLink, links)
	return result, nil
}

// ParseUserinfoHeader parses "subscription-userinfo: upload=1; download=2; total=3; expire=4".
func ParseUserinfoHeader(raw string) map[string]int {
	out := map[string]int{}
	for _, part := range strings.Split(raw, ";") {
		key, val, _ := strings.Cut(jsonval.Strip(part), "=")
		switch key {
		case "upload", "download", "total", "expire":
		default:
			continue
		}
		f, err := strconv.ParseFloat(jsonval.Strip(strings.ReplaceAll(val, "_", "")), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || strings.ContainsAny(val, "xXpP") {
			// TODO(port): Python's int(float("inf")) raises OverflowError; here the field is skipped.
			continue
		}
		out[key] = int(f)
	}
	return out
}

// ------------------------------------------------------------------ YAML (PyYAML safe_load)

// yamlSafeLoad decodes YAML into map[string]any/[]any/scalars the way yaml.safe_load does for
// the shapes a Clash config uses: duplicate keys keep the last value, "<<" merge keys are
// applied, and YAML 1.1 booleans (yes/no/on/off) are booleans.
// TODO(port): other YAML 1.1 scalar forms (0777 octal, sexagesimal, timestamps) follow yaml.v3.
func yamlSafeLoad(text string) (any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	d := &yamlDecoder{memo: map[*yaml.Node]yamlMemo{}}
	v, _, err := d.value(&doc, 0)
	return v, err
}

// maxYAMLWeight caps the decoded document's size counted as if every alias were expanded (one
// unit per node). yaml.v3's alias-ratio guard does not apply when decoding into yaml.Node, so
// without this cap a "billion laughs" document would be expanded (or, with sharing, walked by
// later stages) exponentially.
const maxYAMLWeight = 4_000_000

var errYAMLTooLarge = errors.New("YAML document too large after alias expansion")

type yamlMemo struct {
	v      any
	weight int
}

// yamlDecoder builds each anchored node once and shares the value between its aliases, as
// PyYAML does. weight counts nodes as if aliases were expanded.
type yamlDecoder struct {
	memo   map[*yaml.Node]yamlMemo
	weight int
}

var yaml11Bools = map[string]bool{
	"yes": true, "Yes": true, "YES": true, "on": true, "On": true, "ON": true,
	"no": false, "No": false, "NO": false, "off": false, "Off": false, "OFF": false,
}

// value decodes n and returns its value and expanded weight.
func (d *yamlDecoder) value(n *yaml.Node, depth int) (any, int, error) {
	if depth > 200 {
		return nil, 0, errors.New("YAML nesting too deep")
	}
	if n.Kind == yaml.AliasNode {
		m, ok := d.memo[n.Alias]
		if !ok {
			v, w, err := d.value(n.Alias, depth+1)
			if err != nil {
				return nil, 0, err
			}
			m = yamlMemo{v, w}
		}
		d.weight += m.weight
		if d.weight > maxYAMLWeight {
			return nil, 0, errYAMLTooLarge
		}
		return m.v, m.weight, nil
	}
	if m, ok := d.memo[n]; ok {
		return m.v, m.weight, nil
	}
	d.weight++
	if d.weight > maxYAMLWeight {
		return nil, 0, errYAMLTooLarge
	}
	v, w, err := d.build(n, depth)
	if err != nil {
		return nil, 0, err
	}
	w++
	if n.Anchor != "" {
		d.memo[n] = yamlMemo{v, w}
	}
	return v, w, nil
}

// build decodes a non-alias node; the returned weight is that of its children.
func (d *yamlDecoder) build(n *yaml.Node, depth int) (any, int, error) {
	weight := 0
	child := func(c *yaml.Node) (any, error) {
		v, w, err := d.value(c, depth+1)
		weight += w
		return v, err
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, 0, nil
		}
		v, err := child(n.Content[0])
		return v, weight, err
	case yaml.ScalarNode:
		if n.Style == 0 && n.ShortTag() == "!!str" {
			if b, ok := yaml11Bools[n.Value]; ok {
				return b, 0, nil
			}
		}
		var v any
		if err := n.Decode(&v); err != nil {
			return nil, 0, err
		}
		return v, 0, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := child(c)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, v)
		}
		return out, weight, nil
	case yaml.MappingNode:
		out := map[string]any{}
		merged := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, vn := n.Content[i], n.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.ShortTag() == "!!merge" {
				v, err := child(vn)
				if err != nil {
					return nil, 0, err
				}
				var srcs []any
				if list, ok := v.([]any); ok {
					srcs = list
				} else {
					srcs = []any{v}
				}
				// Earlier sources win in a merge sequence.
				for j := len(srcs) - 1; j >= 0; j-- {
					if m, ok := asMap(srcs[j]); ok {
						for mk, mv := range m {
							merged[mk] = mv
						}
					}
				}
				continue
			}
			kv, err := child(k)
			if err != nil {
				return nil, 0, err
			}
			v, err := child(vn)
			if err != nil {
				return nil, 0, err
			}
			out[pyStr(kv)] = v
		}
		for mk, mv := range merged {
			if _, ok := out[mk]; !ok {
				out[mk] = mv
			}
		}
		return out, weight, nil
	}
	return nil, 0, nil
}

// sortedSet is sorted(set(items)).
func sortedSet(items []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
