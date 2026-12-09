package updater

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// UnitDir systemd 系统单元目录。
const UnitDir = "/etc/systemd/system"

// Units 生成升级器的两个 systemd 单元：path 监视请求文件，service 以 root 跑 upgrade-helper。
func Units(exe, dataDir, service string) map[string]string {
	request := filepath.Join(Dir(dataDir), requestFile)
	return map[string]string{
		pathUnitName: fmt.Sprintf(`# restockd 在线升级：界面里点「升级」会写 %[1]s，由 restockd-upgrade.service 执行。
[Unit]
Description=restockd online upgrade trigger

[Path]
PathExists=%[1]s
Unit=restockd-upgrade.service

[Install]
WantedBy=multi-user.target
`, request),
		"restockd-upgrade.service": fmt.Sprintf(`# 由 restockd-upgrade.path 触发：下载并校验所请求的正式版本，替换 %[1]s 并重启 %[3]s，失败自动回滚。
[Unit]
Description=restockd online upgrade helper

[Service]
Type=oneshot
ExecStart=%[1]s upgrade-helper -data %[2]s -service %[3]s
TimeoutStartSec=15min
`, exe, dataDir, service),
	}
}

// InstallUpgrader 写入升级器单元并启用（root 执行）。升级目录归数据目录的属主，服务才能写请求。
func InstallUpgrader(exe, dataDir, service, unitDir string, systemctl func(args ...string) error) error {
	dir := Dir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(dataDir); err == nil {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if err := os.Chown(dir, int(stat.Uid), int(stat.Gid)); err != nil {
				return err
			}
		}
	}
	for name, content := range Units(exe, dataDir, service) {
		if err := os.WriteFile(filepath.Join(unitDir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", "--now", pathUnitName)
}
