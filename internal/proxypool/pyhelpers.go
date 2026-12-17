package proxypool

// Python str()/int()/splitlines/unquote/parse_qs/base64/json.dumps behaviour the subscription
// parser relies on. Everything here feeds NodeKey or decides which nodes parse, so it must keep
// producing byte-identical output for existing stored node keys.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/genguzzz/restockd/internal/proxypool/internal/jsonval"
)

// strOr is str(v or "").
func strOr(v any) string {
	if !jsonval.Bool(v) {
		return ""
	}
	return pyStr(v)
}

// pyFloatRepr is repr(float).
func pyFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // -d.ddde±XX
	neg := strings.HasPrefix(e, "-")
	e = strings.TrimPrefix(e, "-")
	mant, expStr, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expStr)
	digits := strings.Replace(mant, ".", "", 1)
	var out string
	if exp >= -4 && exp < 16 {
		if exp < 0 {
			out = "0." + strings.Repeat("0", -exp-1) + digits
		} else if len(digits) <= exp+1 {
			out = digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
		} else {
			out = digits[:exp+1] + "." + digits[exp+1:]
		}
	}
	if out == "" {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		sign := "+"
		if exp < 0 {
			sign = "-"
			exp = -exp
		}
		out = fmt.Sprintf("%se%s%02d", m, sign, exp)
	}
	if neg {
		out = "-" + out
	}
	return out
}

func isIntLiteral(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// pyQuoteRepr is repr(str).
func pyQuoteRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(q)
	return b.String()
}

func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		return pyQuoteRepr(s)
	}
	return pyStr(v)
}

// pyStr is str(v) for the JSON/YAML value types the parser sees.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return pyFloatRepr(x)
	case json.Number:
		if isIntLiteral(string(x)) {
			if n, ok := new(big.Int).SetString(string(x), 10); ok {
				return n.String()
			}
		}
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil && !math.IsInf(f, 0) {
			return string(x)
		}
		return pyFloatRepr(f)
	case []any:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = pyRepr(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = pyQuoteRepr(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys) // TODO(port): Python keeps insertion order here
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyQuoteRepr(k) + ": " + pyRepr(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case []any, []string:
		return "list"
	case map[string]any:
		return "dict"
	case string:
		return "str"
	}
	return fmt.Sprintf("%T", v)
}

// pyIntFromString is int(s) for a str: whitespace, sign, '_' between digits and any Unicode
// decimal digits are accepted, like Python.
func pyIntFromString(s string) (*big.Int, error) {
	bad := fmt.Errorf("invalid literal for int() with base 10: %s", pyQuoteRepr(s))
	t := jsonval.Strip(s)
	neg := false
	if t != "" && (t[0] == '+' || t[0] == '-') {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return nil, bad
	}
	var digits strings.Builder
	prevUnderscore := true // a leading '_' is invalid
	for _, r := range t {
		if r == '_' {
			if prevUnderscore {
				return nil, bad
			}
			prevUnderscore = true
			continue
		}
		d := unicodeDigit(r)
		if d < 0 {
			return nil, bad
		}
		digits.WriteByte(byte('0' + d))
		prevUnderscore = false
	}
	if prevUnderscore {
		return nil, bad
	}
	n, _ := new(big.Int).SetString(digits.String(), 10)
	if neg {
		n.Neg(n)
	}
	return n, nil
}

// unicodeDigit returns the decimal value of a Unicode Nd character, or -1.
func unicodeDigit(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	if !unicode.IsDigit(r) {
		return -1
	}
	// Nd characters come in contiguous runs of ten starting at zero.
	k := 0
	for p := r - 1; unicode.IsDigit(p); p-- {
		k++
	}
	return k % 10
}

var errIntOverflow = errors.New("Python int too large to convert to C int")

// pyInt is int(v).
func pyInt(v any) (int, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case uint64:
		return int(x), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, fmt.Errorf("cannot convert float %s to integer", pyFloatRepr(x))
		}
		if math.Abs(x) > math.MaxInt64/2 {
			return 0, errIntOverflow
		}
		return int(x), nil
	case json.Number:
		if isIntLiteral(string(x)) {
			return pyInt(string(x))
		}
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil && !math.IsInf(f, 0) {
			return 0, err
		}
		return pyInt(f)
	case string:
		n, err := pyIntFromString(x)
		if err != nil {
			return 0, err
		}
		if !n.IsInt64() || n.Int64() > math.MaxInt64/2 || n.Int64() < math.MinInt64/2 {
			return 0, errIntOverflow
		}
		return int(n.Int64()), nil
	}
	return 0, fmt.Errorf("int() argument must be a string, a bytes-like object or a real number, not '%s'", pyTypeName(v))
}

// ---------------------------------------------------------------- UTF-8 with errors="replace"

// decodeUTF8Replace is bytes.decode("utf-8", errors="replace"): each maximal invalid subpart
// becomes one U+FFFD, as CPython does.
func decodeUTF8Replace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || size > 1 {
			out.WriteRune(r)
			i += size
			continue
		}
		out.WriteRune(utf8.RuneError)
		i += invalidSubpartLen(b[i:])
	}
	return out.String()
}

func invalidSubpartLen(b []byte) int {
	c := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		need = 2
	case c == 0xED:
		need, hi = 2, 0x9F
	case c == 0xF0:
		need, lo = 3, 0x90
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	case c == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(b); k++ {
		cb := b[n]
		if k == 0 {
			if cb < lo || cb > hi {
				break
			}
		} else if cb < 0x80 || cb > 0xBF {
			break
		}
		n++
	}
	return n
}

// ---------------------------------------------------------------- urllib.parse

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// pyUnquote is urllib.parse.unquote (utf-8, errors="replace").
func pyUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out strings.Builder
	var pending []byte
	flush := func() {
		if len(pending) > 0 {
			out.WriteString(decodeUTF8Replace(pending))
			pending = pending[:0]
		}
	}
	for i := 0; i < len(s); {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			pending = append(pending, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 3
			continue
		}
		flush()
		out.WriteByte(s[i])
		i++
	}
	flush()
	return out.String()
}

// parseQS is urllib.parse.parse_qs(qs, keep_blank_values=keepBlank) with the default '&'
// separator.
func parseQS(qs string, keepBlank bool) map[string][]string {
	out := map[string][]string{}
	for _, nv := range strings.Split(qs, "&") {
		if nv == "" {
			continue
		}
		name, value, found := strings.Cut(nv, "=")
		if !found && !keepBlank {
			continue
		}
		if value != "" || keepBlank {
			k := pyUnquote(strings.ReplaceAll(name, "+", " "))
			out[k] = append(out[k], pyUnquote(strings.ReplaceAll(value, "+", " ")))
		}
	}
	return out
}

// ---------------------------------------------------------------- base64

// b64decode is _b64decode: whitespace removed, URL-safe alphabet folded, padding restored,
// base64.b64decode(validate=True).
func b64decode(raw string) ([]byte, error) {
	s := strings.Map(func(r rune) rune {
		switch {
		case jsonval.IsSpace(r):
			return -1
		case r == '-':
			return '+'
		case r == '_':
			return '/'
		}
		return r
	}, raw)
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}

// tryB64Text is _try_b64text: "" when the text is not base64 of valid UTF-8.
func tryB64Text(raw string) (string, bool) {
	b, err := b64decode(raw)
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	return string(b), true
}

// ---------------------------------------------------------------- JSON

// decodeJSON is json.loads: numbers stay exact (json.Number), trailing data is an error.
func decodeJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("Extra data")
	}
	return v, nil
}

// canonicalJSON is json.dumps(v, sort_keys=True, separators=(",", ":"), ensure_ascii=False).
func canonicalJSON(v any) []byte {
	var b bytes.Buffer
	writeCanonical(&b, v)
	return b.Bytes()
}

func writeJSONString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

func writeCanonical(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeJSONString(b, x)
	case int, int64, uint64:
		b.WriteString(pyStr(x))
	case float64:
		switch {
		case math.IsNaN(x):
			b.WriteString("NaN")
		case math.IsInf(x, 1):
			b.WriteString("Infinity")
		case math.IsInf(x, -1):
			b.WriteString("-Infinity")
		default:
			b.WriteString(pyFloatRepr(x))
		}
	case json.Number:
		if isIntLiteral(string(x)) {
			b.WriteString(pyStr(x))
		} else {
			f, _ := strconv.ParseFloat(string(x), 64)
			writeCanonical(b, f)
		}
	case []string:
		b.WriteByte('[')
		for i, it := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, it)
		}
		b.WriteByte(']')
	case []any:
		b.WriteByte('[')
		for i, it := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, it)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys) // UTF-8 byte order == code point order, as Python sorts str
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, k)
			b.WriteByte(':')
			writeCanonical(b, x[k])
		}
		b.WriteByte('}')
	default:
		raw, _ := json.Marshal(x)
		b.Write(raw)
	}
}

func asMap(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}
