// Package jsonval converts loosely typed values decoded from JSON (or YAML) into Go strings,
// booleans, integers and timestamps. It is the one place the service defines what a "truthy"
// value is, how a number prints, and which ISO timestamp format is stored.
package jsonval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Bool reports whether v is set: nil, false, "", zero numbers and empty lists or maps are false.
func Bool(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case int32:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return rv.Len() > 0
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() != 0
	}
	return true
}

// Or returns the first set value (see Bool), else the last one.
func Or(vals ...any) any {
	for _, v := range vals {
		if Bool(v) {
			return v
		}
	}
	if len(vals) == 0 {
		return nil
	}
	return vals[len(vals)-1]
}

// String renders v as text: nil is "", integral numbers print without a fraction, booleans are
// "true"/"false", and lists or maps are JSON.
func String(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return formatFloat(x)
	case float32:
		return formatFloat(float64(x))
	case json.Number:
		return x.String()
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		return string(b)
	}
	return fmt.Sprint(v)
}

func formatFloat(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e18 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// StringOr is String(v), or def when v is not set (see Bool).
func StringOr(v any, def string) string {
	if !Bool(v) {
		return def
	}
	return String(v)
}

// ErrNotInt is returned by Int for a value that is not an integer.
var ErrNotInt = errors.New("not an integer")

// Int reads an integer: Go integers, integral floats (JSON numbers) and decimal strings
// (surrounding whitespace allowed). Anything else is an error wrapping ErrNotInt.
func Int(v any) (int, error) {
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case int32:
		return int(x), nil
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e18 {
			return int(x), nil
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), nil
		}
		if f, err := x.Float64(); err == nil {
			return Int(f)
		}
	case string:
		if n, err := strconv.Atoi(Strip(x)); err == nil {
			return n, nil
		}
		return 0, fmt.Errorf("%w: %q", ErrNotInt, x)
	}
	return 0, fmt.Errorf("%w: %s", ErrNotInt, String(v))
}

// IsSpace is Unicode white space plus the ASCII separators \x1c-\x1f.
func IsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// Strip trims IsSpace characters from both ends of s.
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// TruncRunes returns the first n code points of s.
func TruncRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// SplitLines splits s at every Unicode line boundary (\n, \r\n, \r, \v, \f, \x1c-\x1e, NEL,
// LS, PS), dropping the separators. Subscription node keys depend on this exact set.
func SplitLines(s string) []string {
	var out []string
	start := 0
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			i += size
			start = i
			continue
		case '\r':
			out = append(out, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// isoLayout is the stored timestamp format: UTC with fixed microseconds, so stored values also
// sort correctly as strings.
const isoLayout = "2006-01-02T15:04:05.000000Z"

// FormatISO formats t in the stored timestamp format.
func FormatISO(t time.Time) string { return t.UTC().Format(isoLayout) }

// NowISO is FormatISO(time.Now()).
func NowISO() string { return FormatISO(time.Now()) }

// parseLayouts covers every timestamp the service has written ("...Z" with 0, 3 or 6 fraction
// digits, "+00:00" offsets) and what the panel sends (toISOString, datetime-local).
var parseLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02",
}

// ParseISO parses an ISO-8601 timestamp; a value without a zone is taken as UTC.
func ParseISO(s string) (time.Time, bool) {
	s = Strip(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range parseLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// Get returns m[key], or def when the key is absent.
func Get(m map[string]any, key string, def any) any {
	if v, ok := m[key]; ok {
		return v
	}
	return def
}
