package htmlutil

import (
	"net/url"
	"slices"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestMatchOS(t *testing.T) {
	cases := []struct {
		name, want string
		match      bool
	}{
		{"Ubuntu-24.04.1-x64", "ubuntu 24", true},
		{"Debian 12 (Bookworm) Minimal", "Debian 12", true},
		{"Debian-11.1-x64", "debian 12", false},
		{"Rocky Linux 10.0", "rocky 10", true},
		{"CentOS-9-Stream-x64", "centos stream", true},
		{"Windows10-cn", "debian", false},
		{"Debian 12", "", false},
	}
	for _, c := range cases {
		if got := MatchOS(c.name, c.want); got != c.match {
			t.Errorf("MatchOS(%q, %q) = %v", c.name, c.want, got)
		}
	}
}

func TestParseMoney(t *testing.T) {
	cases := map[string]domain.Money{
		"¥1000.00CNY":   {Cents: 100000, Currency: "CNY"},
		"$1,234.50 USD": {Cents: 123450, Currency: "USD"},
		"$19.99 CAD":    {Cents: 1999, Currency: "CAD"},
		"12000 JPY":     {Cents: 1200000, Currency: "JPY"},
		"$22.36USD":     {Cents: 2236, Currency: "USD"},
		"¥149.00CNY":    {Cents: 14900, Currency: "CNY"},
	}
	for text, want := range cases {
		got, ok := ParseMoney(text, "USD")
		if !ok || got != want {
			t.Errorf("ParseMoney(%q) = %+v, %v; want %+v", text, got, ok, want)
		}
	}
}

func TestParseCycleChinese(t *testing.T) {
	cases := map[string]domain.BillingCycle{"每年": domain.CycleAnnually, "月缴": domain.CycleMonthly, "月繳": domain.CycleMonthly, "年繳": domain.CycleAnnually, "季繳": domain.CycleQuarterly, "每月": domain.CycleMonthly, "¥118 / 月": domain.CycleMonthly, "¥1132 / 年": domain.CycleAnnually, "每季": domain.CycleQuarterly, "每半年": domain.CycleSemiannually, "两年": domain.CycleBiennially, "兩年": domain.CycleBiennially, "Monthly": domain.CycleMonthly}
	for text, want := range cases {
		if got := ParseCycle(text); got != want {
			t.Errorf("ParseCycle(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestDetectPagePromos(t *testing.T) {
	doc, err := Parse([]byte(`<html><body>
		<input type="text" name="promocode" value="SPRING20" />
		<select name="promocode">
			<option value="">Select a promo</option>
			<option value="invalid code with spaces">Bad</option>
			<option value="SPRING20">Dup</option>
			<option value="VIP15">VIP 15% Off</option>
		</select>
		<button data-promocode="FLASH10">Apply</button>
	</body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	got := DetectPagePromos(doc)
	want := []string{"SPRING20", "VIP15", "FLASH10"}
	if !slices.Equal(got, want) {
		t.Fatalf("DetectPagePromos = %v, want %v", got, want)
	}
}

func TestSummarizeConfigureFormAndGateways(t *testing.T) {
	doc, err := Parse([]byte(`<html><body>
		<form id="frmConfigureProduct">
			<select name="billingcycle">
				<option value="monthly">Monthly $12.00 CAD</option>
				<option value="annually">Annually $240.00 CAD Save 17%</option>
			</select>
			<select name="configoption[35]">
				<option value="171">Debian 12</option>
				<option value="172">Ubuntu 24.04</option>
			</select>
			<label><input type="radio" name="configoption[99]" value="1" /> No Discount</label>
			<label><input type="radio" name="configoption[99]" value="2" /> Activity 20% Off</label>
			<input type="password" name="rootpw" value="secret" />
			<input type="radio" name="paymentmethod" value="alipay" />
			<input type="radio" name="paymentmethod" value="stripe" />
			<input type="radio" name="paymentmethod" value="alipay" />
		</form>
	</body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	form := doc.Find("#frmConfigureProduct")
	selected := url.Values{"configoption[35]": {"171"}, "configoption[99]": {"2"}}
	cycles, options := SummarizeConfigureForm(form, selected)
	wantCycles := []string{"monthly=Monthly $12.00 CAD", "annually=Annually $240.00 CAD Save 17%"}
	if !slices.Equal(cycles, wantCycles) {
		t.Fatalf("cycles = %v, want %v", cycles, wantCycles)
	}
	wantOpts := []string{"configoption[35]=171(Debian 12)", "configoption[99]=2(Activity 20% Off)"}
	if !slices.Equal(options, wantOpts) {
		t.Fatalf("options = %v, want %v", options, wantOpts)
	}
	gateways := ListGateways(form)
	wantGateways := []string{"alipay", "stripe"}
	if !slices.Equal(gateways, wantGateways) {
		t.Fatalf("gateways = %v, want %v", gateways, wantGateways)
	}
}
