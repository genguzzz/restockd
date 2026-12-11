package htmlutil

import (
	"encoding/hex"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// DecodeCFEmail 还原 Cloudflare 邮箱混淆（data-cfemail：十六进制，首字节为 XOR 密钥）；格式不对返回空串。
func DecodeCFEmail(encoded string) string {
	raw, err := hex.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(raw) < 2 {
		return ""
	}
	out := make([]byte, len(raw)-1)
	for i, b := range raw[1:] {
		out[i] = b ^ raw[0]
	}
	return string(out)
}

// TextWithCFEmail 取节点文本，其中被 Cloudflare 混淆的邮箱（a.__cf_email__ / [data-cfemail]）换成原文。
// 「genguforvmiss+<a data-cfemail=…>」这类只混淆了一段的写法也能拼回完整地址。
func TextWithCFEmail(sel *goquery.Selection) string {
	var b strings.Builder
	var walk func(*goquery.Selection)
	walk = func(node *goquery.Selection) {
		node.Contents().Each(func(_ int, child *goquery.Selection) {
			if encoded, ok := child.Attr("data-cfemail"); ok {
				b.WriteString(DecodeCFEmail(encoded))
				return
			}
			if goquery.NodeName(child) == "#text" {
				b.WriteString(child.Text())
				return
			}
			walk(child)
		})
	}
	walk(sel)
	return CleanText(b.String())
}
