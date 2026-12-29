// Command restockd 自托管 VPS 补货监控与自动锁单服务：单二进制，内嵌前端，SQLite 存储。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/genguzzz/restockd/internal/api"
	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/provider"
	_ "github.com/genguzzz/restockd/internal/provider/akile"
	_ "github.com/genguzzz/restockd/internal/provider/blesta"
	_ "github.com/genguzzz/restockd/internal/provider/blossom"
	_ "github.com/genguzzz/restockd/internal/provider/breacloud"
	_ "github.com/genguzzz/restockd/internal/provider/bytevirt"
	_ "github.com/genguzzz/restockd/internal/provider/dmit"
	_ "github.com/genguzzz/restockd/internal/provider/flawlessnode"
	_ "github.com/genguzzz/restockd/internal/provider/hkcloudx"
	_ "github.com/genguzzz/restockd/internal/provider/hostbill"
	_ "github.com/genguzzz/restockd/internal/provider/idcsmart"
	_ "github.com/genguzzz/restockd/internal/provider/isvoro"
	_ "github.com/genguzzz/restockd/internal/provider/misaka"
	_ "github.com/genguzzz/restockd/internal/provider/missionhost"
	_ "github.com/genguzzz/restockd/internal/provider/netcup"
	_ "github.com/genguzzz/restockd/internal/provider/nnb"
	_ "github.com/genguzzz/restockd/internal/provider/panstar"
	_ "github.com/genguzzz/restockd/internal/provider/paymenter"
	_ "github.com/genguzzz/restockd/internal/provider/ppflight"
	_ "github.com/genguzzz/restockd/internal/provider/sixclouds"
	_ "github.com/genguzzz/restockd/internal/provider/usvps24"
	_ "github.com/genguzzz/restockd/internal/provider/v6vps"
	_ "github.com/genguzzz/restockd/internal/provider/vmiss"
	_ "github.com/genguzzz/restockd/internal/provider/whmcs"
	_ "github.com/genguzzz/restockd/internal/provider/zjmf"
	_ "github.com/genguzzz/restockd/internal/provider/zorocloud"
	_ "github.com/genguzzz/restockd/internal/provider/zouter"
	"github.com/genguzzz/restockd/internal/store"
	"github.com/genguzzz/restockd/internal/updater"
	"github.com/genguzzz/restockd/web"
	"github.com/genguzzz/restockd/internal/sso"
)

func main() {
	// 子命令：version、upgrade-helper（root，由 restockd-upgrade.service 调用）、install-upgrader（root，一次性安装）
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version":
			fmt.Println("restockd", updater.Version)
			return
		case "upgrade-helper":
			os.Exit(runUpgradeHelper(os.Args[2:]))
		case "install-upgrader":
			os.Exit(runInstallUpgrader(os.Args[2:]))
		case "supervise":
			os.Exit(runSupervise(os.Args[2:]))
		}
	}
	listen := flag.String("listen", envOr("RESTOCKD_LISTEN", "127.0.0.1:8080"), "HTTP 监听地址")
	dataDir := flag.String("data", envOr("RESTOCKD_DATA", "./data"), "数据目录（SQLite）")
	publicURL := flag.String("public-url", os.Getenv("RESTOCKD_PUBLIC_URL"), "对外访问地址，用于通知中的链接")
	debug := flag.Bool("debug", os.Getenv("RESTOCKD_DEBUG") == "1", "调试日志")
	seed := flag.Bool("seed", true, "数据库为空时写入默认站点（novixlink cox、usvps24）")
	flag.Parse()
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := run(logger, *listen, *dataDir, *publicURL, *seed); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func run(logger *slog.Logger, listen, dataDir, publicURL string, seed bool) error {
	password := os.Getenv("RESTOCKD_PASSWORD")
	if password == "" {
		return errors.New("RESTOCKD_PASSWORD is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	provider.SetDebugDir(filepath.Join(dataDir, "debug"))
	st, err := store.Open(filepath.Join(dataDir, "restockd.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	solverDefaults := engine.SolverSettings{
		FlareSolverrURL: os.Getenv("RESTOCKD_FLARESOLVERR_URL"),
		ExternalURL:     os.Getenv("RESTOCKD_SOLVER_URL"),
		ExternalToken:   os.Getenv("RESTOCKD_SOLVER_TOKEN"),
	}
	proxyPortBase := 0
	if raw := os.Getenv("RESTOCKD_PROXY_PORT_BASE"); raw != "" {
		if proxyPortBase, err = strconv.Atoi(raw); err != nil || proxyPortBase < 1024 || proxyPortBase > 65000 {
			return fmt.Errorf("RESTOCKD_PROXY_PORT_BASE must be a port between 1024 and 65000, got %q", raw)
		}
	}
	eng, err := engine.New(engine.Options{Store: st, Log: logger, PublicURL: publicURL, SolverDefaults: solverDefaults, ProxyPortBase: proxyPortBase})
	if err != nil {
		return err
	}
	if seed {
		if err := seedSites(ctx, st); err != nil {
			return err
		}
	}
	if err := eng.Start(ctx); err != nil {
		return err
	}
	defer eng.Stop()
	static, err := web.Dist()
	if err != nil {
		return err
	}
	// RESTOCKD_UPDATE_API：替换 https://api.github.com（镜像 / 测试用）
	checker := &updater.Checker{Source: updater.Source{API: os.Getenv("RESTOCKD_UPDATE_API")}, Current: updater.Version, Log: logger, OnChange: func(info updater.Info) { eng.Bus().Publish("update", info) }}
	updates := &updater.Manager{Checker: checker, DataDir: dataDir, UnitDir: updater.UnitDir}
	if os.Getenv("RESTOCKD_UPDATE_CHECK") != "0" {
		go checker.Run(ctx)
	}
	handler, err := api.New(ctx, api.Options{Engine: eng, Store: st, Log: logger, Password: password, Static: static, Updates: updates, ExportToken: os.Getenv("RESTOCKD_EXPORT_TOKEN"), SSO: sso.FromEnv(os.Getenv, "RESTOCKD_")})
	if err != nil {
		return err
	}
	server := &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	server.RegisterOnShutdown(handler.CloseStreams)
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	// 端口已就绪：告诉升级 helper 新版本起来了
	if err := updater.MarkHealthy(dataDir, updater.Version); err != nil {
		logger.Warn("mark healthy", "err", err)
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", listen, "version", updater.Version, "upgrade_mode", updater.DetectMode(updater.UnitDir))
		errCh <- server.Serve(listener)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}

// seedSites 首次启动预置两个站点；之后由界面管理。
func seedSites(ctx context.Context, st *store.Store) error {
	sites, err := st.ListSites(ctx)
	if err != nil || len(sites) > 0 {
		return err
	}
	defaults := []domain.Site{
		{ID: "novixlink", Kind: "whmcs", Name: "NovixLink 诺联", BaseURL: "https://novixlink.com", Config: map[string]string{"groups": "cox-isp-vps", "currency": "CAD", "location": "US Las Vegas (Cox ISP)"}, IntervalSec: 60, FetchMode: domain.FetchFlareSolverr, Enabled: true},
		{ID: "usvps24", Kind: "usvps24", Name: "usvps24", BaseURL: "https://usvps24.com", Config: map[string]string{}, IntervalSec: 60, FetchMode: domain.FetchDirect, Enabled: true},
	}
	for _, site := range defaults {
		if err := st.SaveSite(ctx, site); err != nil {
			return err
		}
	}
	return nil
}

func runUpgradeHelper(args []string) int {
	flags := flag.NewFlagSet("upgrade-helper", flag.ExitOnError)
	dataDir := flags.String("data", "/var/lib/restockd", "数据目录")
	service := flags.String("service", "restockd", "systemd 服务名")
	_ = flags.Parse(args)
	if err := updater.Helper(context.Background(), *dataDir, *service, updater.HelperEnv{}); err != nil {
		fmt.Fprintln(os.Stderr, "upgrade:", err)
		return 1
	}
	return 0
}

// runSupervise 容器入口：托管服务进程并负责在线升级，args 原样传给服务。
func runSupervise(args []string) int {
	dataDir := envOr("RESTOCKD_DATA", "./data")
	for i, arg := range args {
		if (arg == "-data" || arg == "--data") && i+1 < len(args) {
			dataDir = args[i+1]
		} else if value, ok := strings.CutPrefix(strings.TrimLeft(arg, "-"), "data="); ok && strings.HasPrefix(arg, "-") {
			dataDir = value
		}
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "supervise:", err)
		return 1
	}
	s := &updater.Supervisor{Self: self, DataDir: dataDir, Args: args, Current: updater.Version}
	return s.Run(context.Background())
}

func runInstallUpgrader(args []string) int {
	flags := flag.NewFlagSet("install-upgrader", flag.ExitOnError)
	dataDir := flags.String("data", "/var/lib/restockd", "数据目录")
	service := flags.String("service", "restockd", "systemd 服务名")
	_ = flags.Parse(args)
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err == nil {
		err = updater.InstallUpgrader(exe, *dataDir, *service, updater.UnitDir, func(args ...string) error {
			out, err := exec.Command("systemctl", args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("systemctl %v: %v: %s", args, err, out)
			}
			return nil
		})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "install-upgrader:", err)
		return 1
	}
	fmt.Println("已安装 restockd-upgrade.path / restockd-upgrade.service（以服务用户运行，不用 root），有新版本时可在界面里一键升级。")
	return 0
}
