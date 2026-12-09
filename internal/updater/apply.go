package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 升级目录 <data>/upgrade 里的文件：服务写 request.json 与 healthy.json，helper（root）写 running.json 与 result.json。
const (
	dirName      = "upgrade"
	requestFile  = "request.json"
	runningFile  = "running.json"
	resultFile   = "result.json"
	healthyFile  = "healthy.json"
	pathUnitName = "restockd-upgrade.path"
)

// 升级结果状态。
const (
	StateSuccess    = "success"
	StateRolledBack = "rolled_back"
	StateFailed     = "failed"
)

// Mode 当前部署能否在线升级。
const (
	ModeSystemd    = "systemd"    // 已安装 restockd-upgrade.path，可一键升级
	ModeNoHelper   = "no_helper"  // systemd 部署但没装升级器：提示安装命令
	ModeSupervisor = "supervisor" // Docker 镜像（restockd supervise 托管）：可一键升级，新版本下载到数据卷
	ModeContainer  = "container"  // 其它容器启动方式：拉新镜像重建容器
	ModeDev        = "dev"        // 其它（本地开发等）：只提示有新版本
)

// Dir 数据目录下的升级目录。
func Dir(dataDir string) string { return filepath.Join(dataDir, dirName) }

// Request 一次升级请求（服务写，helper 读）。
type Request struct {
	Tag         string    `json:"tag"`
	From        string    `json:"from"`
	RequestedAt time.Time `json:"requested_at"`
}

// Result helper 留下的结果。
type Result struct {
	Tag        string    `json:"tag"`
	From       string    `json:"from"`
	State      string    `json:"state"`
	Message    string    `json:"message,omitempty"`
	FinishedAt time.Time `json:"finished_at"`
}

// Status 服务视角的升级状态。
type Status struct {
	Mode string `json:"mode"`
	// Hint 不能一键升级时的操作说明（命令）。
	Hint string `json:"hint,omitempty"`
	// Pending 已提交请求、helper 还没接手；Running helper 正在升级（含目标版本）。
	Pending *Request `json:"pending,omitempty"`
	Running *Request `json:"running,omitempty"`
	Last    *Result  `json:"last,omitempty"`
}

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// writeJSON 先写临时文件再改名，读方不会看到半个文件。
func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// staleAfter 超过这么久的请求 / 运行标记视为 helper 已死（升级最长约 10 分钟）。
const staleAfter = 15 * time.Minute

// DetectMode 判断部署方式：容器（RESTOCKD_CONTAINER=1）、装了升级器的 systemd、没装的 systemd、其它。
func DetectMode(unitDir string) string {
	if os.Getenv(SupervisedEnv) == "1" {
		return ModeSupervisor
	}
	if os.Getenv("RESTOCKD_CONTAINER") == "1" {
		return ModeContainer
	}
	if _, err := os.Stat(filepath.Join(unitDir, pathUnitName)); err == nil {
		return ModeSystemd
	}
	if os.Getenv("INVOCATION_ID") != "" { // systemd 启动的服务都有
		return ModeNoHelper
	}
	return ModeDev
}

// ReadStatus 读取升级目录。
func ReadStatus(dataDir, mode string, now time.Time) Status {
	dir := Dir(dataDir)
	status := Status{Mode: mode}
	switch mode {
	case ModeContainer:
		status.Hint = "docker compose pull && docker compose up -d"
	case ModeNoHelper, ModeDev:
		exe, _ := os.Executable()
		if exe == "" {
			exe = "/opt/restockd/restockd"
		}
		status.Hint = fmt.Sprintf("sudo %s install-upgrader -data %s", exe, dataDir)
	}
	var request Request
	if readJSON(filepath.Join(dir, requestFile), &request) == nil && now.Sub(request.RequestedAt) < staleAfter {
		status.Pending = &request
	}
	var running Request
	if readJSON(filepath.Join(dir, runningFile), &running) == nil && now.Sub(running.RequestedAt) < staleAfter {
		status.Running = &running
	}
	var last Result
	if readJSON(filepath.Join(dir, resultFile), &last) == nil {
		status.Last = &last
	}
	return status
}

// ErrBusy 已有升级在进行。
var ErrBusy = errors.New("an upgrade is already in progress")

// RequestUpgrade 提交升级请求：写 request.json，由 restockd-upgrade.path 触发 helper。
func RequestUpgrade(dataDir, tag, from string, now time.Time) error {
	if !ValidTag(tag) {
		return fmt.Errorf("invalid release tag %q", tag)
	}
	status := ReadStatus(dataDir, ModeSystemd, now) // 只看 pending / running
	if status.Pending != nil || status.Running != nil {
		return ErrBusy
	}
	dir := Dir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, requestFile), Request{Tag: tag, From: from, RequestedAt: now.UTC()})
}

// Healthy 服务就绪标记。
type Healthy struct {
	Version string    `json:"version"`
	PID     int       `json:"pid"`
	At      time.Time `json:"at"`
}

// MarkHealthy 服务完全启动（已监听端口）后调用；helper 等它确认新版本可用。
func MarkHealthy(dataDir, version string) error {
	dir := Dir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, healthyFile), Healthy{Version: version, PID: os.Getpid(), At: time.Now().UTC()})
}

// HelperEnv helper 的外部依赖（测试替换）。
type HelperEnv struct {
	Source Source
	// Target 要替换的二进制；默认当前可执行文件。
	Target string
	Arch   string
	// Systemctl 执行 systemctl 子命令（只用到无需特权的 is-active）；默认真实命令。
	Systemctl func(args ...string) error
	// Restart 重启服务；默认给服务主进程发 SIGTERM，由 Restart=always 拉起（helper 与服务同一用户，不需要 root）。
	Restart func(service string) error
	// Version 运行 `<bin> version` 取版本号。
	Version func(bin string) (string, error)
	// HealthTimeout 等新进程健康的上限；StableFor 健康后还要保持运行多久。
	HealthTimeout, StableFor, Poll time.Duration
	Now                            func() time.Time
	Log                            func(format string, args ...any)
}

func (e *HelperEnv) defaults() error {
	if e.Target == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if exe, err = filepath.EvalSymlinks(exe); err != nil {
			return err
		}
		e.Target = exe
	}
	if e.Arch == "" {
		e.Arch = runtime.GOARCH
	}
	if e.Systemctl == nil {
		e.Systemctl = func(args ...string) error {
			out, err := exec.Command("systemctl", args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	if e.Restart == nil {
		e.Restart = restartBySignal
	}
	if e.Version == nil {
		e.Version = BinaryVersion
	}
	if e.HealthTimeout == 0 {
		e.HealthTimeout = 90 * time.Second
	}
	if e.StableFor == 0 {
		e.StableFor = 5 * time.Second
	}
	if e.Poll == 0 {
		e.Poll = time.Second
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Log == nil {
		e.Log = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
	}
	return nil
}

// restartBySignal 查服务主进程并发 SIGTERM；systemd 按 Restart=always 重新拉起。
func restartBySignal(service string) error {
	out, err := exec.Command("systemctl", "show", "-p", "MainPID", "--value", service).Output()
	if err != nil {
		return fmt.Errorf("systemctl show %s: %w", service, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("%s MainPID %q: %w", service, strings.TrimSpace(string(out)), err)
	}
	if pid == 0 {
		return nil // 正在被 systemd 重新拉起，会直接用上新的二进制
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal %s (pid %d): %w", service, pid, err)
	}
	return nil
}

// BinaryVersion 运行 `<bin> version`（输出「restockd vX.Y.Z」），返回版本号。
func BinaryVersion(bin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return "", fmt.Errorf("%s version: %w", bin, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return "", fmt.Errorf("%s version: unexpected output %q", bin, out)
	}
	return fields[1], nil
}

// Helper 执行一次升级请求（以服务同一用户运行，restockd-upgrade.service 调用）。没有请求时直接返回。
func Helper(ctx context.Context, dataDir, service string, env HelperEnv) error {
	if err := env.defaults(); err != nil {
		return err
	}
	dir := Dir(dataDir)
	requestPath := filepath.Join(dir, requestFile)
	var request Request
	if err := readJSON(requestPath, &request); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		os.Remove(requestPath)
		return fmt.Errorf("read request: %w", err)
	}
	// 先删请求：path 单元在文件存在时会反复触发
	if err := os.Remove(requestPath); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, runningFile), Request{Tag: request.Tag, From: request.From, RequestedAt: env.Now().UTC()}); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(dir, runningFile))
	result := Result{Tag: request.Tag, From: request.From}
	state, err := upgrade(ctx, dir, service, request.Tag, &env)
	result.State = state
	if err != nil {
		result.Message = err.Error()
		env.Log("upgrade to %s: %s: %v", request.Tag, state, err)
	} else {
		env.Log("upgraded to %s", request.Tag)
	}
	result.FinishedAt = env.Now().UTC()
	if werr := writeJSON(filepath.Join(dir, resultFile), result); werr != nil && err == nil {
		err = werr
	}
	return err
}

// upgrade 下载、校验、替换、重启、等待健康；失败时回滚。返回结果状态。
func upgrade(ctx context.Context, dir, service, tag string, env *HelperEnv) (string, error) {
	if !ValidTag(tag) {
		return StateFailed, fmt.Errorf("invalid release tag %q", tag)
	}
	staged := env.Target + ".new"
	env.Log("downloading %s (%s)", tag, AssetName(env.Arch))
	downloadCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err := env.Source.Download(downloadCtx, tag, env.Arch, staged)
	cancel()
	if err != nil {
		return StateFailed, fmt.Errorf("download: %w", err)
	}
	defer os.Remove(staged)
	if version, err := env.Version(staged); err != nil {
		return StateFailed, fmt.Errorf("new binary does not run: %w", err)
	} else if version != tag {
		return StateFailed, fmt.Errorf("new binary reports %s, want %s", version, tag)
	}
	previous := env.Target + ".prev"
	if err := copyFile(env.Target, previous); err != nil {
		return StateFailed, fmt.Errorf("backup current binary: %w", err)
	}
	if err := os.Rename(staged, env.Target); err != nil {
		return StateFailed, fmt.Errorf("install: %w", err)
	}
	healthPath := filepath.Join(dir, healthyFile)
	os.Remove(healthPath)
	if err := env.Restart(service); err == nil {
		if err = waitHealthy(ctx, healthPath, service, tag, env); err == nil {
			return StateSuccess, nil
		}
		return rollback(dir, service, previous, env, err)
	} else {
		return rollback(dir, service, previous, env, err)
	}
}

func rollback(dir, service, previous string, env *HelperEnv, cause error) (string, error) {
	env.Log("rolling back: %v", cause)
	if err := copyFile(previous, env.Target+".rollback"); err != nil {
		return StateFailed, fmt.Errorf("%v; rollback copy failed: %w", cause, err)
	}
	if err := os.Rename(env.Target+".rollback", env.Target); err != nil {
		return StateFailed, fmt.Errorf("%v; rollback install failed: %w", cause, err)
	}
	os.Remove(filepath.Join(dir, healthyFile))
	if err := env.Restart(service); err != nil {
		return StateFailed, fmt.Errorf("%v; restart after rollback failed: %w", cause, err)
	}
	return StateRolledBack, fmt.Errorf("new version did not come up, restored the previous binary: %w", cause)
}

// waitHealthy 等新进程写出版本匹配的健康标记，且之后 StableFor 内服务一直在跑、PID 不变（没有崩溃重启）。
func waitHealthy(ctx context.Context, healthPath, service, tag string, env *HelperEnv) error {
	deadline := env.Now().Add(env.HealthTimeout)
	var healthy Healthy
	for {
		if readJSON(healthPath, &healthy) == nil && healthy.Version == tag {
			break
		}
		if env.Now().After(deadline) {
			return fmt.Errorf("%s did not report healthy on %s within %s", service, tag, env.HealthTimeout)
		}
		if err := sleep(ctx, env.Poll); err != nil {
			return err
		}
	}
	stableUntil := env.Now().Add(env.StableFor)
	for env.Now().Before(stableUntil) {
		if err := sleep(ctx, env.Poll); err != nil {
			return err
		}
		if err := env.Systemctl("is-active", "--quiet", service); err != nil {
			return fmt.Errorf("%s stopped right after starting: %w", service, err)
		}
		var again Healthy
		if readJSON(healthPath, &again) != nil || again.PID != healthy.PID {
			return fmt.Errorf("%s restarted right after starting", service)
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	// 先删再建：旧文件可能属于别的用户（例如以前 root 升级留下的），目录可写就能替换
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
