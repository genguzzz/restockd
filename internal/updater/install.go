package updater

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

// UnitDir systemd 系统单元目录。
const UnitDir = "/etc/systemd/system"

// Units 生成升级器的单元：path 监视请求文件；service 以服务同一用户（不是 root）运行 upgrade-helper，
// 只能写二进制所在目录和数据目录；另给主服务加 Restart=always，helper 发 SIGTERM 后由 systemd 拉起新版本。
func Units(exe, dataDir, service, runAs string) map[string]string {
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
		"restockd-upgrade.service": fmt.Sprintf(`# 由 restockd-upgrade.path 触发：从 GitHub 下载所请求的正式版本并校验 sha256，替换 %[1]s，
# 给 %[3]s 发 SIGTERM 让 systemd 拉起新版本；新版本没起来就换回旧的。以 %[4]s 运行，不需要 root。
[Unit]
Description=restockd online upgrade helper

[Service]
Type=oneshot
User=%[4]s
ExecStart=%[1]s upgrade-helper -data %[2]s -service %[3]s
TimeoutStartSec=15min
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=%[5]s %[2]s
`, exe, dataDir, service, runAs, filepath.Dir(exe)),
		service + ".service.d/restockd-upgrade.conf": `# restockd-upgrade：升级器给服务发 SIGTERM 后要由 systemd 重新拉起
[Service]
Restart=always
`,
	}
}

// InstallUpgrader 一次性安装升级器（需要 root：写 systemd 单元）。之后升级全程以数据目录属主（服务用户）运行：
// 升级目录与二进制所在目录交给该用户，主服务仍是 ProtectSystem=strict，写不了自己的二进制。
func InstallUpgrader(exe, dataDir, service, unitDir string, systemctl func(args ...string) error) error {
	info, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read owner of %s", dataDir)
	}
	uid, gid := int(stat.Uid), int(stat.Gid)
	if uid == 0 {
		return fmt.Errorf("%s is owned by root; run restockd as its own user first", dataDir)
	}
	runAs := strconv.Itoa(uid)
	if u, err := user.LookupId(runAs); err == nil {
		runAs = u.Username
	}
	dir := Dir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, path := range []string{dir, filepath.Dir(exe), exe, exe + ".prev", exe + ".new"} {
		if err := os.Chown(path, uid, gid); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for name, content := range Units(exe, dataDir, service, runAs) {
		path := filepath.Join(unitDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", "--now", pathUnitName)
}
