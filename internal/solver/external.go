package solver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

// ErrUnavailable 外部求解服务本身不可达或配置有误（连接失败、鉴权失败、反代网关错误等）：换出口也无济于事。
var ErrUnavailable = errors.New("solver: service unavailable")

// ExternalSolver 调用用户自配的 HTTP 求解服务。约定：
//
//	POST <endpoint>  Authorization: Bearer <token>
//	请求 {"kind":"turnstile","site_key":"...","page_url":"...","action":"..."}，隐形 reCAPTCHA v2 另带 "invisible":true；
//	图片验证码 {"kind":"image","image":"<base64>","page_url":"..."}，响应的 token 即识别出的字符；
//	站点走代理出口时另带 "proxy":"socks5://host:port"，求解服务应经该代理生成 token；
//	点击模式另带 "click":"#btn"，以及会话的 "cookies":"a=1; b=2" 与 "user_agent"（求解服务在该会话里打开真实页面点击）
//	响应 {"token":"...","cookies":"a=1; b=2","user_agent":"..."}，失败时 {"error":"..."}
//
// 用户可以把它接到自己的服务上（自建浏览器农场、第三方打码平台的转换层等），本程序不内置任何打码实现。
type ExternalSolver struct {
	Endpoint string
	Token    string
	Kinds    []Kind
	Client   *http.Client
}

// Name 实现 Solver。
func (s *ExternalSolver) Name() string { return "external" }

// Supports 未配置 Kinds 时视为支持全部类型。
func (s *ExternalSolver) Supports(kind Kind) bool {
	return s.Endpoint != "" && (len(s.Kinds) == 0 || slices.Contains(s.Kinds, kind))
}

type externalResponse struct {
	Token     string `json:"token"`
	Cookies   string `json:"cookies"`
	UserAgent string `json:"user_agent"`
	Error     string `json:"error"`
}

// Solve 实现 Solver。
func (s *ExternalSolver) Solve(ctx context.Context, challenge Challenge) (Solution, error) {
	payload := map[string]any{"kind": string(challenge.Kind), "site_key": challenge.SiteKey, "page_url": challenge.PageURL, "action": challenge.Action}
	if challenge.Invisible {
		payload["invisible"] = true
	}
	if challenge.CData != "" {
		payload["cdata"] = challenge.CData
	}
	if challenge.Click != "" {
		payload["click"] = challenge.Click
		if challenge.SessionCookies != "" {
			payload["cookies"] = challenge.SessionCookies
		}
		if challenge.UserAgent != "" {
			payload["user_agent"] = challenge.UserAgent
		}
	}
	if challenge.Proxy != "" {
		payload["proxy"] = challenge.Proxy
	}
	if len(challenge.Image) > 0 {
		payload["image"] = base64.StdEncoding.EncodeToString(challenge.Image)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Solution{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return Solution{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 180 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Solution{}, err
		}
		return Solution{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return Solution{}, err
		}
		return Solution{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	var parsed externalResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Solution{}, fmt.Errorf("%w: decode: %w (http %d)", ErrUnavailable, err, resp.StatusCode)
	}
	errMsg := scrubProxyURLs(parsed.Error, challenge.Proxy)
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return Solution{}, fmt.Errorf("%w: http %d: %s", ErrUnavailable, resp.StatusCode, errMsg)
	}
	if parsed.Error != "" || resp.StatusCode >= 400 {
		return Solution{}, fmt.Errorf("http %d: %s", resp.StatusCode, errMsg)
	}
	solution := Solution{Token: parsed.Token, UserAgent: parsed.UserAgent, SolvedBy: s.Name()}
	if parsed.Cookies != "" {
		cookies, err := fetch.ParseCookies(parsed.Cookies)
		if err != nil {
			return Solution{}, fmt.Errorf("cookies: %w", err)
		}
		solution.Cookies = cookies
	}
	if solution.Token == "" && len(solution.Cookies) == 0 {
		return Solution{}, fmt.Errorf("empty solution")
	}
	return solution, nil
}
