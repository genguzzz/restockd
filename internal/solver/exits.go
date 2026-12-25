package solver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultExitCooldown 某出口在某站点求解失败后的记忆时长。
//
// 取 6 小时：Cloudflare 对机房出口的拦截（如 Turnstile 600010）按 ASN / IP 信誉持续数小时以上，
// 而热门商家补货往往间隔数小时且窗口仅约 60 秒——过短（几分钟）会让每次补货首单都重撞一次 5–14 秒的失败出口；
// 6 小时能覆盖同一天的多轮补货（与 egress 最大退避一致），到期后仍会自动重探站点自身出口。
const DefaultExitCooldown = 6 * time.Hour

// Exit 一个可用于求解验证码的出口（ID 用于日志与记忆，Proxy 为空表示直连）。
type Exit struct {
	ID    string
	Proxy string
}

type siteExitKey struct {
	site string
	exit string
}

// ExitMemory 按「站点 + 出口」记录近期求解失败的出口，到期后自动失效以便重探站点自身出口。
type ExitMemory struct {
	mu       sync.Mutex
	until    map[siteExitKey]time.Time
	Cooldown time.Duration
	Now      func() time.Time
}

// NewExitMemory 创建求解出口失败记忆表。
func NewExitMemory() *ExitMemory {
	return &ExitMemory{until: map[siteExitKey]time.Time{}}
}

func (m *ExitMemory) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *ExitMemory) cooldown() time.Duration {
	if m.Cooldown > 0 {
		return m.Cooldown
	}
	return DefaultExitCooldown
}

// IsFailed 该出口在该站点是否处于求解失败记忆期内。
func (m *ExitMemory) IsFailed(site, exitID string) bool {
	if m == nil || site == "" || exitID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	key := siteExitKey{site: site, exit: exitID}
	until, ok := m.until[key]
	if !ok {
		return false
	}
	if !until.After(now) {
		delete(m.until, key)
		return false
	}
	return true
}

// MarkFailed 记一次该出口在该站点的求解失败。
func (m *ExitMemory) MarkFailed(site, exitID string) {
	if m == nil || site == "" || exitID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, until := range m.until {
		if !until.After(now) {
			delete(m.until, k)
		}
	}
	m.until[siteExitKey{site: site, exit: exitID}] = now.Add(m.cooldown())
}

// Clear 清除该出口在该站点的失败记忆。
func (m *ExitMemory) Clear(site, exitID string) {
	if m == nil || site == "" || exitID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.until, siteExitKey{site: site, exit: exitID})
}

// ResetExit 清除某出口在所有站点的失败记忆（代理地址变更后旧 IP 的记录不再适用）。
func (m *ExitMemory) ResetExit(exitID string) {
	if m == nil || exitID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.until {
		if k.exit == exitID {
			delete(m.until, k)
		}
	}
}

// ExitSolver 包装外部求解器：普通控件模式的 token 验证码先试站点自身出口，失败后按配置的备用出口依次重试，
// 并按站点记忆失败出口以便下次直接走可用出口；点击模式、带会话 Cookie 的挑战与图片验证码绑定会话 / 出口，不换出口。
type ExitSolver struct {
	Inner  Solver
	Exits  func() []Exit
	Memory *ExitMemory
	Log    *slog.Logger
}

// Name 实现 Solver。
func (s *ExitSolver) Name() string {
	if s.Inner == nil {
		return "external"
	}
	return s.Inner.Name()
}

// Supports 实现 Solver。
func (s *ExitSolver) Supports(kind Kind) bool {
	return s.Inner != nil && s.Inner.Supports(kind)
}

func (s *ExitSolver) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// canSwitchExit 仅不带点击与会话 Cookie 的普通 token 验证码可切换求解出口。
func canSwitchExit(c Challenge) bool {
	if c.Kind == KindImage || c.Click != "" || c.SessionCookies != "" {
		return false
	}
	switch c.Kind {
	case KindTurnstile, KindRecaptchaV2, KindRecaptchaV3, KindHCaptcha:
		return true
	default:
		return false
	}
}

// Solve 实现 Solver。
func (s *ExitSolver) Solve(ctx context.Context, challenge Challenge) (Solution, error) {
	if err := ctx.Err(); err != nil {
		return Solution{}, err
	}
	var configured []Exit
	if s.Exits != nil {
		configured = s.Exits()
	}
	site := siteKeyOf(challenge)
	siteExit := siteExitOf(challenge, configured)
	if !canSwitchExit(challenge) {
		started := time.Now()
		sol, err := s.Inner.Solve(ctx, challenge)
		elapsed := time.Since(started)
		if err == nil {
			s.logSolved(site, siteExit.ID, challenge.Kind, elapsed)
			return sol, nil
		}
		s.logFailed(site, siteExit.ID, challenge.Kind, elapsed, challenge.Proxy, err)
		return Solution{}, err
	}

	all := dedupeExits(siteExit, configured)
	candidates := all
	if len(all) > 1 && s.Memory != nil && site != "" {
		clean := make([]Exit, 0, len(all))
		for _, exit := range all {
			if !s.Memory.IsFailed(site, exit.ID) {
				clean = append(clean, exit)
			}
		}
		if len(clean) > 0 {
			candidates = clean
		}
	}

	var errs []error
	for _, exit := range candidates {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		attempt := challenge
		attempt.ExitID = exit.ID
		attempt.Proxy = exit.Proxy
		started := time.Now()
		sol, err := s.Inner.Solve(ctx, attempt)
		elapsed := time.Since(started)
		if err == nil {
			if s.Memory != nil && site != "" {
				s.Memory.Clear(site, exit.ID)
			}
			s.logSolved(site, exit.ID, challenge.Kind, elapsed)
			return sol, nil
		}
		s.logFailed(site, exit.ID, challenge.Kind, elapsed, exit.Proxy, err)
		errs = append(errs, fmt.Errorf("exit %s: %w", exit.ID, err))
		if isNoRetryErr(ctx, err) {
			break
		}
		if s.Memory != nil && site != "" {
			s.Memory.MarkFailed(site, exit.ID)
		}
	}
	return Solution{}, errors.Join(errs...)
}

func (s *ExitSolver) logSolved(site, exitID string, kind Kind, elapsed time.Duration) {
	s.logger().Info("solver solved", "site", site, "exit", exitID, "kind", kind, "ms", elapsed.Milliseconds())
}

func (s *ExitSolver) logFailed(site, exitID string, kind Kind, elapsed time.Duration, proxyURL string, err error) {
	s.logger().Warn("solver exit failed", "site", site, "exit", exitID, "kind", kind, "ms", elapsed.Milliseconds(), "err", scrubProxyURLs(err.Error(), proxyURL))
}

// isNoRetryErr 调用方取消或求解服务本身不可达：不惩罚当前出口，也不继续换其它出口。
func isNoRetryErr(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnsupported) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func siteKeyOf(c Challenge) string {
	if c.SiteID != "" {
		return c.SiteID
	}
	if parsed, err := url.Parse(c.PageURL); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return ""
}

func siteExitOf(c Challenge, configured []Exit) Exit {
	if c.ExitID != "" {
		return Exit{ID: c.ExitID, Proxy: c.Proxy}
	}
	if c.Proxy == "" {
		return Exit{ID: "direct"}
	}
	for _, exit := range configured {
		if exit.Proxy == c.Proxy && exit.ID != "" {
			return Exit{ID: exit.ID, Proxy: c.Proxy}
		}
	}
	return Exit{ID: "site", Proxy: c.Proxy}
}

func dedupeExits(first Exit, rest []Exit) []Exit {
	out := make([]Exit, 0, 1+len(rest))
	seenID := make(map[string]bool, 1+len(rest))
	seenProxy := make(map[string]bool, 1+len(rest))
	add := func(exit Exit) {
		id := strings.TrimSpace(exit.ID)
		if id == "" || seenID[id] {
			return
		}
		if exit.Proxy != "" && seenProxy[exit.Proxy] {
			return
		}
		seenID[id] = true
		if exit.Proxy != "" {
			seenProxy[exit.Proxy] = true
		}
		exit.ID = id
		out = append(out, exit)
	}
	add(first)
	for _, exit := range rest {
		add(exit)
	}
	return out
}

var proxyURLCandidate = regexp.MustCompile(`(?i)\b(?:socks5h?|socks4a?|https?)://[^\s"'<>()]+`)

// scrubProxyURLs 抹掉错误文本中可能被回显的代理地址或带凭据 URL，防止代理凭据进入日志或订单错误。
func scrubProxyURLs(text, proxyURL string) string {
	if text == "" {
		return ""
	}
	if proxyURL != "" {
		text = strings.ReplaceAll(text, proxyURL, "[proxy]")
		if parsed, err := url.Parse(proxyURL); err == nil {
			if parsed.User != nil {
				if ui := parsed.User.String(); ui != "" {
					text = strings.ReplaceAll(text, ui, "***")
				}
				if pw, ok := parsed.User.Password(); ok && len(pw) >= 3 {
					text = strings.ReplaceAll(text, pw, "***")
				}
			}
			if parsed.Host != "" {
				text = strings.ReplaceAll(text, parsed.Host, "[proxy]")
			}
		}
	}
	return proxyURLCandidate.ReplaceAllStringFunc(text, func(raw string) string {
		if parsed, err := url.Parse(raw); err == nil && parsed.User != nil {
			return "[proxy]"
		}
		if strings.HasPrefix(strings.ToLower(raw), "socks") {
			return "[proxy]"
		}
		return raw
	})
}
