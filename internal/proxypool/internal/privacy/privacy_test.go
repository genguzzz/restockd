package privacy

import "testing"

func TestLuhn(t *testing.T) {
	for _, c := range []struct {
		in string
		ok bool
	}{{"4111111111111111", true}, {"4111 1111 1111 1111", true}, {"4111111111111112", false}, {"411111", false}} {
		if LuhnValid(c.in) != c.ok {
			t.Errorf("%s", c.in)
		}
	}
}

func TestRedact(t *testing.T) {
	cases := []struct{ in, want string }{
		{"card 4111 1111 1111 1111 end", "card [REDACTED_CARD]end"},
		{"card 4111-1111-1111-1111", "card [REDACTED_CARD]"},
		{"num 1234567890123 x", "num 1234567890123 x"},
		{"Authorization: Bearer abc.def", "Authorization: Bearer [REDACTED]"},
		{"x-api-key: sk-secret", "x-api-key: [REDACTED]"},
		{"key sk-abcdefghijklmnopqrst", "key [REDACTED_KEY]"},
		{"mail john.doe@example.com", "mail jo***@example.com"},
		{"call +1 (555) 123-4567", "call [REDACTED_PHONE]"},
		{"bot 123456789:AAAAAAAAAAAAAAAAAAAAAAAAAAAA", "bot [REDACTED_BOT_TOKEN]"},
	}
	for _, c := range cases {
		if got := RedactText(c.in); got != c.want {
			t.Errorf("RedactText(%q)=%q want %q", c.in, got, c.want)
		}
	}
	if got := RedactText("pw hunter22 here", "hunter22"); got != "pw [REDACTED] here" {
		t.Error(got)
	}
	if !ContainsPaymentCardNumber("x 5555555555554444 y") || ContainsPaymentCardNumber("x 5555555555554445") {
		t.Error("contains")
	}
}

func TestRedactEdge(t *testing.T) {
	for in, want := range map[string]string{
		"a 4111111111111111111111 b":        "a 4111111111111111111111 b",
		"4111111111111111 5555555555554444": "[REDACTED_CARD] [REDACTED_CARD]",
	} {
		if got := RedactText(in); got != want {
			t.Errorf("%q -> %q want %q", in, got, want)
		}
	}
}
