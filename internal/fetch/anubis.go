package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// anubisMaxDifficulty 自己算工作量证明的难度上限（前导 0 的十六进制位数）：5 位约 100 万次哈希、不到 1 秒；
// 更高的交给换出口处理。
const anubisMaxDifficulty = 5

var (
	anubisChallengeRe = regexp.MustCompile(`(?s)<script id="anubis_challenge"[^>]*>(.*?)</script>`)
	anubisPrefixRe    = regexp.MustCompile(`(?s)<script id="anubis_base_prefix"[^>]*>(.*?)</script>`)
)

// anubisChallenge Anubis 质询页内嵌的 JSON（v1.2x：challenge 是对象，更早的版本是字符串）。
type anubisChallenge struct {
	Rules struct {
		Algorithm  string `json:"algorithm"`
		Difficulty int    `json:"difficulty"`
	} `json:"rules"`
	Challenge json.RawMessage `json:"challenge"`
}

// AnubisPassURL 解出 Anubis 质询页的工作量证明（与页面脚本做的事相同：找一个 nonce 使
// sha256(randomData + nonce) 以 difficulty 个 0 开头），返回提交答案的地址；GET 它会种下通行 Cookie
// 并跳回原页面。认不出的页面、不支持的算法或难度过高时返回 false。
func AnubisPassURL(resp *Response) (string, bool) {
	if resp == nil {
		return "", false
	}
	match := anubisChallengeRe.FindSubmatch(resp.Body)
	if match == nil {
		return "", false
	}
	var parsed anubisChallenge
	if err := json.Unmarshal(match[1], &parsed); err != nil {
		return "", false
	}
	var id, data string
	var detail struct {
		ID         string `json:"id"`
		RandomData string `json:"randomData"`
	}
	if err := json.Unmarshal(parsed.Challenge, &detail); err == nil && detail.RandomData != "" {
		id, data = detail.ID, detail.RandomData
	} else if err := json.Unmarshal(parsed.Challenge, &data); err != nil || data == "" {
		return "", false
	}
	difficulty := parsed.Rules.Difficulty
	if algorithm := parsed.Rules.Algorithm; (algorithm != "fast" && algorithm != "slow") || difficulty < 0 || difficulty > anubisMaxDifficulty {
		return "", false
	}
	page, err := url.Parse(resp.URL)
	if err != nil || page.Host == "" {
		return "", false
	}
	prefix := ""
	if m := anubisPrefixRe.FindSubmatch(resp.Body); m != nil {
		_ = json.Unmarshal(m[1], &prefix)
	}
	zeros := strings.Repeat("0", difficulty)
	for nonce := 0; nonce < 1<<26; nonce++ {
		sum := sha256.Sum256([]byte(data + strconv.Itoa(nonce)))
		hash := hex.EncodeToString(sum[:])
		if !strings.HasPrefix(hash, zeros) {
			continue
		}
		query := url.Values{"response": {hash}, "nonce": {strconv.Itoa(nonce)}, "redir": {resp.URL}, "elapsedTime": {strconv.Itoa(200 + nonce%400)}}
		if id != "" {
			query.Set("id", id)
		}
		pass := url.URL{Scheme: page.Scheme, Host: page.Host, Path: strings.TrimRight(prefix, "/") + "/.within.website/x/cmd/anubis/api/pass-challenge", RawQuery: query.Encode()}
		return pass.String(), true
	}
	return "", false
}
