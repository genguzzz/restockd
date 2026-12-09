// Package updater 检查 GitHub 发布并在线升级 restockd。
//
// 服务以 restockd 用户在 systemd 沙箱里运行（ProtectSystem=strict），改不了 /opt 下的二进制也重启不了自己，
// 所以升级分两半：
//
//  1. 服务内：定期查 GitHub Releases（Checker）；用户选定版本后只在数据目录写一个请求文件（Request）。
//  2. root 侧：restockd-upgrade.path 监视该文件，触发 restockd-upgrade.service 运行「当前」二进制的
//     upgrade-helper 子命令（Helper）。它自己从 GitHub 下载该版本并按 checksums.txt 校验，运行一次
//     `version` 确认能启动，备份旧文件为 .prev 后原子替换并重启服务，等新进程写出健康标记；
//     超时或崩溃就换回旧二进制再重启。服务只能「请求某个正式版本」，交不出任意二进制给 root。
package updater

import (
	"regexp"
	"strconv"
	"strings"
)

// Version 当前版本，发布构建时由 -ldflags "-X .../updater.Version=vX.Y.Z" 写入；本地构建为 git describe 或 dev。
var Version = "dev"

var (
	tagRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)
	// baseRe 取任意版本串开头的 vX.Y.Z（git describe 形如 v0.2.0-3-gabc1234-dirty）。
	baseRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)`)
)

// ValidTag 是否正式发布版本号（vX.Y.Z，不含预发布后缀）；版本号会拼进下载地址，必须严格校验。
func ValidTag(tag string) bool { return tagRe.MatchString(tag) }

// IsRelease 当前版本是否正式发布构建（开发构建 / git describe 不是）。
func IsRelease(version string) bool { return ValidTag(version) }

func parse(version string) ([3]int, bool) {
	match := baseRe.FindStringSubmatch(strings.TrimSpace(version))
	if match == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := range out {
		out[i], _ = strconv.Atoi(match[i+1])
	}
	return out, true
}

// Newer 发布版本 tag 是否比 current 新。current 是 git describe 构建时按它所基于的版本比较；
// 无法解析（如 dev）时任何正式版本都算新。
func Newer(tag, current string) bool {
	next, ok := parse(tag)
	if !ok || !ValidTag(tag) {
		return false
	}
	now, ok := parse(current)
	if !ok {
		return true
	}
	for i := range next {
		if next[i] != now[i] {
			return next[i] > now[i]
		}
	}
	return false
}
