package paymenter

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// livewireCall 一次组件方法调用。
type livewireCall struct {
	Path   string `json:"path"`
	Method string `json:"method"`
	Params []any  `json:"params"`
}

// livewirePage 一个页面的 Livewire 调用参数：update 接口地址与 CSRF token（来自 window.livewireScriptConfig）。
type livewirePage struct {
	env      provider.Env
	endpoint string
	csrf     string
	referer  string
	origin   string
}

var (
	livewireConfigPattern = regexp.MustCompile(`livewireScriptConfig\s*=\s*(\{[^;]*\})`)
	livewireURIPattern    = regexp.MustCompile(`"uri"\s*:\s*"([^"]+)"`)
	livewireCSRFPattern   = regexp.MustCompile(`"csrf"\s*:\s*"([^"]+)"`)
)

func (p *Provider) livewirePageOf(env provider.Env, doc *goquery.Document, body []byte, pageURL string) livewirePage {
	page := livewirePage{env: env, referer: pageURL, origin: p.baseURL}
	// window.livewireScriptConfig = {"csrf":"…","uri":"https:\/\/host\/paymenter\/update",…}
	scope := body
	if m := livewireConfigPattern.FindSubmatch(body); m != nil {
		scope = m[1]
	}
	if m := livewireURIPattern.FindSubmatch(scope); m != nil {
		page.endpoint = strings.ReplaceAll(string(m[1]), `\/`, "/")
	}
	page.endpoint = htmlutil.Resolve(p.baseURL+"/", cmp.Or(page.endpoint, "/livewire/update"))
	if m := livewireCSRFPattern.FindSubmatch(scope); m != nil {
		page.csrf = string(m[1])
	}
	page.csrf = cmp.Or(page.csrf, doc.Find(`meta[name="csrf-token"]`).AttrOr("content", ""))
	return page
}

// componentSnapshot 页面上指定名称（memo.name）的组件 snapshot，找不到返回空串。
func componentSnapshot(doc *goquery.Document, name string) string {
	var found string
	doc.Find("[wire\\:snapshot]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		raw := node.AttrOr("wire:snapshot", "")
		var snap struct {
			Memo struct {
				Name string `json:"name"`
			} `json:"memo"`
		}
		if json.Unmarshal([]byte(raw), &snap) == nil && snap.Memo.Name == name {
			found = raw
			return false
		}
		return true
	})
	return found
}

// notice 组件派发的 notify 事件（页面右上角的提示）。
type notice struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// livewireResult 一次 update 的结果：新 snapshot（后续调用要基于它）、重渲染 HTML、跳转、提示与校验错误。
type livewireResult struct {
	snapshot string
	data     map[string]json.RawMessage
	html     string
	redirect string
	notices  []notice
	errors   map[string][]string
}

// errorText 校验错误与 error 类提示拼成一句。
func (r *livewireResult) errorText() string {
	var parts []string
	for field, messages := range r.errors {
		parts = append(parts, field+": "+strings.Join(messages, " "))
	}
	for _, n := range r.notices {
		if n.Type == "error" || n.Type == "danger" || n.Type == "warning" {
			parts = append(parts, n.Message)
		}
	}
	return strings.Join(parts, "; ")
}

type livewireResponse struct {
	Components []struct {
		Snapshot string `json:"snapshot"`
		Effects  struct {
			HTML       string `json:"html"`
			Redirect   string `json:"redirect"`
			Dispatches []struct {
				Name   string            `json:"name"`
				Params []json.RawMessage `json:"params"`
			} `json:"dispatches"`
		} `json:"effects"`
	} `json:"components"`
}

// update 基于 snapshot 先应用属性更新（wire:model）再依次执行 calls。
func (lp livewirePage) update(ctx context.Context, snapshot string, updates map[string]any, calls []livewireCall) (*livewireResult, error) {
	if updates == nil {
		updates = map[string]any{}
	}
	if calls == nil {
		calls = []livewireCall{}
	}
	payload, err := json.Marshal(map[string]any{
		"_token": lp.csrf,
		"components": []map[string]any{{
			"snapshot": snapshot,
			"updates":  updates,
			"calls":    calls,
		}},
	})
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("X-Livewire", "1")
	header.Set("Accept", "application/json")
	header.Set("Referer", lp.referer)
	header.Set("Origin", lp.origin)
	if lp.csrf != "" {
		header.Set("X-CSRF-TOKEN", lp.csrf)
	}
	resp, err := lp.env.Client.Do(ctx, lp.env.Session, &fetch.Request{Method: http.MethodPost, URL: lp.endpoint, Header: header, JSON: payload})
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == 419:
		// CSRF token 过期（Laravel「Page Expired」）：会话已换，按会话失效处理。
		return nil, fmt.Errorf("%w: livewire 419 page expired", provider.ErrSessionExpired)
	case resp.StatusCode != http.StatusOK:
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: lp.endpoint}
	}
	var decoded livewireResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return nil, fmt.Errorf("paymenter: livewire response: %w", err)
	}
	if len(decoded.Components) == 0 {
		return nil, fmt.Errorf("paymenter: livewire response without components")
	}
	component := decoded.Components[0]
	result := &livewireResult{snapshot: component.Snapshot, html: component.Effects.HTML, redirect: component.Effects.Redirect}
	var snap struct {
		Data map[string]json.RawMessage `json:"data"`
		Memo struct {
			Errors json.RawMessage `json:"errors"`
		} `json:"memo"`
	}
	if err := json.Unmarshal([]byte(component.Snapshot), &snap); err == nil {
		result.data = snap.Data
		// 没有错误时是空数组 []，有错误时是 {字段: [文案]}。
		_ = json.Unmarshal(snap.Memo.Errors, &result.errors)
	}
	for _, dispatch := range component.Effects.Dispatches {
		if dispatch.Name != "notify" {
			continue
		}
		for _, param := range dispatch.Params {
			var n notice
			if json.Unmarshal(param, &n) == nil && n.Message != "" {
				n.Message = html.UnescapeString(n.Message)
				result.notices = append(result.notices, n)
			}
		}
	}
	return result, nil
}
