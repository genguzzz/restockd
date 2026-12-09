package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// SupervisedEnv 由 supervisor 启动的服务进程带这个环境变量，据此报告 ModeSupervisor。
const SupervisedEnv = "RESTOCKD_SUPERVISED"

// SupervisedBinary 容器里升级下载的二进制放在数据卷里（容器重建后仍在）。
func SupervisedBinary(dataDir string) string { return filepath.Join(Dir(dataDir), "bin", "restockd") }

// Supervisor 容器里的 PID 1：把服务作为子进程运行，退出就重新拉起；
// 发现升级请求时用与 systemd helper 相同的流程下载、校验、替换、重启子进程、等健康、失败回滚。
// 全程以容器用户运行，不需要 docker.sock 或 root。
type Supervisor struct {
	// Self 镜像自带的二进制；DataDir 数据目录；Args 传给服务的参数。
	Self    string
	DataDir string
	Args    []string
	// Current 镜像自带二进制的版本。
	Current string
	// Poll 检查升级请求的间隔；RestartDelay 子进程意外退出后重启前的等待。
	Poll, RestartDelay time.Duration
	// Helper 升级用的依赖（测试替换）；Target / Restart / Systemctl 由 Supervisor 填。
	Helper HelperEnv
	Log    func(format string, args ...any)

	mu       sync.Mutex
	child    *exec.Cmd
	restart  bool
	stopping bool
}

// pick 选要运行的二进制：数据卷里的比镜像自带的新就用它，否则用镜像自带的（拉了新镜像后旧的下载版自动作废）。
func (s *Supervisor) pick() string {
	target := SupervisedBinary(s.DataDir)
	if _, err := os.Stat(target); err != nil {
		return s.Self
	}
	version, err := s.version()(target)
	if err == nil && Newer(version, s.Current) {
		return target
	}
	s.Log("ignoring %s (%s): image has %s", target, version, s.Current)
	os.Remove(target)
	os.Remove(target + ".prev")
	return s.Self
}

func (s *Supervisor) version() func(string) (string, error) {
	if s.Helper.Version != nil {
		return s.Helper.Version
	}
	return BinaryVersion
}

// signalChild 给当前子进程发信号；没有子进程时返回 false。
func (s *Supervisor) signalChild(sig os.Signal) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.child == nil || s.child.Process == nil {
		return false
	}
	return s.child.Process.Signal(sig) == nil
}

// Run 运行到 ctx 结束或收到 SIGTERM / SIGINT，返回子进程最后的退出码。
func (s *Supervisor) Run(ctx context.Context) int {
	if s.Poll == 0 {
		s.Poll = 2 * time.Second
	}
	if s.RestartDelay == 0 {
		s.RestartDelay = 3 * time.Second
	}
	if s.Log == nil {
		s.Log = func(format string, args ...any) { fmt.Fprintf(os.Stderr, "supervisor: "+format+"\n", args...) }
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	go func() {
		var sig os.Signal = syscall.SIGTERM
		select {
		case sig = <-signals:
		case <-ctx.Done():
		}
		s.mu.Lock()
		s.stopping = true
		s.mu.Unlock()
		s.signalChild(sig)
	}()
	go s.watchUpgrades(ctx)

	for {
		bin := s.pick()
		cmd := exec.Command(bin, s.Args...)
		cmd.Env = append(os.Environ(), SupervisedEnv+"=1")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return 0
		}
		err := cmd.Start()
		if err == nil {
			s.child = cmd
		}
		s.restart = false
		s.mu.Unlock()
		if err != nil {
			s.Log("start %s: %v", bin, err)
		} else {
			err = cmd.Wait()
		}
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			code = 1
		}
		s.mu.Lock()
		s.child = nil
		stopping, restart := s.stopping, s.restart
		s.mu.Unlock()
		if stopping || ctx.Err() != nil {
			return code
		}
		if !restart {
			s.Log("%s exited (%v), restarting in %s", bin, err, s.RestartDelay)
			select {
			case <-time.After(s.RestartDelay):
			case <-ctx.Done():
				return code
			}
		}
	}
}

// watchUpgrades 轮询升级请求，有就执行一次。
func (s *Supervisor) watchUpgrades(ctx context.Context) {
	request := filepath.Join(Dir(s.DataDir), requestFile)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Poll):
		}
		if _, err := os.Stat(request); err != nil {
			continue
		}
		if err := s.upgrade(ctx); err != nil {
			s.Log("upgrade: %v", err)
		}
	}
}

func (s *Supervisor) upgrade(ctx context.Context) error {
	target := SupervisedBinary(s.DataDir)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	// 第一次升级：先把正在跑的版本放到数据卷，作为替换与回滚的基准
	if _, err := os.Stat(target); err != nil {
		if err := copyFile(s.Self, target); err != nil {
			return err
		}
	}
	env := s.Helper
	env.Target = target
	env.Log = s.Log
	env.Restart = func(string) error {
		s.mu.Lock()
		s.restart = true
		s.mu.Unlock()
		s.signalChild(syscall.SIGTERM)
		return nil
	}
	env.Systemctl = func(args ...string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.child == nil {
			return errors.New("restockd is not running")
		}
		return nil
	}
	return Helper(ctx, s.DataDir, "restockd", env)
}
