package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/store"
)

// Public (no login) read-only views: restock statistics and site availability.
//
// They expose only what a visitor of the merchants' own shops could see. Exit (egress) names, proxy and
// solver addresses, IPs, e-mail addresses and any host that is not one of the monitored merchants are
// removed; disabled sites and hidden products are left out. Parameters are limited to the values the web
// UI uses, responses are cached briefly, and requests are rate limited per client IP, so the endpoints
// cannot be used to make the service do unbounded work.

const (
	publicCacheTTL      = 30 * time.Second
	publicRateWindow    = time.Minute
	publicRateLimit     = 60 // requests per IP per window
	publicMaxInFlight   = 2  // concurrent cache misses being computed
	publicRateMaxIPs    = 10000
	publicUnavailable   = "temporarily unavailable"
	internalPlaceholder = "[内部地址]"
)

// publicStockRanges are the restock statistics ranges offered by the web UI.
var publicStockRanges = map[string]time.Duration{
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"90d": 90 * 24 * time.Hour,
	"1y":  365 * 24 * time.Hour,
}

// publicSLAHours / publicSLABuckets are the availability ranges and bar counts used by the web UI.
var (
	publicSLAHours   = []int{24, 72, 168}
	publicSLABuckets = []int{36, 72, 144, 288}
)

// publicGate caches encoded responses and limits requests per client IP.
type publicGate struct {
	mu      sync.Mutex
	cache   map[string]publicEntry
	hits    map[string][]time.Time
	swept   time.Time
	compute chan struct{}
}

type publicEntry struct {
	body []byte
	at   time.Time
}

func newPublicGate() *publicGate {
	return &publicGate{cache: map[string]publicEntry{}, hits: map[string][]time.Time{}, compute: make(chan struct{}, publicMaxInFlight)}
}

// rateKey groups IPv6 clients by /64 (one host usually owns the whole prefix); IPv4 by address.
func rateKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// allow records one request from ip and reports whether it is within the per-IP limit.
func (g *publicGate) allow(ip string, now time.Time) bool {
	ip = rateKey(ip)
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.swept) >= publicRateWindow {
		for key, times := range g.hits {
			if len(times) == 0 || now.Sub(times[len(times)-1]) >= publicRateWindow {
				delete(g.hits, key)
			}
		}
		g.swept = now
	}
	recent := g.hits[ip][:0]
	for _, at := range g.hits[ip] {
		if now.Sub(at) < publicRateWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) >= publicRateLimit {
		g.hits[ip] = recent
		return false
	}
	if _, known := g.hits[ip]; !known && len(g.hits) >= publicRateMaxIPs {
		// Table full (many distinct sources in one window): forget the least recently seen source instead of
		// refusing every newcomer, so a flood of addresses cannot lock real visitors out.
		oldest, oldestAt := "", now
		for key, times := range g.hits {
			if len(times) > 0 && times[len(times)-1].Before(oldestAt) {
				oldest, oldestAt = key, times[len(times)-1]
			}
		}
		delete(g.hits, oldest)
	}
	g.hits[ip] = append(recent, now)
	return true
}

func (g *publicGate) cached(key string, now time.Time) ([]byte, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.cache[key]
	if !ok || now.Sub(entry.at) >= publicCacheTTL {
		return nil, false
	}
	return entry.body, true
}

func (g *publicGate) store(key string, body []byte, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for other, entry := range g.cache {
		if now.Sub(entry.at) >= publicCacheTTL {
			delete(g.cache, other)
		}
	}
	g.cache[key] = publicEntry{body: body, at: now}
}

// serve answers from the cache or computes the value (at most publicMaxInFlight at a time) and caches it.
func (g *publicGate) serve(w http.ResponseWriter, r *http.Request, key string, build func(ctx context.Context) (any, int, error)) {
	// Cached answers cost nothing: serve them without spending the caller's budget; only work is limited.
	if body, ok := g.cached(key, time.Now()); ok {
		writePublic(w, body)
		return
	}
	if !g.allow(clientIP(r), time.Now()) {
		w.Header().Set("Retry-After", strconv.Itoa(int(publicRateWindow/time.Second)))
		writeError(w, http.StatusTooManyRequests, "too many requests, try later")
		return
	}
	select {
	case g.compute <- struct{}{}:
		defer func() { <-g.compute }()
	case <-r.Context().Done():
		return
	}
	if body, ok := g.cached(key, time.Now()); ok { // filled while waiting
		writePublic(w, body)
		return
	}
	value, status, err := build(r.Context())
	if err != nil {
		// Never echo internal error text to anonymous callers.
		writeError(w, http.StatusServiceUnavailable, publicUnavailable)
		return
	}
	if status != http.StatusOK {
		writeError(w, status, http.StatusText(status))
		return
	}
	body, err := json.Marshal(value)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, publicUnavailable)
		return
	}
	g.store(key, body, time.Now())
	writePublic(w, body)
}

func writePublic(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=30")
	_, _ = w.Write(append(body, '\n'))
}

type publicSite struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// publicSites lists enabled sites and the merchant host names that may appear in public text.
func (s *Server) publicSites(ctx context.Context) ([]domain.Site, *sanitizer, error) {
	sites, err := s.store.ListSites(ctx)
	if err != nil {
		return nil, nil, err
	}
	enabled := sites[:0:0]
	hosts := []string{}
	for _, site := range sites {
		if !site.Enabled {
			continue
		}
		enabled = append(enabled, site)
		if parsed, err := url.Parse(site.BaseURL); err == nil && parsed.Hostname() != "" {
			hosts = append(hosts, strings.ToLower(parsed.Hostname()))
		}
	}
	exits := []string{}
	for _, exit := range s.engine.EgressExits() {
		if exit.Kind != "direct" {
			exits = append(exits, exit.ID, exit.Name)
		}
	}
	return enabled, newSanitizer(hosts, exits), nil
}

// handlePublicStockWindows GET /api/public/stock-windows?range=24h|7d|30d|90d|1y
func (s *Server) handlePublicStockWindows(w http.ResponseWriter, r *http.Request) {
	rangeKey := r.URL.Query().Get("range")
	if rangeKey == "" {
		rangeKey = "30d"
	}
	span, ok := publicStockRanges[rangeKey]
	if !ok {
		writeError(w, http.StatusBadRequest, "range must be one of 24h, 7d, 30d, 90d, 1y")
		return
	}
	s.public.serve(w, r, "stock:"+rangeKey, func(ctx context.Context) (any, int, error) {
		sites, clean, err := s.publicSites(ctx)
		if err != nil {
			return nil, 0, err
		}
		visible := map[string]domain.Site{}
		ids := make([]string, 0, len(sites))
		siteList := make([]publicSite, 0, len(sites))
		for _, site := range sites {
			visible[site.ID] = site
			ids = append(ids, site.ID)
			siteList = append(siteList, publicSite{ID: site.ID, Name: publicSiteName(site)})
		}
		if len(ids) == 0 {
			return map[string]any{"windows": []domain.StockWindow{}, "products": []stockProductDTO{}, "sites": siteList, "truncated": false, "since": time.Now().Add(-span).UnixMilli()}, http.StatusOK, nil
		}
		since := time.Now().Add(-span)
		windows, truncated, err := s.store.QueryStockWindows(ctx, store.StockWindowFilter{SiteIDs: ids, Since: since})
		if err != nil {
			return nil, 0, err
		}
		products, err := s.store.ListProducts(ctx, "")
		if err != nil {
			return nil, 0, err
		}
		out := make([]domain.StockWindow, 0, len(windows))
		needed := map[store.ProductKey]bool{}
		for _, window := range windows {
			site, ok := visible[window.SiteID]
			if !ok || site.Hidden(window.ProductID) {
				continue
			}
			needed[store.ProductKey{SiteID: window.SiteID, ProductID: window.ProductID}] = true
			out = append(out, window)
		}
		productsOut := []stockProductDTO{}
		for _, product := range products {
			if !needed[store.ProductKey{SiteID: product.SiteID, ProductID: product.ID}] {
				continue
			}
			productsOut = append(productsOut, stockProductDTO{SiteID: product.SiteID, ID: product.ID, Name: product.Name, Group: product.Group, Category: product.Category,
				Region: product.Region, Line: product.Line, URL: clean.productURL(product.URL), Status: product.Stock.Status, Price: product.PriceSummary()})
		}
		return map[string]any{"windows": out, "products": productsOut, "sites": siteList, "truncated": truncated, "since": since.UnixMilli()}, http.StatusOK, nil
	})
}

// handlePublicSLA GET /api/public/sla?hours=24|72|168&buckets=36|72|144|288[&site_id=]
func (s *Server) handlePublicSLA(w http.ResponseWriter, r *http.Request) {
	hours, buckets := queryInt(r, "hours", 72), queryInt(r, "buckets", 72)
	siteID := r.URL.Query().Get("site_id")
	if !slices.Contains(publicSLAHours, hours) || !slices.Contains(publicSLABuckets, buckets) {
		writeError(w, http.StatusBadRequest, "hours must be 24, 72 or 168 and buckets 36, 72, 144 or 288")
		return
	}
	if len(siteID) > 64 {
		writeError(w, http.StatusBadRequest, "invalid site_id")
		return
	}
	key := "sla:" + strconv.Itoa(hours) + ":" + strconv.Itoa(buckets) + ":" + siteID
	s.public.serve(w, r, key, func(ctx context.Context) (any, int, error) {
		sites, clean, err := s.publicSites(ctx)
		if err != nil {
			return nil, 0, err
		}
		names := map[string]string{}
		for _, site := range sites {
			names[site.ID] = publicSiteName(site)
		}
		if _, ok := names[siteID]; siteID != "" && !ok {
			return nil, http.StatusNotFound, nil
		}
		report, err := s.engine.SLA(ctx, hours, buckets, siteID)
		if err != nil {
			return nil, 0, err
		}
		return publicSLAReport(report, names, clean), http.StatusOK, nil
	})
}

func publicSiteName(site domain.Site) string {
	if site.Name != "" {
		return site.Name
	}
	return site.ID
}

// publicSLAReport keeps enabled sites only and strips exit names and internal details.
func publicSLAReport(report engine.SLAReport, names map[string]string, clean *sanitizer) engine.SLAReport {
	out := report
	out.Sites = make([]engine.SiteSLA, 0, len(report.Sites))
	for _, site := range report.Sites {
		name, ok := names[site.SiteID]
		if !ok {
			continue
		}
		site.Name = name
		site.StateReason = clean.reason(site.StateReason)
		site.Routes = []engine.SLAReason{}
		site.Reasons = mergeReasons(site.Reasons, clean)
		buckets := make([]engine.SLABucket, len(site.Buckets))
		for i, bucket := range site.Buckets {
			bucket.Reason = clean.reason(bucket.Reason)
			buckets[i] = bucket
		}
		site.Buckets = buckets
		if site.Incidents != nil {
			incidents := make([]engine.SLAIncident, len(site.Incidents))
			for i, incident := range site.Incidents {
				incident.Reason = clean.reason(incident.Reason)
				incident.Detail = clean.text(incident.Detail)
				incidents[i] = incident
			}
			site.Incidents = incidents
		}
		if site.Samples != nil {
			samples := make([]domain.PollSample, len(site.Samples))
			for i, sample := range site.Samples {
				sample.Route = ""
				sample.Reason = clean.reason(sample.Reason)
				sample.Detail = clean.text(sample.Detail)
				samples[i] = sample
			}
			site.Samples = samples
		}
		out.Sites = append(out.Sites, site)
	}
	return out
}

// mergeReasons sanitizes reason keys and sums counts of keys that become equal (e.g. two exits' cooling).
func mergeReasons(reasons []engine.SLAReason, clean *sanitizer) []engine.SLAReason {
	out := []engine.SLAReason{}
	index := map[string]int{}
	for _, reason := range reasons {
		key := clean.reason(reason.Key)
		if i, ok := index[key]; ok {
			out[i].Count += reason.Count
			continue
		}
		index[key] = len(out)
		out = append(out, engine.SLAReason{Key: key, Count: reason.Count})
	}
	slices.SortStableFunc(out, func(a, b engine.SLAReason) int { return b.Count - a.Count })
	return out
}

// ---- sanitizing ----

var (
	// Degraded notes written by internal/egress: "出口 <id> 冷却中", "出口 <id> 重试（<why>）", "出口 <id> <why>，改走 <id>".
	exitCoolingPattern = regexp.MustCompile(`^出口 \S+ 冷却中$`)
	exitRetryPattern   = regexp.MustCompile(`^出口 \S+ 重试（(.*)）$`)
	exitSwitchPattern  = regexp.MustCompile(`^出口 \S+ (.*)，改走 \S+$`)
	exitWordPattern    = regexp.MustCompile(`出口 \S+`)
	// Error texts from internal/egress name exits: "egress <id>: …", "egress group <id> …", "(site <id>: a,b)".
	egressIDPattern    = regexp.MustCompile(`\begress (?:group )?[^\s:]+(:| has no usable exit| not found or disabled)`)
	egressChainPattern = regexp.MustCompile(`\s*\(site [^)]*\)`)
	urlPattern         = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>()]+`)
	emailPattern       = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	ipv4Pattern        = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`)
	ipv6Candidate      = regexp.MustCompile(`\[?[0-9A-Fa-f]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*\]?(?::\d+)?`)
	hostPattern        = regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,24}(?::\d+)?\b`)
	// goIdentifier: "Client.Timeout", "context.DeadlineExceeded" in Go errors look like hosts but are not.
	goIdentifier = regexp.MustCompile(`^[A-Za-z][a-z0-9]*\.[A-Z][A-Za-z]+$`)
	// hostPort: a single-label host with a port ("localhost:9222", "internal-solver:8191").
	hostPortPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9_-]*:\d{2,5}\b`)
)

// sanitizer rewrites text for anonymous viewers; merchant hosts (monitored sites' domains) are kept.
type sanitizer struct {
	merchants []string
	// exits are registered exit IDs and names (not "direct"), masked wherever they appear as a word.
	exits []string
}

func newSanitizer(hosts, exits []string) *sanitizer {
	clean := &sanitizer{merchants: hosts}
	for _, exit := range exits {
		if exit = strings.TrimSpace(exit); exit != "" && exit != "direct" && !slices.Contains(clean.exits, exit) {
			clean.exits = append(clean.exits, exit)
		}
	}
	// Longer names first so "cox-lv" is replaced before a shorter "cox".
	slices.SortFunc(clean.exits, func(a, b string) int { return len(b) - len(a) })
	return clean
}

// merchant reports whether host is a monitored site's host, its parent domain or a subdomain of it.
func (c *sanitizer) merchant(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || net.ParseIP(host) != nil {
		return false
	}
	for _, known := range c.merchants {
		if host == known || strings.HasSuffix(host, "."+known) || (strings.Contains(host, ".") && strings.HasSuffix(known, "."+host)) {
			return true
		}
	}
	return false
}

// reason sanitizes a poll failure / degradation reason ("；"-separated notes): exit names are dropped.
func (c *sanitizer) reason(reason string) string {
	if reason == "" {
		return ""
	}
	parts := strings.Split(reason, "；")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		// Exit names first (a display name may contain spaces, which the "出口 \S+" patterns cannot span).
		for _, exit := range c.exits {
			part = replaceWord(part, exit, "X")
		}
		switch {
		case exitCoolingPattern.MatchString(part):
			part = "线路冷却中"
		case exitRetryPattern.MatchString(part):
			part = exitRetryPattern.ReplaceAllString(part, "线路重试（$1）")
		case exitSwitchPattern.MatchString(part):
			part = exitSwitchPattern.ReplaceAllString(part, "$1，切换备用线路")
		default:
			part = exitWordPattern.ReplaceAllString(part, "线路")
		}
		part = c.text(part)
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return strings.Join(out, "；")
}

// text masks exit names, non-merchant URLs and hosts, IP addresses and e-mail addresses in free text.
// Merchant URLs are kept (without query, fragment and credentials) and left untouched by later passes.
func (c *sanitizer) text(text string) string {
	if text == "" {
		return ""
	}
	text = egressChainPattern.ReplaceAllString(text, "")
	text = egressIDPattern.ReplaceAllString(text, "egress$1")
	text = emailPattern.ReplaceAllString(text, "[email]")
	text = urlPattern.ReplaceAllStringFunc(text, func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !c.merchant(parsed.Hostname()) {
			return internalPlaceholder
		}
		parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
		return "\x00" + parsed.String() + "\x01"
	})
	text = outsideKept(text, func(segment string) string {
		segment = ipv4Pattern.ReplaceAllStringFunc(segment, func(raw string) string {
			host := raw
			if h, _, err := net.SplitHostPort(raw); err == nil {
				host = h
			}
			if net.ParseIP(host) == nil {
				return raw
			}
			return "[ip]"
		})
		segment = ipv6Candidate.ReplaceAllStringFunc(segment, func(raw string) string {
			host := raw
			if h, _, err := net.SplitHostPort(raw); err == nil {
				host = h
			}
			if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.To4() == nil {
				return "[ip]"
			}
			return raw
		})
		segment = hostPattern.ReplaceAllStringFunc(segment, func(raw string) string {
			if goIdentifier.MatchString(raw) {
				return raw
			}
			host := raw
			if h, _, err := net.SplitHostPort(raw); err == nil {
				host = h
			}
			if c.merchant(host) {
				return "\x00" + raw + "\x01"
			}
			return internalPlaceholder
		})
		segment = hostPortPattern.ReplaceAllStringFunc(segment, func(raw string) string {
			if strings.HasPrefix(strings.ToLower(raw), "http:") || strings.HasPrefix(strings.ToLower(raw), "https:") {
				return raw
			}
			return internalPlaceholder
		})
		return segment
	})
	// Exit names last, again only outside kept merchant URLs / hosts (an exit may share a merchant's name).
	text = outsideKept(text, func(segment string) string {
		for _, exit := range c.exits {
			segment = replaceWord(segment, exit, "线路")
		}
		return segment
	})
	return strings.NewReplacer("\x00", "", "\x01", "").Replace(text)
}

// outsideKept applies fn to the parts of text outside \x00…\x01 markers (kept merchant URLs / hosts).
func outsideKept(text string, fn func(string) string) string {
	var b strings.Builder
	for text != "" {
		start := strings.IndexByte(text, '\x00')
		if start < 0 {
			b.WriteString(fn(text))
			break
		}
		b.WriteString(fn(text[:start]))
		end := strings.IndexByte(text[start:], '\x01')
		if end < 0 {
			b.WriteString(text[start:])
			break
		}
		b.WriteString(text[start : start+end+1])
		text = text[start+end+1:]
	}
	return b.String()
}

// asciiLower lowercases A–Z only, so byte offsets match the original (strings.ToLower may change lengths).
func asciiLower(text string) string {
	b := []byte(text)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// replaceWord replaces whole-word occurrences of word (case-insensitive): neighbours must not be letters,
// digits, '-', '_' or '.', so "dmit" in "www.dmit.io" or "dmitry" is left alone.
func replaceWord(text, word, replacement string) string {
	lower, target := asciiLower(text), asciiLower(word)
	if target == "" || !strings.Contains(lower, target) {
		return text
	}
	wordChar := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '.'
	}
	var b strings.Builder
	last := 0
	for i := 0; i+len(target) <= len(lower); {
		j := strings.Index(lower[i:], target)
		if j < 0 {
			break
		}
		start, end := i+j, i+j+len(target)
		if (start == 0 || !wordChar(lower[start-1])) && (end == len(lower) || !wordChar(lower[end])) {
			b.WriteString(text[last:start])
			b.WriteString(replacement)
			last = end
		}
		i = end
	}
	b.WriteString(text[last:])
	return b.String()
}

// productURL keeps merchant product links but drops credentials and fragments; others are removed.
func (c *sanitizer) productURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !c.merchant(parsed.Hostname()) {
		return ""
	}
	parsed.User, parsed.Fragment = nil, ""
	return parsed.String()
}
