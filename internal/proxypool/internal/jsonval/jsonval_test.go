package jsonval

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestBool(t *testing.T) {
	for _, v := range []any{nil, false, "", 0, 0.0, json.Number("0"), []any{}, map[string]any{}, []string{}} {
		if Bool(v) {
			t.Errorf("Bool(%#v) = true", v)
		}
	}
	for _, v := range []any{true, "x", 1, -0.5, json.Number("2"), []any{1}, map[string]any{"a": 1}, []string{"a"}} {
		if !Bool(v) {
			t.Errorf("Bool(%#v) = false", v)
		}
	}
	if got := Or(nil, "", "a", "b"); got != "a" {
		t.Errorf("Or = %v", got)
	}
	if got := Or(nil, 0); got != 0 {
		t.Errorf("Or falsy = %v", got)
	}
}

func TestString(t *testing.T) {
	cases := map[string]any{
		"": nil, "abc": "abc", "true": true, "false": false, "1": 1.0, "2.5": 2.5, "-3": -3,
		"7": json.Number("7"), `{"a":1}`: map[string]any{"a": 1}, `[1,"x"]`: []any{1, "x"},
	}
	for want, v := range cases {
		if got := String(v); got != want {
			t.Errorf("String(%#v) = %q, want %q", v, got, want)
		}
	}
	if got := StringOr(0, "d"); got != "d" {
		t.Errorf("StringOr(0) = %q", got)
	}
}

func TestInt(t *testing.T) {
	ok := map[int]any{5: 5, 6: 6.0, 7: json.Number("7"), 8: " 8 ", -9: "-9"}
	for want, v := range ok {
		if got, err := Int(v); err != nil || got != want {
			t.Errorf("Int(%#v) = %d, %v", v, got, err)
		}
	}
	for _, v := range []any{nil, true, 1.5, "x", "1.0", "", []any{}} {
		if _, err := Int(v); !errors.Is(err, ErrNotInt) {
			t.Errorf("Int(%#v) err = %v", v, err)
		}
	}
}

func TestStripAndTrunc(t *testing.T) {
	if got := Strip("\x1c　 a b\t\n"); got != "a b" {
		t.Errorf("Strip = %q", got)
	}
	if got := TruncRunes("héllo", 2); got != "hé" {
		t.Errorf("TruncRunes = %q", got)
	}
	if got := TruncRunes("ab", 5); got != "ab" {
		t.Errorf("TruncRunes short = %q", got)
	}
}

func TestSplitLines(t *testing.T) {
	if got := SplitLines("a\r\nb\rc\n\nd\u2028e\x1cf\n"); !reflect.DeepEqual(got, []string{"a", "b", "c", "", "d", "e", "f"}) {
		t.Fatal(got)
	}
}

func TestISO(t *testing.T) {
	ts := time.Date(2025, 1, 2, 3, 4, 5, 6000, time.UTC)
	if got := FormatISO(ts); got != "2025-01-02T03:04:05.000006Z" {
		t.Errorf("FormatISO = %q", got)
	}
	for _, s := range []string{
		"2025-01-02T03:04:05Z", "2025-01-02T03:04:05.000Z", "2025-01-02T03:04:05.000000Z",
		"2025-01-02T03:04:05+00:00", "2025-01-02T04:04:05+01:00", "2025-01-02T03:04:05",
		"2025-01-02 03:04:05", " 2025-01-02T03:04:05.000000+00:00 ",
	} {
		got, ok := ParseISO(s)
		if !ok || !got.Equal(ts.Truncate(time.Second)) {
			t.Errorf("ParseISO(%q) = %v, %v", s, got, ok)
		}
	}
	if got, ok := ParseISO("2025-01-02T03:04"); !ok || got.Minute() != 4 {
		t.Errorf("ParseISO minutes = %v %v", got, ok)
	}
	if got, ok := ParseISO("2025-01-02"); !ok || got.Day() != 2 {
		t.Errorf("ParseISO date = %v %v", got, ok)
	}
	for _, s := range []string{"", "nope", "2025-13-01T00:00:00Z"} {
		if _, ok := ParseISO(s); ok {
			t.Errorf("ParseISO(%q) ok", s)
		}
	}
}
