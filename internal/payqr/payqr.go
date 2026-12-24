// Package payqr 提供纯本地支付二维码提取、规范化、URL 安全校验与 PNG 渲染能力。
//
// 所有二维码图片均在本地内存生成，绝不向任何第三方在线二维码服务发送支付链接。
package payqr

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/genguzzz/restockd/internal/domain"
)

const (
	// DefaultPNGSize 推送与下载使用的默认二维码边长（像素），兼顾清晰度与体积。
	DefaultPNGSize = 320
	// maxContentBytes 防止异常超长文本撑爆二维码编码与内存。
	maxContentBytes = 2048
)

var (
	// 支付宝原生扫码串：剔除引号、括号、逗号、分号、方括号与空白，避免吞并压缩 JS 相邻字符。
	alipayQRURLPattern  = regexp.MustCompile(`https?://qr\.alipay\.com/[A-Za-z0-9._~:/?#@!$&*+=%-]+`)
	alipaySchemePattern = regexp.MustCompile(`alipays://[A-Za-z0-9._~:/?#@!$&*+=%-]+`)
	// 支付宝+（Alipay+）动态付款码：扫码内容就是这串文本，不是网址（如 281666040090czES6Ig…）。
	alipayPlusCodePattern = regexp.MustCompile(`^28[0-9]{6}[0-9A-Za-z]{20,56}$`)
	// 微信支付原生扫码串：weixin://wxpay/... 或 weixin://wap/pay?...
	wechatSchemePattern = regexp.MustCompile(`weixin://(?:wxpay|wap/pay)[A-Za-z0-9._~:/?#@!$&*+=%-]+`)
	// JS 中明确的二维码字段/渲染调用
	jsQRCallPattern = regexp.MustCompile(`(?i)(?:makeCode|qrcode|qr_code|qrCodeUrl|code_url|codeUrl|qr_url|paymentUrl|payment_url)\s*[:=(]\s*["']([^"'\\]{10,1000})["']`)
	// HTML data-qr / data-qrcode / data-code-url 属性
	htmlDataQRPattern = regexp.MustCompile(`(?i)data-(?:qr|qrcode|code-url)\s*=\s*["']([^"']{10,1000})["']`)
	// 第三方聚合收银台二维码图片 src 中的目标 URL 参数（如 /wxcode.images?wxurl=http%3A%2F%2F...）
	imgQRParamPattern = regexp.MustCompile(`(?i)<img[^>]+src\s*=\s*["']([^"']*(?:wxcode|qrcode|qr\.php|qrimg)[^"']*[?&](?:wxurl|qrurl|url|text|data)=[^"']+)["']`)
	// 第三方收银台 JS 中明确给出的扫码直连地址（如 var scanUrl = 'https://.../pay/id/....html?go=1'）
	jsScanURLPattern = regexp.MustCompile(`(?i)\b(?:var|let|const)\s+(?:scanUrl|openUrl)\s*=\s*["'](https?://[^"'\\]{10,1000})["']`)
	// 第三方收银台剩余秒数倒计时（如 var remaining = parseInt('824', 10)）
	jsRemainingSecPattern = regexp.MustCompile(`(?i)\b(?:var|let|const)\s+(?:remaining|left)\s*=\s*parseInt\(\s*["'](\d{1,5})["']`)
	// 轻量中转页的 JS / meta 跳转链接
	jsLocationJumpPattern = regexp.MustCompile(`(?i)window\.location\.(?:replace|assign)\(\s*["'](https?://[^"'\\]{10,1000})["']\s*\)`)
	metaRefreshURLPattern = regexp.MustCompile(`(?i)<meta[^>]+http-equiv\s*=\s*["']?refresh["']?[^>]+content\s*=\s*["'][^"']*url\s*=\s*['"]?(https?://[^"'\s>]{10,1000})`)
	// 第三方聚合收银台 JS 出码 / onload 跳转链接（如 var url = "https://.../wxpay_pc.php?..." + getQrcode(url) / function pay(){ var _url = "..."; location.href=_url; }）
	jsQRVarURLPattern     = regexp.MustCompile(`(?i)\b(?:var|let|const)\s+(?:_?url|pay_?url)\s*=\s*["'](https?://[^"'\\]{10,1000})["']`)
	jsLocationHrefPattern = regexp.MustCompile(`(?i)(?:window\.)?location\.href\s*=\s*["'](https?://[^"'\\]{10,1000})["']`)
	bodyOnloadPayPattern  = regexp.MustCompile(`(?i)<body[^>]+onload\s*=\s*["']\s*pay\(\)\s*;?\s*["']`)
	jsPayFuncBlockPattern = regexp.MustCompile(`(?is)function\s+pay\s*\(\s*\)\s*\{([^}]+)\}`)
)

// EncodePNG 在本地内存将内容编码为 PNG 二维码字节（带标准白边）。
func EncodePNG(content string, size int) ([]byte, error) {
	cleaned, ok := SanitizeContent(content)
	if !ok {
		return nil, errors.New("payqr: invalid or empty qr content")
	}
	if size <= 0 {
		size = DefaultPNGSize
	}
	if size < 128 {
		size = 128
	}
	if size > 1024 {
		size = 1024
	}
	qr, err := qrcode.New(cleaned, qrcode.Medium)
	if err != nil {
		return nil, fmt.Errorf("payqr: encode: %w", err)
	}
	qr.DisableBorder = false
	png, err := qr.PNG(size)
	if err != nil {
		return nil, fmt.Errorf("payqr: png: %w", err)
	}
	return png, nil
}

// SanitizeContent 清洗并校验二维码内容：只接受合法的支付/网页协议且不含控制字符（仅做一次 HTML 反转义）。
func SanitizeContent(raw string) (string, bool) {
	if code := strings.TrimSpace(raw); alipayPlusCodePattern.MatchString(code) {
		return code, true
	}
	s, ok := cleanPayURL(raw)
	if !ok || len(s) > maxContentBytes {
		return "", false
	}
	return s, true
}

// cleanPayURL 清洗并校验协议，不限长度（付款链接可能超出二维码容量，但仍可点击打开）。
func cleanPayURL(raw string) (string, bool) {
	s := unescapeJSString(raw)
	s = strings.TrimSpace(unescapeEntities(s))
	s = strings.TrimRight(s, `"'\\);,>}]`)
	if s == "" {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		if parsed.Host == "" {
			return "", false
		}
		return s, true
	case "alipays", "weixin":
		return s, true
	default:
		return "", false
	}
}

// SanitizeHTTPURL 仅放行 http / https 网页链接（防 javascript: 等 Stored XSS）。
func SanitizeHTTPURL(raw string) string {
	cleaned, ok := cleanPayURL(raw)
	if !ok {
		return ""
	}
	parsed, err := url.Parse(cleaned)
	if err != nil || parsed.Host == "" {
		return ""
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return ""
	}
	return cleaned
}

// SanitizeDeepLink 仅放行 alipays / http / https 深链（防 javascript: 等 Stored XSS）。
func SanitizeDeepLink(raw string) string {
	cleaned, ok := SanitizeContent(raw)
	if !ok {
		return ""
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "alipays":
		return cleaned
	case "http", "https":
		if parsed.Host != "" {
			return cleaned
		}
	}
	return ""
}

// ValidateFetchURL 校验服务端即将抓取的收银台跳转链接，防止 SSRF 探测本机/内网/云元数据服务。
// 当 baseURL 本身位于本机环回测试地址时放行环回地址以支持本地 httptest。
func ValidateFetchURL(rawURL, baseURL string) (string, error) {
	cleaned := SanitizeHTTPURL(rawURL)
	if cleaned == "" {
		return "", errors.New("payqr: invalid http(s) target url")
	}
	parsed, err := url.Parse(cleaned)
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("payqr: invalid target host")
	}
	host := strings.ToLower(parsed.Hostname())
	allowLoopback := isLoopbackBase(baseURL)
	if isBlockedHost(host, allowLoopback) {
		return "", fmt.Errorf("payqr: blocked private or internal host %q", host)
	}
	return cleaned, nil
}

func isLoopbackBase(baseURL string) bool {
	if baseURL == "" {
		return false
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.IsLoopback()
	}
	return false
}

// 除 netip 自带的私网 / 链路本地判断外，还要拦截的保留网段：「本网络」、运营商级 NAT（含部分云的元数据地址）、
// 协议保留、性能测试、保留地址。
var reservedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// nat64Prefix NAT64 地址的后 4 字节是 IPv4 地址，按内嵌的地址判断。
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

func isBlockedHost(host string, allowLoopback bool) bool {
	host = strings.TrimSuffix(host, ".")
	if slices.Contains(strings.Split(host, "."), "") {
		return true // 空主机名或含空标签（a..b）
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return !allowLoopback
	}
	if strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".lan") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap().WithZone("")
		if nat64Prefix.Contains(ip) {
			raw := ip.As16()
			ip = netip.AddrFrom4([4]byte(raw[12:]))
		}
		if ip.IsLoopback() {
			return !allowLoopback
		}
		if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return true
		}
		return slices.ContainsFunc(reservedPrefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
	}
	// 不是标准 IP：单段主机名只会解析到内网；末段以数字开头的是 127.1、2130706433、0x7f.1 这类 IP 简写，域名后缀不会这样。
	dot := strings.LastIndexByte(host, '.')
	return dot < 0 || (host[dot+1] >= '0' && host[dot+1] <= '9')
}

// UpgradeSiteURL 站点是 https 而链接写成同主机的 http 时换成 https：两者端口不同，不换会被当成第三方。
func UpgradeSiteURL(rawURL, baseURL string) string {
	target, err1 := url.Parse(rawURL)
	base, err2 := url.Parse(baseURL)
	if err1 != nil || err2 != nil || !strings.EqualFold(base.Scheme, "https") || !strings.EqualFold(target.Scheme, "http") || (target.Port() != "" && target.Port() != "80") {
		return rawURL
	}
	upgraded := *target
	upgraded.Scheme, upgraded.Host = "https", target.Hostname()
	if !SameOrigin(upgraded.String(), baseURL) {
		return rawURL
	}
	return upgraded.String()
}

// AlipayDeepLink 为支付宝原生二维码构造移动端一键唤起链接。
func AlipayDeepLink(content string) string {
	cleaned, ok := SanitizeContent(content)
	if !ok {
		return ""
	}
	lower := strings.ToLower(cleaned)
	if strings.HasPrefix(lower, "alipays://") {
		return cleaned
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "qr.alipay.com" || hostMatchesDomain(host, "alipay.com") || hostMatchesDomain(host, "alipayplus.com") {
		return "alipays://platformapi/startapp?saId=10000007&qrcode=" + url.QueryEscape(cleaned)
	}
	return ""
}

// ExtractInterstitialRedirect 从轻量收银台中转页提取一次性 JS / meta 跳转地址。
// 仅在页面较短（< 8 KiB）时生效，避免误匹配正式二维码页里的移动端检测逻辑。
func ExtractInterstitialRedirect(body []byte) string {
	if len(body) == 0 || len(body) > 8192 {
		return ""
	}
	text := unescapeJSString(string(body))
	if m := jsLocationJumpPattern.FindStringSubmatch(text); m != nil {
		return SanitizeHTTPURL(unescapeEntities(m[1]))
	}
	if m := metaRefreshURLPattern.FindStringSubmatch(string(body)); m != nil {
		return SanitizeHTTPURL(unescapeEntities(m[1]))
	}
	return ""
}

// ExtractCashierNextURL 在已跨域离开商家站的第三方聚合收银台页面中，提取下一跳出码/跳转 URL
// （如短中转页的 location.replace、或聚合收银台的 onload="pay()" / getQrcode(url) 指向真实出码页）。
func ExtractCashierNextURL(body []byte, pageURL, baseURL string) string {
	if jump := ExtractInterstitialRedirect(body); jump != "" && isValidCashierNextURL(jump, pageURL, baseURL) {
		return jump
	}
	if len(body) == 0 || len(body) > 65536 || pageURL == "" || SameOrigin(pageURL, baseURL) {
		return ""
	}
	raw := string(body)
	text := unescapeJSString(raw)

	// 1. <body onload="pay()"> 配合 function pay() { var _url = "https://..."; location.href = _url; }
	if bodyOnloadPayPattern.MatchString(raw) {
		for _, fn := range jsPayFuncBlockPattern.FindAllStringSubmatch(text, 4) {
			block := fn[1]
			if len(block) > 2048 {
				continue
			}
			if m := jsLocationHrefPattern.FindStringSubmatch(block); m != nil {
				if next := SanitizeHTTPURL(unescapeEntities(m[1])); isValidCashierNextURL(next, pageURL, baseURL) {
					return next
				}
			}
			if strings.Contains(strings.ToLower(block), "location.href") {
				if m := jsQRVarURLPattern.FindStringSubmatch(block); m != nil {
					if next := SanitizeHTTPURL(unescapeEntities(m[1])); isValidCashierNextURL(next, pageURL, baseURL) {
						return next
					}
				}
			}
		}
	}

	// 2. 聚合收银台页用 var url = "https://..."; getQrcode(url) / .qrcode({ text: ... }) 指向下一级出码页
	lowerText := strings.ToLower(text)
	if strings.Contains(lowerText, "getqrcode(") || strings.Contains(lowerText, ".qrcode(") {
		for _, m := range jsQRVarURLPattern.FindAllStringSubmatch(text, 6) {
			if next := SanitizeHTTPURL(unescapeEntities(m[1])); isValidCashierNextURL(next, pageURL, baseURL) {
				return next
			}
		}
	}
	return ""
}

func isValidCashierNextURL(candidate, pageURL, baseURL string) bool {
	if candidate == "" || candidate == pageURL {
		return false
	}
	if baseURL != "" && SameOrigin(candidate, baseURL) {
		return false
	}
	lower := strings.ToLower(candidate)
	for _, ext := range []string{".js", ".css", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".ico", ".woff", ".woff2"} {
		if strings.HasSuffix(lower, ext) || strings.Contains(lower, ext+"?") {
			return false
		}
	}
	return true
}

func extractThirdPartyCashierQRs(rawHTML, jsText, pageURL, baseURL, gateway string, now time.Time) []domain.PayQR {
	var out []domain.PayQR
	expires := parseRemainingExpiry(jsText, now)
	if expires.IsZero() {
		expires = now.Add(14 * time.Minute)
	}

	// 1. <img src="/wxcode.images?wxurl=http%3A%2F%2F..."> 解码真实二维码内容
	for _, m := range imgQRParamPattern.FindAllStringSubmatch(rawHTML, 4) {
		rawSrc := unescapeEntities(strings.TrimSpace(m[1]))
		parsed, err := url.Parse(rawSrc)
		if err != nil {
			continue
		}
		q := parsed.Query()
		for _, key := range []string{"wxurl", "qrurl", "url", "text", "data"} {
			val := strings.TrimSpace(q.Get(key))
			if val == "" {
				continue
			}
			if decoded, err := url.QueryUnescape(val); err == nil && decoded != "" {
				val = decoded
			}
			if qr, ok := buildDirectCashierQR(val, rawHTML, baseURL, gateway, now, expires); ok {
				out = append(out, qr)
				break
			}
		}
	}

	// 2. var scanUrl = 'https://.../pay/id/....html?go=1'
	if len(out) == 0 {
		for _, m := range jsScanURLPattern.FindAllStringSubmatch(jsText, 4) {
			candidate := unescapeEntities(strings.TrimSpace(m[1]))
			if qr, ok := buildDirectCashierQR(candidate, rawHTML, baseURL, gateway, now, expires); ok {
				out = append(out, qr)
				break
			}
		}
	}
	return out
}

func buildDirectCashierQR(candidate, rawHTML, baseURL, gateway string, now, expires time.Time) (domain.PayQR, bool) {
	cleaned, ok := SanitizeContent(candidate)
	if !ok {
		return domain.PayQR{}, false
	}
	if qr, ok := buildNativeFromURL(cleaned, gateway, now); ok {
		return qr, true
	}
	if SanitizeHTTPURL(cleaned) == "" || SameOrigin(cleaned, baseURL) {
		return domain.PayQR{}, false
	}
	gw := strings.ToLower(gateway)
	switch {
	case strings.Contains(gw, "alipay") || strings.Contains(gw, "zfb"):
		deepLink := AlipayDeepLink(cleaned)
		if deepLink == "" {
			deepLink = SanitizeDeepLink("alipays://platformapi/startapp?saId=10000007&qrcode=" + url.QueryEscape(cleaned))
		}
		return domain.PayQR{
			Kind:      domain.PayQRAlipay,
			Label:     "支付宝扫码",
			Gateway:   gateway,
			Content:   cleaned,
			DeepLink:  deepLink,
			Native:    true,
			Note:      "打开支付宝扫一扫直接付款（第三方聚合收银台直码）",
			FetchedAt: now,
			ExpiresAt: expires,
		}, true
	case strings.Contains(gw, "wechat") || strings.Contains(gw, "wx") || strings.Contains(rawHTML, "微信支付"):
		return domain.PayQR{
			Kind:      domain.PayQRWechat,
			Label:     "微信扫码",
			Gateway:   gateway,
			Content:   cleaned,
			Native:    true,
			Note:      "打开微信扫一扫直接付款（聚合收银台直码，免登录商家后台）",
			FetchedAt: now,
			ExpiresAt: expires,
		}, true
	default:
		return domain.PayQR{
			Kind:      domain.PayQRCashier,
			Label:     "收银台扫码",
			Gateway:   gateway,
			Content:   cleaned,
			Native:    true,
			Note:      "免登录商家后台，手机扫码直接支付",
			FetchedAt: now,
			ExpiresAt: expires,
		}, true
	}
}

func parseRemainingExpiry(jsText string, now time.Time) time.Time {
	m := jsRemainingSecPattern.FindStringSubmatch(jsText)
	if m == nil {
		return time.Time{}
	}
	var sec int
	for _, ch := range m[1] {
		sec = sec*10 + int(ch-'0')
	}
	if sec < 30 || sec > 7200 {
		return time.Time{}
	}
	return now.Add(time.Duration(sec) * time.Second)
}

// ExtractFromResponse 从收银台或账单页响应中提取支付二维码。
//
// 优先级：
//  1. 支付宝 / 微信原生扫码串（qr.alipay.com / alipays:// / weixin://wxpay/...）；
//  2. JSON / JS / data-* 属性中明确给出的二维码内容；
//  3. 若最终落地 pageURL 是与商家 baseURL 不同的外部托管收银台，则返回该收银台直链二维码。
func ExtractFromResponse(pageURL string, body []byte, baseURL, gateway string) []domain.PayQR {
	now := time.Now().UTC()
	var out []domain.PayQR
	// 仅做 JS 字符串反转义（不提前反转义 HTML 实体，防止属性里的 &quot; 破坏引号边界和双重解码）
	jsText := unescapeJSString(string(body))

	// 1. 直接扫描原生支付宝 / 微信扫码串
	for _, match := range alipayQRURLPattern.FindAllString(jsText, 8) {
		if qr, ok := buildNativeAlipay(match, gateway, now); ok {
			out = append(out, qr)
		}
	}
	for _, match := range alipaySchemePattern.FindAllString(jsText, 8) {
		if qr, ok := buildNativeAlipay(match, gateway, now); ok {
			out = append(out, qr)
		}
	}
	for _, match := range wechatSchemePattern.FindAllString(jsText, 8) {
		if qr, ok := buildNativeWechat(match, gateway, now); ok {
			out = append(out, qr)
		}
	}

	// 2. 解析 JSON 响应里的标准支付字段
	if trimmed := strings.TrimSpace(string(body)); strings.HasPrefix(trimmed, "{") {
		var obj any
		if json.Unmarshal(body, &obj) == nil {
			out = append(out, extractFromJSON(obj, baseURL, gateway, now)...)
		}
	}

	// 3. 解析 JS / HTML data-qr 属性里的候选链接
	for _, m := range jsQRCallPattern.FindAllStringSubmatch(jsText, 8) {
		if qr, ok := classifyCandidate(m[1], baseURL, gateway, now, false); ok {
			out = append(out, qr)
		}
	}
	rawHTML := string(body)
	for _, m := range htmlDataQRPattern.FindAllStringSubmatch(rawHTML, 8) {
		if qr, ok := classifyCandidate(m[1], baseURL, gateway, now, true); ok {
			out = append(out, qr)
		}
	}

	// 3b. 仅在已跨域离开商家站的第三方收银台页上，解析二维码图片参数（如 wxcode.images?wxurl=...）与 JS scanUrl
	if !hasNativeForGateway(out, gateway) && pageURL != "" && !SameOrigin(pageURL, baseURL) {
		out = append(out, extractThirdPartyCashierQRs(rawHTML, jsText, pageURL, baseURL, gateway, now)...)
	}

	// 4. 若还没找到原生码，但 pageURL 本身已跳到外部托管收银台，返回免登收银台直链二维码
	if !hasNative(out) {
		if qr, ok := buildExternalCashier(pageURL, baseURL, gateway, now); ok {
			out = append(out, qr)
		}
	}

	return Normalize(out)
}

// FallbackFromPayURL 在无法提取原生扫码串时，用订单的 PayURL 生成兜底二维码。
func FallbackFromPayURL(payURL, baseURL, gateway string) []domain.PayQR {
	cleaned, ok := SanitizeContent(payURL)
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	if qr, ok := buildNativeFromURL(cleaned, gateway, now); ok {
		return Normalize([]domain.PayQR{qr})
	}
	if qr, ok := extractQianjimiaoParasQR(cleaned, baseURL, gateway, now); ok {
		return Normalize([]domain.PayQR{qr})
	}
	if qr, ok := buildExternalCashier(cleaned, baseURL, gateway, now); ok {
		return Normalize([]domain.PayQR{qr})
	}
	return Normalize([]domain.PayQR{{
		Kind:      domain.PayQRInvoice,
		Label:     "账单付款页",
		Gateway:   gateway,
		Content:   cleaned,
		Native:    false,
		Note:      "手机扫码打开商家账单页完成支付",
		FetchedAt: now,
	}})
}

// Normalize 校验、清洗 DeepLink、去重并按「支付宝原生 → 微信原生 → 外部收银台 → 账单页」排序。
func Normalize(qrs []domain.PayQR) []domain.PayQR {
	if len(qrs) == 0 {
		return nil
	}
	byContent := map[string]domain.PayQR{}
	for _, item := range qrs {
		cleaned, ok := SanitizeContent(item.Content)
		if !ok {
			continue
		}
		item.Content = cleaned
		if item.DeepLink != "" {
			item.DeepLink = SanitizeDeepLink(item.DeepLink)
		}
		if item.Kind == domain.PayQRAlipay && item.DeepLink == "" {
			item.DeepLink = AlipayDeepLink(cleaned)
		}
		key := dedupeKey(cleaned)
		if existing, dup := byContent[key]; dup {
			wrapped := existing.Content != key && cleaned == key // 已有的是包装链接，换成原始收款码
			if rankQR(item) < rankQR(existing) || (rankQR(item) == rankQR(existing) && (wrapped || (existing.Content == cleaned && len(item.Note) > len(existing.Note)))) {
				byContent[key] = item
			}
			continue
		}
		byContent[key] = item
	}
	if len(byContent) == 0 {
		return nil
	}
	out := make([]domain.PayQR, 0, len(byContent))
	for _, item := range byContent {
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rankQR(out[i]), rankQR(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Label < out[j].Label
	})
	return out
}

// dedupeKey alipays://…?qrcode=<收款码> 只是收款码的唤起链接，按里面的收款码去重。
func dedupeKey(content string) string {
	if strings.HasPrefix(strings.ToLower(content), "alipays://") {
		if parsed, err := url.Parse(content); err == nil {
			if inner, ok := SanitizeContent(parsed.Query().Get("qrcode")); ok {
				return inner
			}
		}
	}
	return content
}

func rankQR(qr domain.PayQR) int {
	switch qr.Kind {
	case domain.PayQRAlipay:
		if qr.Native {
			return 0
		}
		return 1
	case domain.PayQRWechat:
		if qr.Native {
			return 2
		}
		return 3
	case domain.PayQRCashier:
		return 4
	default:
		return 5
	}
}

func hasNative(qrs []domain.PayQR) bool {
	for _, qr := range qrs {
		if qr.Native {
			return true
		}
	}
	return false
}

func hasNativeForGateway(qrs []domain.PayQR, gateway string) bool {
	gw := strings.ToLower(gateway)
	wantWechat := strings.Contains(gw, "wechat") || strings.Contains(gw, "wx")
	wantAlipay := strings.Contains(gw, "alipay") || strings.Contains(gw, "zfb")
	for _, qr := range qrs {
		if !qr.Native {
			continue
		}
		if wantWechat && qr.Kind != domain.PayQRWechat {
			continue
		}
		if wantAlipay && qr.Kind != domain.PayQRAlipay {
			continue
		}
		return true
	}
	return false
}

// entityReplacer 只还原 URL 里会出现的、带分号的实体。不能用 html.UnescapeString：它还认不带分号的旧式实体，
// 会把 &notify_url= 变成 ¬ify_url=、&timestamp= 变成 ×tamp=，弄坏付款链接。
var entityReplacer = strings.NewReplacer("&amp;", "&", "&#38;", "&", "&#038;", "&", "&#x26;", "&", "&quot;", `"`, "&#34;", `"`, "&#39;", "'", "&#039;", "'")

func unescapeEntities(s string) string { return entityReplacer.Replace(s) }

func unescapeJSString(s string) string {
	s = strings.ReplaceAll(s, `\/`, `/`)
	s = strings.ReplaceAll(s, `\u0026`, `&`)
	s = strings.ReplaceAll(s, `\u003d`, `=`)
	s = strings.ReplaceAll(s, `\u003f`, `?`)
	return s
}

func buildNativeAlipay(raw, gateway string, now time.Time) (domain.PayQR, bool) {
	cleaned, ok := SanitizeContent(raw)
	if !ok {
		return domain.PayQR{}, false
	}
	// 过滤 JS 字符串拼接模板（如 'alipays://platformapi/startapp?appId=20000067&url=' + encodeURIComponent(...)）
	if strings.HasPrefix(strings.ToLower(cleaned), "alipays://") {
		if strings.HasSuffix(cleaned, "=") {
			return domain.PayQR{}, false
		}
		if parsed, err := url.Parse(cleaned); err == nil {
			q := parsed.Query()
			if (q.Has("url") && strings.TrimSpace(q.Get("url")) == "") ||
				(q.Has("qrcode") && strings.TrimSpace(q.Get("qrcode")) == "") {
				return domain.PayQR{}, false
			}
		}
	}
	note := "打开支付宝扫一扫直接付款"
	var expires time.Time
	if strings.Contains(strings.ToLower(gateway), "antom") {
		note = "支付宝扫一扫直付（Antom 动态码，约 14 分钟有效）"
		expires = now.Add(14 * time.Minute)
	}
	return domain.PayQR{
		Kind:      domain.PayQRAlipay,
		Label:     "支付宝扫码",
		Gateway:   gateway,
		Content:   cleaned,
		DeepLink:  AlipayDeepLink(cleaned),
		Native:    true,
		Note:      note,
		FetchedAt: now,
		ExpiresAt: expires,
	}, true
}

// alipayPlusTTL 支付宝+ 收银台页面从发起支付起 10 分钟过期。
const alipayPlusTTL = 10 * time.Minute

// FromAlipayPlusCheckout 从支付宝+ 收银台链接（…alipayplus.com/…/checkout.htm?codeValue=…）取出扫码内容，
// 与收银台页面上显示的二维码相同；DeepLink 是收银台链接，方便在手机上直接打开付款。
func FromAlipayPlusCheckout(checkoutURL, gateway string, now time.Time) (domain.PayQR, bool) {
	cleaned := SanitizeHTTPURL(checkoutURL)
	parsed, err := url.Parse(cleaned)
	if cleaned == "" || err != nil || !hostMatchesDomain(strings.ToLower(parsed.Hostname()), "alipayplus.com") {
		return domain.PayQR{}, false
	}
	code := parsed.Query().Get("codeValue")
	if !alipayPlusCodePattern.MatchString(code) {
		return domain.PayQR{}, false
	}
	return domain.PayQR{
		Kind:      domain.PayQRAlipay,
		Label:     "支付宝扫码",
		Gateway:   gateway,
		Content:   code,
		DeepLink:  cleaned,
		Native:    true,
		Note:      "支付宝扫一扫直接付款，约 10 分钟有效，只能扫一次",
		FetchedAt: now,
		ExpiresAt: now.Add(alipayPlusTTL),
	}, true
}

func buildNativeWechat(raw, gateway string, now time.Time) (domain.PayQR, bool) {
	cleaned, ok := SanitizeContent(raw)
	if !ok {
		return domain.PayQR{}, false
	}
	return domain.PayQR{
		Kind:      domain.PayQRWechat,
		Label:     "微信扫码",
		Gateway:   gateway,
		Content:   cleaned,
		Native:    true,
		Note:      "打开微信扫一扫直接付款（建议用另一设备或电脑屏幕扫码）",
		FetchedAt: now,
		ExpiresAt: now.Add(15 * time.Minute),
	}, true
}

func buildNativeFromURL(cleaned, gateway string, now time.Time) (domain.PayQR, bool) {
	lower := strings.ToLower(cleaned)
	if strings.HasPrefix(lower, "alipays://") {
		return buildNativeAlipay(cleaned, gateway, now)
	}
	if strings.HasPrefix(lower, "weixin://wxpay") || strings.HasPrefix(lower, "weixin://wap/pay") {
		return buildNativeWechat(cleaned, gateway, now)
	}
	if parsed, err := url.Parse(cleaned); err == nil && strings.EqualFold(parsed.Hostname(), "qr.alipay.com") {
		return buildNativeAlipay(cleaned, gateway, now)
	}
	return domain.PayQR{}, false
}

// extractQianjimiaoParasQR 直接从聚合收银台跳转 URL 的十六进制 paras 参数中解码 code_img_url 里的 wxurl，
// 避免经海外代理额外抓取国内收银台页面触发超时。
func extractQianjimiaoParasQR(rawURL, baseURL, gateway string, now time.Time) (domain.PayQR, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || SameOrigin(rawURL, baseURL) {
		return domain.PayQR{}, false
	}
	parasHex := strings.TrimSpace(parsed.Query().Get("paras"))
	if len(parasHex) < 32 || len(parasHex) > 8192 || len(parasHex)%2 != 0 {
		return domain.PayQR{}, false
	}
	decodedBytes, err := hex.DecodeString(parasHex)
	if err != nil {
		return domain.PayQR{}, false
	}
	// 按原始 '&' 拆分键值，避免 url.ParseQuery 提前反转义 code_img_url 里的 %26 截断 wxurl 参数
	var codeImg, qrType string
	for _, part := range strings.Split(string(decodedBytes), "&") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch k {
		case "code_img_url":
			codeImg = strings.TrimSpace(v)
		case "qrtype":
			qrType = strings.TrimSpace(v)
		}
	}
	if codeImg == "" {
		return domain.PayQR{}, false
	}
	imgURL, err := url.Parse(codeImg)
	if err != nil {
		return domain.PayQR{}, false
	}
	q := imgURL.Query()
	for _, key := range []string{"wxurl", "qrurl", "url", "text", "data"} {
		val := strings.TrimSpace(q.Get(key))
		if val == "" {
			continue
		}
		gw := gateway
		if gw == "" && strings.EqualFold(qrType, "zfb") {
			gw = "qianjimiao.alipay"
		}
		if qr, ok := buildDirectCashierQR(val, "", baseURL, gw, now, now.Add(14*time.Minute)); ok {
			return qr, true
		}
	}
	return domain.PayQR{}, false
}

func buildExternalCashier(pageURL, baseURL, gateway string, now time.Time) (domain.PayQR, bool) {
	cleaned := SanitizeHTTPURL(pageURL)
	if cleaned == "" {
		return domain.PayQR{}, false
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return domain.PayQR{}, false
	}
	if SameOrigin(cleaned, baseURL) {
		return domain.PayQR{}, false
	}
	lowerPath := strings.ToLower(parsed.Path)
	if strings.Contains(lowerPath, "/login") || strings.Contains(lowerPath, "login.php") {
		return domain.PayQR{}, false
	}
	host := strings.ToLower(parsed.Hostname())
	label, note := describeCashier(host, gateway)
	qr := domain.PayQR{
		Kind:      domain.PayQRCashier,
		Label:     label,
		Gateway:   gateway,
		Content:   cleaned,
		Native:    false,
		Note:      note,
		FetchedAt: now,
	}
	if hostMatchesDomain(host, "alipay.com") || hostMatchesDomain(host, "alipayplus.com") {
		qr.DeepLink = AlipayDeepLink(cleaned)
	}
	if hostMatchesDomain(host, "alipayplus.com") || hostMatchesDomain(host, "antom.com") {
		qr.ExpiresAt = now.Add(14 * time.Minute)
	}
	return qr, true
}

func hostMatchesDomain(host, domainName string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	domainName = strings.ToLower(strings.TrimSpace(domainName))
	return host == domainName || strings.HasSuffix(host, "."+domainName)
}

func isKnownCashierHost(host string) bool {
	for _, d := range []string{"stripe.com", "antom.com", "alipay.com", "alipayplus.com", "paypal.com", "cryptomus.com", "motionpay.ca", "motionpay.cn", "wx.tenpay.com"} {
		if hostMatchesDomain(host, d) {
			return true
		}
	}
	return false
}

func describeCashier(host, gateway string) (label, note string) {
	g := strings.ToLower(gateway)
	switch {
	case hostMatchesDomain(host, "stripe.com"):
		return "Stripe 收银台", "免登录商家后台，手机扫码直接进入 Stripe 支付页"
	case hostMatchesDomain(host, "antom.com") || hostMatchesDomain(host, "alipay.com") || hostMatchesDomain(host, "alipayplus.com") || strings.Contains(g, "alipay"):
		return "支付宝收银台", "免登录商家后台，扫码或点链接进入支付宝收银台"
	case hostMatchesDomain(host, "wx.tenpay.com") || strings.Contains(g, "wechat") || strings.Contains(g, "wxpay") || strings.Contains(g, "weixin"):
		return "微信收银台", "免登录商家后台，扫码或点链接打开微信支付收银台"
	case hostMatchesDomain(host, "cryptomus.com") || strings.Contains(g, "crypto"):
		return "加密货币收银台", "免登录商家后台，扫码进入加密货币收银台"
	case hostMatchesDomain(host, "paypal.com") || strings.Contains(g, "paypal"):
		return "PayPal 收银台", "免登录商家后台，扫码进入 PayPal 付款页"
	default:
		return "第三方收银台", "免登录商家后台，手机扫码直接打开付款页"
	}
}

func classifyCandidate(raw, baseURL, gateway string, now time.Time, allowAnyExternal bool) (domain.PayQR, bool) {
	cleaned, ok := SanitizeContent(raw)
	if !ok {
		return domain.PayQR{}, false
	}
	if qr, ok := buildNativeFromURL(cleaned, gateway, now); ok {
		return qr, true
	}
	lower := strings.ToLower(cleaned)
	for _, ext := range []string{".js", ".css", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".ico", ".woff", ".woff2"} {
		if strings.HasSuffix(lower, ext) || strings.Contains(lower, ext+"?") {
			return domain.PayQR{}, false
		}
	}
	if !allowAnyExternal {
		parsed, err := url.Parse(cleaned)
		if err != nil || !isKnownCashierHost(parsed.Hostname()) {
			return domain.PayQR{}, false
		}
	}
	return buildExternalCashier(cleaned, baseURL, gateway, now)
}

var jsonQRKeys = map[string]bool{
	"qr_code": true, "qrcode": true, "qrcodeurl": true, "qr_url": true,
	"code_url": true, "codeurl": true, "paymenturl": true, "payment_url": true,
	"normalurl": true, "applink": true, "schemeurl": true,
}

func extractFromJSON(value any, baseURL, gateway string, now time.Time) []domain.PayQR {
	var out []domain.PayQR
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			lk := strings.ToLower(k)
			if str, ok := v.(string); ok && jsonQRKeys[lk] {
				explicitQR := lk == "qr_code" || lk == "qrcode" || lk == "qrcodeurl" || lk == "qr_url" || lk == "code_url" || lk == "codeurl"
				if qr, matched := classifyCandidate(str, baseURL, gateway, now, explicitQR); matched {
					out = append(out, qr)
				}
				continue
			}
			out = append(out, extractFromJSON(v, baseURL, gateway, now)...)
		}
	case []any:
		for _, item := range typed {
			out = append(out, extractFromJSON(item, baseURL, gateway, now)...)
		}
	}
	return out
}

// SameOrigin 判断两个 URL 是否同主机同端口（忽略 www. 前缀，规范化默认 80/443 端口）。
func SameOrigin(rawURL, baseURL string) bool {
	u1, err1 := url.Parse(rawURL)
	u2, err2 := url.Parse(baseURL)
	if err1 != nil || err2 != nil {
		return false
	}
	h1 := strings.TrimPrefix(strings.ToLower(u1.Hostname()), "www.")
	h2 := strings.TrimPrefix(strings.ToLower(u2.Hostname()), "www.")
	if h1 == "" || h1 != h2 {
		return false
	}
	return effectivePort(u1) == effectivePort(u2)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}
