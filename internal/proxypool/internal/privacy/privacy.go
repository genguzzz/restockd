// Package privacy is backend/privacy.py: Luhn check and secret/PII redaction for logs.
// (GO_PORT.md maps privacy.py to internal/engine; it lives in its own package so cards,
// notify and the logger can use it without importing the engine.)
package privacy

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	TelegramTokenRE = regexp.MustCompile(`\b\d{6,12}:[A-Za-z0-9_-]{20,}\b`)
	BearerRE        = regexp.MustCompile(`(?i)(Bearer\s+)[^\s"']+`)
	APIKeyHeaderRE  = regexp.MustCompile(`(?i)(x-api-key\s*[:=]\s*)[^\s"',;]+`)
	SKTokenRE       = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	EmailRE         = regexp.MustCompile(`\b([A-Za-z0-9._%+-]{1,2})[A-Za-z0-9._%+-]*@([A-Za-z0-9.-]+\.[A-Za-z]{2,})\b`)
	PhoneRE         = regexp.MustCompile(`\+\d[\d\s\-()]{7,}\d`)
	nonDigitRE      = regexp.MustCompile(`\D`)
)

// ProhibitedDataError is raised when a caller submits disallowed data to a restricted endpoint.
type ProhibitedDataError struct{ Msg string }

func (e *ProhibitedDataError) Error() string { return e.Msg }

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// Digits strips every non-digit.
func Digits(s string) string { return nonDigitRE.ReplaceAllString(s, "") }

// LuhnValid is luhn_valid.
func LuhnValid(digits string) bool {
	d := Digits(digits)
	if len(d) < 13 || len(d) > 19 {
		return false
	}
	total, alt := 0, false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if alt {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		total += n
		alt = !alt
	}
	return total%10 == 0
}

// cardCandidates emulates CARD_CANDIDATE_RE = (?<!\d)(?:\d[ -]?){13,19}(?!\d) with finditer
// semantics, returning [start,end) spans.
func cardCandidates(s string) [][2]int {
	var out [][2]int
	i := 0
	for i < len(s) {
		if !isDigit(s[i]) || (i > 0 && isDigit(s[i-1])) {
			i++
			continue
		}
		// collect tokens: digit + optional separator
		type tok struct{ digitEnd, end int }
		var toks []tok
		j := i
		for len(toks) < 19 && j < len(s) && isDigit(s[j]) {
			t := tok{digitEnd: j + 1, end: j + 1}
			if j+1 < len(s) && (s[j+1] == ' ' || s[j+1] == '-') {
				t.end = j + 2
			}
			toks = append(toks, t)
			j = t.end
		}
		matched := -1
		for k := len(toks); k >= 13 && matched < 0; k-- {
			t := toks[k-1]
			if t.end >= len(s) || !isDigit(s[t.end]) {
				matched = t.end
			} else if t.end != t.digitEnd {
				matched = t.digitEnd // next char is the separator
			} else if t.digitEnd >= len(s) || !isDigit(s[t.digitEnd]) {
				matched = t.digitEnd
			}
		}
		if matched >= 0 {
			out = append(out, [2]int{i, matched})
			i = matched
			continue
		}
		i++
	}
	return out
}

// ContainsPaymentCardNumber is contains_payment_card_number.
func ContainsPaymentCardNumber(text string) bool {
	for _, sp := range cardCandidates(text) {
		if LuhnValid(text[sp[0]:sp[1]]) {
			return true
		}
	}
	return false
}

// AssertNoProhibitedPayload validates allowed keys on simple control endpoints (nil = any).
func AssertNoProhibitedPayload(data any, allowKeys map[string]bool) error {
	m, ok := data.(map[string]any)
	if !ok || allowKeys == nil {
		return nil
	}
	for k := range m {
		if !allowKeys[k] {
			return &ProhibitedDataError{fmt.Sprintf("unexpected field: %s", k)}
		}
	}
	return nil
}

// RedactText removes tokens, payment-card candidates, emails, and phones from log strings.
func RedactText(text string, extraSecrets ...string) string {
	out := text
	for _, s := range extraSecrets {
		if s != "" && len([]rune(s)) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = TelegramTokenRE.ReplaceAllString(out, "[REDACTED_BOT_TOKEN]")
	out = BearerRE.ReplaceAllString(out, "${1}[REDACTED]")
	out = APIKeyHeaderRE.ReplaceAllString(out, "${1}[REDACTED]")
	out = SKTokenRE.ReplaceAllString(out, "[REDACTED_KEY]")
	if spans := cardCandidates(out); len(spans) > 0 {
		var b strings.Builder
		last := 0
		for _, sp := range spans {
			b.WriteString(out[last:sp[0]])
			if LuhnValid(out[sp[0]:sp[1]]) {
				b.WriteString("[REDACTED_CARD]")
			} else {
				b.WriteString(out[sp[0]:sp[1]])
			}
			last = sp[1]
		}
		b.WriteString(out[last:])
		out = b.String()
	}
	out = EmailRE.ReplaceAllString(out, "${1}***@${2}")
	out = PhoneRE.ReplaceAllString(out, "[REDACTED_PHONE]")
	return out
}
