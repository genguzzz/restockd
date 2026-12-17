package proxypool

import (
	"fmt"
	"log/slog"
)

// 内置 sing-box 启动失败的重试预算：RestartWindowSeconds 秒内最多重试 MaxRestartsInWindow 次。
const (
	RestartWindowSeconds = 300
	MaxRestartsInWindow  = 5
)

func logWarning(format string, a ...any) {
	slog.Default().With("logger", "proxypool").Warn(fmt.Sprintf(format, a...))
}

// BuildSingboxConfig 每个节点一个本机 mixed 入站（HTTP + SOCKS5 同端口），路由到该节点的出站。
// 节点需要 "id"、"local_port" 和 "outbound"。
func BuildSingboxConfig(nodes []map[string]any) map[string]any {
	inbounds := []any{}
	outbounds := []any{}
	rules := []any{}
	for _, node := range nodes {
		nid := fmt.Sprint(node["id"])
		inbounds = append(inbounds, map[string]any{
			"type":        "mixed",
			"tag":         "in-" + nid,
			"listen":      "127.0.0.1",
			"listen_port": node["local_port"],
		})
		ob := map[string]any{}
		if src, ok := asMap(node["outbound"]); ok {
			for k, v := range src {
				ob[k] = v
			}
		}
		ob["tag"] = "out-" + nid
		outbounds = append(outbounds, ob)
		rules = append(rules, map[string]any{"inbound": []any{"in-" + nid}, "action": "route", "outbound": "out-" + nid})
	}
	outbounds = append(outbounds, map[string]any{"type": "direct", "tag": "direct"})
	return map[string]any{
		"log": map[string]any{"level": "warn", "timestamp": true},
		"dns": map[string]any{
			"servers": []any{map[string]any{"type": "local", "tag": "local"}},
			"final":   "local",
		},
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route":     map[string]any{"rules": rules, "final": "direct", "default_domain_resolver": "local"},
	}
}

// Runner 节点池需要的 sing-box 运行器（内嵌的 SingBoxRunner，测试里用假的）。
type Runner interface {
	Status() map[string]any
	// Apply 按 config 启动 / 重启 / 停止 sing-box（nil = 没有节点）；返回错误文本或 ""。
	Apply(config map[string]any) string
	Shutdown()
}
