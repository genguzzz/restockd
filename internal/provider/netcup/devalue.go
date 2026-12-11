package netcup

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// nuxtDataPattern 匹配 Nuxt 3 服务端渲染注入的 <script id="__NUXT_DATA__"> 载荷。
var nuxtDataPattern = regexp.MustCompile(`(?s)<script[^>]*\bid="__NUXT_DATA__"[^>]*>(.*?)</script>`)

// errNoNuxtData 页面里没有 __NUXT_DATA__（站点改版、被拦截或返回了错误页）。
var errNoNuxtData = errors.New("no __NUXT_DATA__ payload")

// extractNuxtData 从页面取出 __NUXT_DATA__ 并解码为普通 Go 值。
func extractNuxtData(body []byte) (any, error) {
	match := nuxtDataPattern.FindSubmatch(body)
	if match == nil {
		return nil, errNoNuxtData
	}
	return decodeDevalue(match[1])
}

// devalue 负数下标表示的特殊值（undefined、空洞、NaN、±Infinity、-0），这里统一按 nil / 0 处理。
const (
	devalueUndefined = -1
	devalueHole      = -2
	devalueNaN       = -3
	devaluePosInf    = -4
	devalueNegInf    = -5
	devalueNegZero   = -6
)

// devalueDecoder 最小 devalue 解码器：载荷是一个扁平数组，数组 / 对象里的值都是指向根数组的下标；
// 以字符串开头的数组是带类型的特殊形式（Reactive / ShallowReactive / Ref / Date / Set / Map 等）。
// 下标结果做缓存，重复引用与循环引用都只解码一次。
type devalueDecoder struct {
	values []json.RawMessage
	memo   map[int]any
	done   map[int]bool
}

func decodeDevalue(raw []byte) (any, error) {
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode __NUXT_DATA__: %w", err)
	}
	if len(values) == 0 {
		return nil, errors.New("decode __NUXT_DATA__: empty payload")
	}
	dec := &devalueDecoder{values: values, memo: map[int]any{}, done: map[int]bool{}}
	return dec.resolve(0)
}

func (d *devalueDecoder) resolve(index int) (any, error) {
	switch {
	case index == devalueNegZero:
		return float64(0), nil
	case index < 0:
		return nil, nil
	case index >= len(d.values):
		return nil, fmt.Errorf("devalue: index %d out of range", index)
	}
	if d.done[index] {
		return d.memo[index], nil
	}
	raw := d.values[index]
	switch firstByte(raw) {
	case '[':
		return d.resolveArray(index, raw)
	case '{':
		var fields map[string]int
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("devalue: object at %d: %w", index, err)
		}
		out := make(map[string]any, len(fields))
		d.memo[index], d.done[index] = out, true
		for key, ref := range fields {
			value, err := d.resolve(ref)
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
		return out, nil
	default:
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, fmt.Errorf("devalue: value at %d: %w", index, err)
		}
		d.memo[index], d.done[index] = value, true
		return value, nil
	}
}

func (d *devalueDecoder) resolveArray(index int, raw json.RawMessage) (any, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("devalue: array at %d: %w", index, err)
	}
	if len(items) > 0 && firstByte(items[0]) == '"' {
		var tag string
		if err := json.Unmarshal(items[0], &tag); err != nil {
			return nil, err
		}
		return d.resolveTagged(index, tag, items[1:])
	}
	out := make([]any, len(items))
	d.memo[index], d.done[index] = out, true
	for i, item := range items {
		ref, err := refOf(item)
		if err != nil {
			return nil, fmt.Errorf("devalue: array at %d: %w", index, err)
		}
		if out[i], err = d.resolve(ref); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// resolveTagged 解码带类型的特殊形式。Vue 响应式包装（Reactive / Ref 等）与 NuxtError 直接取内层值；
// Date / RegExp / BigInt 保留原始字符串；Set 解码为切片；Map 与 null 原型对象解码为字符串键的 map。
func (d *devalueDecoder) resolveTagged(index int, tag string, args []json.RawMessage) (any, error) {
	switch tag {
	case "Date", "RegExp", "BigInt", "URL", "URLSearchParams":
		var value any
		if len(args) > 0 {
			_ = json.Unmarshal(args[0], &value)
		}
		d.memo[index], d.done[index] = value, true
		return value, nil
	case "Set":
		out := make([]any, len(args))
		d.memo[index], d.done[index] = out, true
		for i, arg := range args {
			ref, err := refOf(arg)
			if err != nil {
				return nil, err
			}
			if out[i], err = d.resolve(ref); err != nil {
				return nil, err
			}
		}
		return out, nil
	case "Map", "null":
		out := map[string]any{}
		d.memo[index], d.done[index] = out, true
		for i := 0; i+1 < len(args); i += 2 {
			var key any
			if tag == "null" {
				_ = json.Unmarshal(args[i], &key)
			} else {
				ref, err := refOf(args[i])
				if err != nil {
					return nil, err
				}
				if key, err = d.resolve(ref); err != nil {
					return nil, err
				}
			}
			ref, err := refOf(args[i+1])
			if err != nil {
				return nil, err
			}
			value, err := d.resolve(ref)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(key)] = value
		}
		return out, nil
	case "EmptyRef", "EmptyShallowRef":
		d.memo[index], d.done[index] = nil, true
		return nil, nil
	default:
		// Reactive / ShallowReactive / Ref / ShallowRef / NuxtError / Object 等单参数包装：取内层值。
		if len(args) == 0 {
			d.memo[index], d.done[index] = nil, true
			return nil, nil
		}
		ref, err := refOf(args[0])
		if err != nil {
			// 参数不是下标（未知形式）：原样保留为普通值。
			var value any
			_ = json.Unmarshal(args[0], &value)
			d.memo[index], d.done[index] = value, true
			return value, nil
		}
		// 先占位，防止包装自身被循环引用时无限递归。
		d.done[index] = true
		value, err := d.resolve(ref)
		if err != nil {
			return nil, err
		}
		d.memo[index] = value
		return value, nil
	}
}

func refOf(raw json.RawMessage) (int, error) {
	var ref int
	if err := json.Unmarshal(raw, &ref); err != nil {
		return 0, fmt.Errorf("expected index, got %s", string(raw))
	}
	return ref, nil
}

func firstByte(raw json.RawMessage) byte {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		}
		return b
	}
	return 0
}
