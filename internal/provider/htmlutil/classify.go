package htmlutil

import (
	"regexp"
	"strings"
)

type classifyRule struct {
	pattern *regexp.Regexp
	label   string
}

var regionRules = []classifyRule{
	{regexp.MustCompile(`(?i)los\s*angeles|\blax\b|洛杉[矶磯]`), "美国 洛杉矶"},
	{regexp.MustCompile(`(?i)las\s*vegas|\blas\b|拉斯维加斯`), "美国 拉斯维加斯"},
	{regexp.MustCompile(`(?i)seattle|\bsea\b|西雅图`), "美国 西雅图"},
	{regexp.MustCompile(`(?i)washington|\bashburn\b|华盛顿`), "美国 华盛顿"},
	{regexp.MustCompile(`(?i)\bnyc\b|new\s*york|纽约`), "美国 纽约"},
	{regexp.MustCompile(`(?i)miami|迈阿密`), "美国 迈阿密"},
	{regexp.MustCompile(`(?i)tennessee|nashville|memphis|knoxville|chattanooga|田纳西`), "美国 田纳西"},
	{regexp.MustCompile(`(?i)odessa|dallas|texas|,\s*tx\b|得州|达拉斯`), "美国 得州"},
	{regexp.MustCompile(`(?i)san\s*jose|\bsjc\b|圣何塞`), "美国 圣何塞"},
	{regexp.MustCompile(`(?i)california|usa,?\s*ca\b|,\s*ca\b|lake\s*forest|corona|pomona|加州`), "美国 加州"},
	{regexp.MustCompile(`(?i)hong[\s_-]*kong|\bhkg\b|香港`), "中国香港"},
	{regexp.MustCompile(`(?i)tokyo|\btyo\b|[东東]京`), "日本 东京"},
	{regexp.MustCompile(`(?i)osaka|大阪`), "日本 大阪"},
	{regexp.MustCompile(`(?i)japan|\bjp\b|日本`), "日本"},
	{regexp.MustCompile(`(?i)frankfurt|\bfra\b|法兰克福`), "德国 法兰克福"},
	{regexp.MustCompile(`(?i)germany|\bde\b|德国|falkenstein|nuremberg|nürnberg|纽伦堡`), "德国"},
	{regexp.MustCompile(`(?i)amsterdam|\bams\b|阿姆斯特丹`), "荷兰 阿姆斯特丹"},
	{regexp.MustCompile(`(?i)queretaro|mexico|墨西哥`), "墨西哥"},
	{regexp.MustCompile(`(?i)singapore|\bsgp\b|新加坡`), "新加坡"},
	{regexp.MustCompile(`(?i)taiwan|taipei|台[湾灣]|台北`), "中国台湾"},
	{regexp.MustCompile(`(?i)korea|seoul|韩国|首尔`), "韩国 首尔"},
	{regexp.MustCompile(`(?i)london|united\s*kingdom|\buk\b|英国|伦敦`), "英国 伦敦"},
	{regexp.MustCompile(`(?i)dubai|\buae\b|迪拜`), "阿联酋 迪拜"},
	{regexp.MustCompile(`(?i)philippines|manila|菲律宾|马尼拉`), "菲律宾"},
	{regexp.MustCompile(`(?i)united\s*states|\busa\b|\bus\b|美国`), "美国"},
}

var (
	attPattern       = regexp.MustCompile(`(?i)at\s*&\s*t|\batt\b`)
	attDedicatedHint = regexp.MustCompile(`(?i)独享线路|独享带宽|dedicated\s*line`)
	attBizHint       = regexp.MustCompile(`(?i)商宽|商业|\bpro\b`)
	lineRules        = []classifyRule{
		{regexp.MustCompile(`(?i)verizon`), "Verizon 家宽"},
		{regexp.MustCompile(`(?i)\bcox\b`), "Cox 家宽"},
		{regexp.MustCompile(`(?i)frontier`), "Frontier 商宽"},
		{regexp.MustCompile(`(?i)softbank`), "SoftBank 家宽"},
		{regexp.MustCompile(`(?i)\bkddi\b`), "KDDI 家宽"},
		{regexp.MustCompile(`(?i)astound|wave`), "Astound/Wave 家宽"},
		{regexp.MustCompile(`(?i)netwest`), "NetWest 家宽"},
		{regexp.MustCompile(`(?i)pinnacle`), "Pinnacle 专线"},
		{regexp.MustCompile(`(?i)祖传鸡`), "祖传鸡"},
		{regexp.MustCompile(`(?i)\b5g\b|starlink`), "5G / Starlink"},
		{regexp.MustCompile(`(?i)dedicated\s*server|bare\s*metal|独服`), "独服 (Bare Metal)"},
		{regexp.MustCompile(`(?i)9929`), "CUII 9929"},
		{regexp.MustCompile(`(?i)cmin2`), "CMIN2"},
		{regexp.MustCompile(`(?i)cn2\s*gia|cn2`), "CN2 GIA"},
		{regexp.MustCompile(`(?i)\biij\b`), "IIJ"},
		{regexp.MustCompile(`(?i)\bbgp\b`), "BGP 优化"},
		{regexp.MustCompile(`(?i)\bidc\b`), "IDC 线路"},
	}
)

// NormalizeRegion 按优先级从若干文本线索中识别规范化地区标签；均未命中时返回首条非空线索（截短清理后）。
func NormalizeRegion(hints ...string) string {
	for _, hint := range hints {
		trimmed := CleanText(hint)
		if trimmed == "" {
			continue
		}
		for _, rule := range regionRules {
			if rule.pattern.MatchString(trimmed) {
				return rule.label
			}
		}
	}
	return ""
}

// InferLine 从名称 / 运营商 / 分组 / IP 类型等线索推断线路标签。
func InferLine(hints ...string) string {
	combined := strings.Join(hints, " ")
	for _, hint := range hints {
		trimmed := CleanText(hint)
		if trimmed == "" {
			continue
		}
		if attPattern.MatchString(trimmed) {
			switch {
			case attDedicatedHint.MatchString(combined):
				return "AT&T 独享"
			case attBizHint.MatchString(combined):
				return "AT&T 商宽"
			default:
				return "AT&T 家宽"
			}
		}
		for _, rule := range lineRules {
			if rule.pattern.MatchString(trimmed) {
				return rule.label
			}
		}
	}
	return ""
}
