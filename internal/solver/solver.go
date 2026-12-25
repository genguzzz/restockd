// Package solver 定义人机验证的统一求解接口。
//
// Provider 在下单、登录等环节遇到验证码时构造 Challenge 交给 Solver（经 provider.Env.Solve）；Solver 可以是
// 外部服务（用户自配的 HTTP 接口），也可以是 ManualBroker——把挑战挂到界面上，由用户手动粘贴 token 或 Cookie。
// Cloudflare 托管质询不走这里，由出口层的浏览器回落（FlareSolverr）处理。
// Chain 按顺序尝试多个 Solver，因此"自动优先、手动兜底"只是一种组合方式。
package solver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Kind 验证类型。
type Kind string

const (
	KindTurnstile   Kind = "turnstile"
	KindRecaptchaV2 Kind = "recaptcha_v2"
	KindRecaptchaV3 Kind = "recaptcha_v3"
	KindHCaptcha    Kind = "hcaptcha"
	// KindImage 传统图片验证码：Image 是图片原始字节，Solution.Token 是识别出的字符。
	KindImage Kind = "image"
)

// ErrUnsupported Solver 不支持该类型。
var ErrUnsupported = errors.New("solver: kind not supported")

// Challenge 一次待求解的验证。
type Challenge struct {
	Kind    Kind   `json:"kind"`
	SiteKey string `json:"site_key,omitempty"`
	PageURL string `json:"page_url"`
	Action  string `json:"action,omitempty"`
	// CData Turnstile 的 cData 参数（站点把一次性校验数据绑进 token，如 panstar 等级库存下单）。
	CData string `json:"cdata,omitempty"`
	// Invisible 隐形 reCAPTCHA v2（无勾选框，提交时 grecaptcha.execute）：打码服务需按 invisible 求解，否则 token 会被站点拒绝。
	Invisible bool `json:"invisible,omitempty"`
	// Click 页面自己提交按钮的 CSS 选择器：求解服务打开真实页面、点这个按钮，触发页面控件生成 token 后返回。
	// 有的站点只认自家控件经真实点击生成、并在约 1 秒内提交的 token（sixtynet 登录），拿到后必须立即提交。
	Click string `json:"click,omitempty"`
	// SessionCookies / UserAgent 点击模式下调用方会话的 Cookie 头与 UA（provider.Env.Solve 填）：要登录态的页面（带购物车的结算页）
	// 由求解服务在同一会话、同一浏览器身份里打开。含会话凭据，不回传界面。
	SessionCookies string `json:"-"`
	UserAgent      string `json:"-"`
	// Image KindImage 的图片原始字节（JSON 里是 base64，界面据此显示图片）。
	Image []byte `json:"image,omitempty"`
	// Proxy 站点当前出口的代理地址（直连为空）：求解服务应经同一出口生成 token，站点会拒绝换了 IP 或被拉黑出口的 token。
	// 可能含代理凭据，不回传界面。
	Proxy string `json:"-"`
	// ExitID 站点当前出口的 ID（如 "shandun"、"direct"），仅用于求解回退与日志，不回传界面。
	ExitID    string `json:"-"`
	SiteID    string `json:"site_id"`
	AccountID string `json:"account_id,omitempty"`
	// Purpose 给人看的用途说明，如"usvps24 下单 pinnacle-network-2"。
	Purpose string `json:"purpose"`
}

// Solution 求解结果：Token 填入表单；附带的 Cookies 与 UserAgent（人工或外部服务给出）由 provider.Env.Solve 写回会话。
type Solution struct {
	Token     string         `json:"token,omitempty"`
	Cookies   []*http.Cookie `json:"-"`
	UserAgent string         `json:"user_agent,omitempty"`
	SolvedBy  string         `json:"solved_by"`
}

// Solver 统一求解接口。
type Solver interface {
	Name() string
	Supports(kind Kind) bool
	Solve(ctx context.Context, challenge Challenge) (Solution, error)
}

// Chain 依次尝试，返回第一个成功结果；全部失败时汇总错误。
type Chain []Solver

// Name 实现 Solver。
func (c Chain) Name() string {
	names := make([]string, 0, len(c))
	for _, item := range c {
		names = append(names, item.Name())
	}
	return "chain(" + strings.Join(names, ",") + ")"
}

// Supports 任一成员支持即可。
func (c Chain) Supports(kind Kind) bool {
	for _, item := range c {
		if item.Supports(kind) {
			return true
		}
	}
	return false
}

// Solve 实现 Solver。
func (c Chain) Solve(ctx context.Context, challenge Challenge) (Solution, error) {
	var errs []error
	for _, item := range c {
		if !item.Supports(challenge.Kind) {
			continue
		}
		solution, err := item.Solve(ctx, challenge)
		if err == nil {
			if solution.SolvedBy == "" {
				solution.SolvedBy = item.Name()
			}
			return solution, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", item.Name(), err))
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		return Solution{}, fmt.Errorf("%w: %s", ErrUnsupported, challenge.Kind)
	}
	return Solution{}, errors.Join(errs...)
}
