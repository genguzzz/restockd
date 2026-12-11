package htmlutil

import "testing"

func TestTextWithCFEmail(t *testing.T) {
	doc, err := Parse([]byte(`<span class="em">genguforvmiss&#43;<a href="/cdn-cgi/l/email-protection" class="__cf_email__" data-cfemail="afd999d9dfdc9f9eefc8c2cec6c381ccc0c2">[email&#160;protected]</a></span>`))
	if err != nil {
		t.Fatal(err)
	}
	if got := TextWithCFEmail(doc.Find("span.em")); got != "genguforvmiss+v6vps01@gmail.com" {
		t.Fatalf("got %q", got)
	}
	if got := DecodeCFEmail("zz"); got != "" {
		t.Fatalf("bad hex decoded to %q", got)
	}
}
