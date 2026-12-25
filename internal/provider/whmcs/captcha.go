package whmcs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// 验证码场景（与 megabre_turnstile 一类插件的 contexts / action 取值一致）。
const (
	captchaCheckout = "checkoutCompletion"
	captchaLogin    = "login"
	// captchaAttempts 自动求解的验证码被站点拒收时（如 token 落出时效窗口、图片 OCR 认错）最多尝试几次。
	captchaAttempts = 3
)

// phoneVerificationPattern 结算页要求先验证手机号（如 SixtyNet 的 PhoneVerification 插件：
// 「Please verify the same phone number shown on the checkout form before placing your order.」），只能由用户收短信完成。
var phoneVerificationPattern = regexp.MustCompile(`(?i)verify\b.{0,40}\bphone|phone\b.{0,40}\bverif|验证手机|驗證手機|手机号.{0,10}验证`)

// captchaMessagePattern 登录或结算页的验证码报错（如 WHMCS「Complete the captcha and try again.」「驗證碼驗證失敗」）。
var captchaMessagePattern = regexp.MustCompile(`(?i)captcha|验证码|驗證碼|人机验证|人機驗證|match the displayed image|显示的影像不符|顯示的影像不符`)

// captchaRejection 站点拒收了验证码：只有自动求解（外部服务）才值得重试；没识别出验证码或人工给的 token 重试也没用。
type captchaRejection struct {
	base     error
	solvedBy string
	message  string
}

func (e *captchaRejection) Error() string {
	return fmt.Sprintf("%s (solved by %s): %s", e.base, cmp.Or(e.solvedBy, "none"), e.message)
}

func (e *captchaRejection) Unwrap() error { return e.base }

func (e *captchaRejection) retryable() bool { return e.solvedBy != "" && e.solvedBy != "manual" }

// pageCaptcha 页面要求的验证码：类型、sitekey、Turnstile action、是否隐形 reCAPTCHA，以及 token 与附加字段的表单名。
type pageCaptcha struct {
	kind      solver.Kind
	siteKey   string
	imageURL  string
	invisible bool
	// submit 页面自己的提交按钮（选择器），仅隐形 reCAPTCHA 有：登录时交给求解服务真实点击。
	submit string
	action string
	cdata  string
	field  string
	extra  url.Values
}

// prefetchable 提前求解是否有意义：图片验证码随页面刷新，隐形 reCAPTCHA token 有严格时效窗口（如 sixtynet 约 1 秒），
// 在加购前十几秒预取只会拿到过期 token。
func (c pageCaptcha) prefetchable() bool {
	return c.kind != solver.KindImage && !c.invisible
}

// captchaAddonConfig JS 注入式验证码插件的配置（如 WHMCS 的 megabre_turnstile：window.novixCaptcha = {...}），
// 页面上没有 data-sitekey 控件，只能读这份配置。
type captchaAddonConfig struct {
	Contexts        []string `json:"contexts"`
	SiteKey         string   `json:"siteKey"`
	ResponseField   string   `json:"responseField"`
	ProviderField   string   `json:"providerField"`
	InitialProvider string   `json:"initialProvider"`
}

var windowObjectPattern = regexp.MustCompile(`window\.[A-Za-z_$][\w$]*\s*=\s*\{`)

// detectCaptcha 先找插件配置（仅当 context 在其保护范围内），再退回常规 data-sitekey 控件。
func detectCaptcha(doc *goquery.Document, body []byte, context string) (pageCaptcha, bool) {
	return detectFormCaptcha(nil, doc, body, context)
}

// detectFormCaptcha 与 detectCaptcha 相同，但优先在目标表单内定位隐形 reCAPTCHA 的提交按钮，避免命中页首/弹窗的其它按钮。
func detectFormCaptcha(form *goquery.Selection, doc *goquery.Document, body []byte, context string) (pageCaptcha, bool) {
	if captcha, configured, ok := detectAddonCaptcha(body, context); configured {
		return captcha, ok
	}
	if kind, siteKey, found := htmlutil.DetectCaptcha(doc); found {
		captcha := pageCaptcha{kind: kind, siteKey: siteKey, invisible: kind == solver.KindRecaptchaV2 && htmlutil.InvisibleRecaptcha(doc), field: htmlutil.CaptchaField(kind)}
		if captcha.invisible {
			captcha.submit = submitSelector(form, doc)
		}
		if kind == solver.KindTurnstile {
			captcha.action, captcha.cdata = htmlutil.TurnstileParams(doc.Selection)
		}
		return captcha, true
	}
	if captcha, ok := nativeCaptcha(form, doc, body); ok {
		return captcha, true
	}
	if captcha, ok := scriptTurnstile(body); ok {
		return captcha, true
	}
	return imageCaptcha(doc)
}

// scriptTurnstilePattern Turnstile 控件写在脚本字符串里、由 JS 插进表单（如 Hybula whmcs-turnstile：
// turnstileDiv.innerHTML = '<div class="cf-turnstile" data-sitekey="...">'；Bocchi 的 megabre 插件用
// jQuery(...).before('<div class="cf-turnstile" ...>')），HTML 解析看不到控件。
// 插件只在受保护的页面输出这段脚本，所以出现即表示本页表单要验证码。
var scriptTurnstilePattern = regexp.MustCompile(`(?:innerHTML\s*=\s*|\.(?:before|after|append|prepend|html)\(\s*)'<div class="cf-turnstile" data-sitekey="([^"]+)"`)

func scriptTurnstile(body []byte) (pageCaptcha, bool) {
	match := scriptTurnstilePattern.FindSubmatch(body)
	if match == nil {
		return pageCaptcha{}, false
	}
	return pageCaptcha{kind: solver.KindTurnstile, siteKey: string(match[1]), field: htmlutil.CaptchaField(solver.KindTurnstile)}, true
}

// submitSelector 取目标表单（无则整页）中 WHMCS 隐形 reCAPTCHA 按钮的 CSS 选择器；优先 #id，无 id 且整页唯一时退回类选择器。
func submitSelector(form *goquery.Selection, doc *goquery.Document) string {
	var btn *goquery.Selection
	if form != nil {
		btn = form.Find(".btn-recaptcha").First()
	}
	if btn == nil || btn.Length() == 0 {
		btn = doc.Find(".btn-recaptcha").First()
	}
	if id := btn.AttrOr("id", ""); id != "" {
		return "#" + id
	}
	if doc.Find(".btn-recaptcha-invisible").Length() == 1 {
		return ".btn-recaptcha-invisible"
	}
	return ""
}

// imageCaptcha WHMCS 内置图片验证码（#inputCaptchaImage / includes/verifyimage.php + input[name="code"]）。
func imageCaptcha(doc *goquery.Document) (pageCaptcha, bool) {
	img := doc.Find(`#inputCaptchaImage[src], img[src*="verifyimage.php"]`).First()
	if img.Length() == 0 {
		return pageCaptcha{}, false
	}
	input := doc.Find(`#inputCaptcha, input[name="code"]`).First()
	if input.Length() == 0 {
		return pageCaptcha{}, false
	}
	return pageCaptcha{
		kind:     solver.KindImage,
		imageURL: img.AttrOr("src", ""),
		field:    cmp.Or(input.AttrOr("name", ""), "code"),
	}, true
}

// nativeRecaptchaPattern WHMCS 自带验证码的全站配置：var recaptcha = {"siteKey":"...","apiObject":"grecaptcha",...}。
var nativeRecaptchaPattern = regexp.MustCompile(`var\s+recaptcha\s*=\s*\{`)

// nativeCaptcha WHMCS 自带的（隐形）reCAPTCHA / hCaptcha：页面上没有 data-sitekey 控件，sitekey 在全站配置里；
// 只有当前页的提交按钮带 btn-recaptcha 时这个表单才要求验证码。
func nativeCaptcha(form *goquery.Selection, doc *goquery.Document, body []byte) (pageCaptcha, bool) {
	if doc.Find(".btn-recaptcha").Length() == 0 {
		return pageCaptcha{}, false
	}
	loc := nativeRecaptchaPattern.FindIndex(body)
	if loc == nil {
		return pageCaptcha{}, false
	}
	var config struct {
		SiteKey   string `json:"siteKey"`
		APIObject string `json:"apiObject"`
	}
	if json.NewDecoder(bytes.NewReader(body[loc[1]-1:])).Decode(&config) != nil || config.SiteKey == "" {
		return pageCaptcha{}, false
	}
	kind := solver.KindRecaptchaV2
	if config.APIObject == "hcaptcha" {
		kind = solver.KindHCaptcha
	}
	captcha := pageCaptcha{kind: kind, siteKey: config.SiteKey, invisible: kind == solver.KindRecaptchaV2 && htmlutil.InvisibleRecaptcha(doc), field: htmlutil.CaptchaField(kind)}
	if captcha.invisible {
		captcha.submit = submitSelector(form, doc)
	}
	return captcha, true
}

// detectAddonCaptcha 只看 JS 注入的插件配置（全站页面都带，商品页也能读到）。configured 表示页面有插件配置；
// ok 表示 context 在其保护范围内。
func detectAddonCaptcha(body []byte, context string) (captcha pageCaptcha, configured, ok bool) {
	for _, loc := range windowObjectPattern.FindAllIndex(body, -1) {
		var config captchaAddonConfig
		if json.NewDecoder(bytes.NewReader(body[loc[1]-1:])).Decode(&config) != nil || config.SiteKey == "" || config.ResponseField == "" {
			continue
		}
		if !slices.Contains(config.Contexts, context) {
			return pageCaptcha{}, true, false
		}
		captcha = pageCaptcha{kind: solver.KindTurnstile, siteKey: config.SiteKey, action: context, field: config.ResponseField, extra: url.Values{}}
		if config.ProviderField != "" {
			captcha.extra.Set(config.ProviderField, cmp.Or(config.InitialProvider, "turnstile"))
		}
		return captcha, true, true
	}
	return pageCaptcha{}, false, false
}

// rememberCheckoutCaptcha 记下结算页会要求的验证码，供下次锁单提前求解。
func (p *Provider) rememberCheckoutCaptcha(captcha pageCaptcha) {
	p.mu.Lock()
	p.checkoutCaptcha = &captcha
	p.mu.Unlock()
}

func (p *Provider) knownCheckoutCaptcha() (pageCaptcha, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkoutCaptcha == nil {
		return pageCaptcha{}, false
	}
	return *p.checkoutCaptcha, true
}

func (c pageCaptcha) challenge(pageURL, purpose string) solver.Challenge {
	return solver.Challenge{Kind: c.kind, SiteKey: c.siteKey, Action: c.action, CData: c.cdata, Invisible: c.invisible, PageURL: pageURL, Purpose: purpose}
}

// solveCaptcha 页面带验证码时交给 Solver（有匹配的预取结果则直接用），把 token 与附加字段写入表单，
// 返回求解者名称（供站点拒绝 token 时定位）与是否仅带回 Cookie（如人工粘贴 Cookie 或浏览器直接完成登录）；没有验证码直接返回空串。
func solveCaptcha(ctx context.Context, env provider.Env, page *page, form *goquery.Selection, values url.Values, context, pageURL, purpose string, pre *provider.Prefetch) (string, bool, error) {
	captcha, found := detectFormCaptcha(form, page.doc, page.resp.Body, context)
	if !found {
		return "", false, nil
	}
	if captcha.kind == solver.KindImage {
		imgURL := htmlutil.Resolve(pageURL, captcha.imageURL)
		resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: imgURL, Header: http.Header{"Accept": {"image/*"}}})
		if err != nil {
			return "", false, fmt.Errorf("image captcha: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return "", false, fmt.Errorf("image captcha: %w", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL})
		}
		solution, err := env.Solve(ctx, solver.Challenge{Kind: solver.KindImage, Image: resp.Body, PageURL: pageURL, Purpose: purpose + " 图片验证码"})
		if err != nil {
			return "", false, err
		}
		code := strings.TrimSpace(solution.Token)
		if code == "" {
			return "", false, errors.New("image captcha: empty answer")
		}
		values.Set(captcha.field, code)
		return solution.SolvedBy, false, nil
	}
	challenge := captcha.challenge(pageURL, purpose)
	// 隐形 reCAPTCHA（有 submit）一律走点击模式：sixtynet 只认自家页面真实点击生成的 token。
	// 结算页依赖购物车会话，env.Solve 会把本会话 Cookie 与 UA 交给求解服务。
	challenge.Click = captcha.submit
	solution, err := pre.Solve(ctx, env, challenge)
	if err != nil {
		return "", false, err
	}
	if solution.Token == "" && len(solution.Cookies) > 0 {
		// env.Solve 已将 Cookie / UA 写回会话，不再把空 token 填进表单。
		return solution.SolvedBy, true, nil
	}
	values.Set(captcha.field, solution.Token)
	for key := range captcha.extra {
		values.Set(key, captcha.extra.Get(key))
	}
	return solution.SolvedBy, false, nil
}
