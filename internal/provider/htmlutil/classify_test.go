package htmlutil

import "testing"

func TestNormalizeRegion(t *testing.T) {
	cases := []struct {
		hints []string
		want  string
	}{
		{[]string{"Los Angeles, United States"}, "美国 洛杉矶"},
		{[]string{"Hong Kong, China"}, "中国香港"},
		{[]string{"HKBN Dedicated Package", "hong-kong-broadband"}, "中国香港"},
		{[]string{"Tokyo, Japan"}, "日本 东京"},
		{[]string{"FRA-IDC Lite 轻量版", "US Las Vegas (Cox ISP)"}, "德国 法兰克福"},
		{[]string{"LAS-COX Lite 轻量版", "US Las Vegas (Cox ISP)"}, "美国 拉斯维加斯"},
		{[]string{"US-OC-LAKEFOREST"}, "美国 加州"},
		{[]string{"Japan, Tokyo (Residential)"}, "日本 东京"},
		{[]string{"USA, CA Random City/Subnet"}, "美国 加州"},
		{[]string{"Odessa, TX"}, "美国 得州"},
		{[]string{"Seattle, WA"}, "美国 西雅图"},
		{[]string{"Washington, DC"}, "美国 华盛顿"},
		{[]string{"NYC Metro"}, "美国 纽约"},
		{[]string{"Amsterdam"}, "荷兰 阿姆斯特丹"},
		{[]string{"Queretaro, Mexico"}, "墨西哥"},
	}
	for _, tc := range cases {
		if got := NormalizeRegion(tc.hints...); got != tc.want {
			t.Errorf("NormalizeRegion(%v) = %q, want %q", tc.hints, got, tc.want)
		}
	}
}

func TestInferLine(t *testing.T) {
	cases := []struct {
		hints []string
		want  string
	}{
		{[]string{"美国加州AT&T独享线路", "AT&T"}, "AT&T 独享"},
		{[]string{"美国加州 AT&T 商业宽带 PRO"}, "AT&T 商宽"},
		{[]string{"美国加州 AT&T 家宽"}, "AT&T 家宽"},
		{[]string{"Verizon FiOS Business"}, "Verizon 家宽"},
		{[]string{"LAS-COX Lite 轻量版"}, "Cox 家宽"},
		{[]string{"FRA-IDC Lite 轻量版"}, "IDC 线路"},
		{[]string{"Japan SoftBank Dynamic NAT VPS"}, "SoftBank 家宽"},
		{[]string{"JP KDDI Static Residential"}, "KDDI 家宽"},
		{[]string{"德国法兰克福大陆精品优化BGP(9929)"}, "CUII 9929"},
		{[]string{"Pinnacle 邀请制会员专线"}, "Pinnacle 专线"},
		{[]string{"JP - Osaka - IIJ"}, "IIJ"},
		{[]string{"Dedicated Server - HK"}, "独服 (Bare Metal)"},
	}
	for _, tc := range cases {
		if got := InferLine(tc.hints...); got != tc.want {
			t.Errorf("InferLine(%v) = %q, want %q", tc.hints, got, tc.want)
		}
	}
}
