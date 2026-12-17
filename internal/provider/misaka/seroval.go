package misaka

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 页面用 seroval（TanStack Start 的 SSR 序列化）把路由数据写成 JS 字面量：
//
//	inventory:$R[36]={hkg12:$R[37]=[$R[38]={id:572,slug:"s3n-1c1g",...,available:!1,tags:$R[39]=["..."]}]}
//
// 不是 JSON（键不带引号、!0/!1 表示布尔、void 0 表示 undefined、$R[n]= 是引用登记），这里只实现
// 解析数据字面量所需的最小子集：对象、数组、字符串、数字、布尔、null/undefined，以及 $R[n]= 前缀与 $R[n] 引用。
// 结果用 Go 的 map[string]any / []any / string / float64 / bool / nil 表示；引用按 nil 处理（库存数据里不会复用对象）。

var errSerovalSyntax = errors.New("seroval: unexpected input")

type serovalParser struct {
	src string
	pos int
}

// parseSerovalAt 从 src 的 key 之后（如 "inventory:"）开始解析一个值。
func parseSerovalAt(src, key string) (any, error) {
	idx := strings.Index(src, key)
	if idx < 0 {
		return nil, fmt.Errorf("seroval: %q not found", key)
	}
	p := &serovalParser{src: src, pos: idx + len(key)}
	return p.value(0)
}

const maxSerovalDepth = 64

func (p *serovalParser) value(depth int) (any, error) {
	if depth > maxSerovalDepth {
		return nil, p.fail("nesting too deep")
	}
	p.skipRef()
	if p.pos >= len(p.src) {
		return nil, p.fail("unexpected end")
	}
	switch c := p.src[p.pos]; {
	case c == '{':
		return p.object(depth)
	case c == '[':
		return p.array(depth)
	case c == '"':
		return p.str()
	case c == '!' && p.pos+1 < len(p.src) && (p.src[p.pos+1] == '0' || p.src[p.pos+1] == '1'):
		p.pos += 2
		return p.src[p.pos-1] == '0', nil
	case c == '-' || c == '.' || (c >= '0' && c <= '9'):
		return p.number()
	case strings.HasPrefix(p.src[p.pos:], "void 0"):
		p.pos += len("void 0")
		return nil, nil
	case strings.HasPrefix(p.src[p.pos:], "null"):
		p.pos += len("null")
		return nil, nil
	case strings.HasPrefix(p.src[p.pos:], "$R["):
		// 单独的 $R[n] 是对已登记对象的引用，库存数据里用不到，按空值处理。
		end := strings.IndexByte(p.src[p.pos:], ']')
		if end < 0 {
			return nil, p.fail("unterminated reference")
		}
		p.pos += end + 1
		return nil, nil
	}
	return nil, p.fail("unsupported value")
}

// skipRef 跳过 "$R[n]=" 登记前缀。
func (p *serovalParser) skipRef() {
	rest := p.src[p.pos:]
	if !strings.HasPrefix(rest, "$R[") {
		return
	}
	end := strings.Index(rest, "]=")
	if end < 0 {
		return
	}
	if _, err := strconv.Atoi(rest[3:end]); err != nil {
		return
	}
	p.pos += end + 2
}

func (p *serovalParser) object(depth int) (map[string]any, error) {
	p.pos++ // {
	out := map[string]any{}
	for {
		if p.pos >= len(p.src) {
			return nil, p.fail("unterminated object")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		key, err := p.key()
		if err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, p.fail("missing ':'")
		}
		p.pos++
		val, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		out[key] = val
		if err := p.separator('}'); err != nil {
			return nil, err
		}
	}
}

func (p *serovalParser) array(depth int) ([]any, error) {
	p.pos++ // [
	var out []any
	for {
		if p.pos >= len(p.src) {
			return nil, p.fail("unterminated array")
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		val, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		if err := p.separator(']'); err != nil {
			return nil, err
		}
	}
}

// separator 元素之后必须是 "," 或结束符。
func (p *serovalParser) separator(closer byte) error {
	if p.pos >= len(p.src) {
		return p.fail("unexpected end")
	}
	switch p.src[p.pos] {
	case ',':
		p.pos++
		return nil
	case closer:
		return nil
	}
	return p.fail("missing ','")
}

func (p *serovalParser) key() (string, error) {
	if p.pos < len(p.src) && p.src[p.pos] == '"' {
		return p.str()
	}
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			p.pos++
			continue
		}
		break
	}
	if p.pos == start {
		return "", p.fail("missing key")
	}
	return p.src[start:p.pos], nil
}

func (p *serovalParser) number() (float64, error) {
	start := p.pos
	for p.pos < len(p.src) && strings.IndexByte("+-.0123456789eE", p.src[p.pos]) >= 0 {
		p.pos++
	}
	n, err := strconv.ParseFloat(p.src[start:p.pos], 64)
	if err != nil {
		return 0, p.fail("bad number")
	}
	return n, nil
}

func (p *serovalParser) str() (string, error) {
	p.pos++ // "
	var b strings.Builder
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		switch c {
		case '"':
			p.pos++
			return b.String(), nil
		case '\\':
			if p.pos+1 >= len(p.src) {
				return "", p.fail("bad escape")
			}
			esc := p.src[p.pos+1]
			p.pos += 2
			switch esc {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'v':
				b.WriteByte('\v')
			case '0':
				b.WriteByte(0)
			case 'x', 'u':
				size := 2
				if esc == 'u' {
					size = 4
				}
				if p.pos+size > len(p.src) {
					return "", p.fail("bad escape")
				}
				code, err := strconv.ParseUint(p.src[p.pos:p.pos+size], 16, 32)
				if err != nil {
					return "", p.fail("bad escape")
				}
				p.pos += size
				b.WriteRune(rune(code))
			default:
				b.WriteByte(esc)
			}
		default:
			_, size := utf8.DecodeRuneInString(p.src[p.pos:])
			b.WriteString(p.src[p.pos : p.pos+size])
			p.pos += size
		}
	}
	return "", p.fail("unterminated string")
}

func (p *serovalParser) fail(msg string) error {
	end := min(p.pos+40, len(p.src))
	start := min(p.pos, end)
	return fmt.Errorf("%w at %d (%s): %q", errSerovalSyntax, p.pos, msg, p.src[start:end])
}
