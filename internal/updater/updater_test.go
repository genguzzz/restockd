package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		tag, current string
		want         bool
	}{
		{"v0.2.0", "v0.1.9", true},
		{"v0.10.0", "v0.9.3", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.1.0", "v0.2.0", false},
		{"v0.2.1", "v0.2.0-3-gabc1234-dirty", true},
		{"v0.2.0", "v0.2.0-3-gabc1234", false},
		{"v0.2.0", "dev", true},
		{"v0.2.0-rc1", "v0.1.0", false},
		{"latest", "v0.1.0", false},
	}
	for _, c := range cases {
		if got := Newer(c.tag, c.current); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.tag, c.current, got)
		}
	}
	if ValidTag("v1.2.3/../x") || !ValidTag("v1.2.3") {
		t.Fatal("ValidTag")
	}
}

// fakeGitHub 提供 releases API 与下载；binary 为 restockd-linux-amd64 的内容。
func fakeGitHub(t *testing.T, binary []byte, sum string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
		  {"tag_name":"v0.3.0-rc1","prerelease":true},
		  {"tag_name":"v0.2.0","name":"v0.2.0","body":"## New\n- b","html_url":"https://x/v0.2.0","published_at":"2026-12-09T00:00:00Z"},
		  {"tag_name":"v0.10.0","name":"v0.10.0","body":"- c","published_at":"2026-12-10T00:00:00Z"},
		  {"tag_name":"v0.1.0","body":"- a","published_at":"2026-12-01T00:00:00Z"},
		  {"tag_name":"v0.0.9","draft":true}
		]`)
	})
	mux.HandleFunc("/o/r/releases/download/v0.2.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  restockd-linux-amd64\n%s  restockd-linux-arm64\n", sum, strings.Repeat("0", 64))
	})
	mux.HandleFunc("/o/r/releases/download/v0.2.0/restockd-linux-amd64", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(binary)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestChecker(t *testing.T) {
	server := fakeGitHub(t, nil, "")
	var changes int
	checker := &Checker{Source: Source{Repo: "o/r", API: server.URL}, Current: "v0.1.0", OnChange: func(Info) { changes++ }}
	info := checker.Check(context.Background())
	if info.Error != "" || info.Latest != "v0.10.0" || !info.Available || len(info.Releases) != 2 || info.Releases[0].Tag != "v0.10.0" || info.Releases[1].Notes != "## New\n- b" {
		t.Fatalf("info: %+v", info)
	}
	checker.Check(context.Background())
	if changes != 1 {
		t.Fatalf("OnChange should fire only when the result changes, got %d", changes)
	}
	latest := &Checker{Source: Source{Repo: "o/r", API: server.URL}, Current: "v0.10.0"}
	if info := latest.Check(context.Background()); info.Available || len(info.Releases) != 1 || info.Releases[0].Tag != "v0.10.0" {
		t.Fatalf("up to date should still show the latest notes: %+v", info)
	}
	server.Close()
	if info := checker.Check(context.Background()); info.Error == "" || info.Latest != "v0.10.0" || !info.Available {
		t.Fatalf("a failed check keeps the last result: %+v", info)
	}
}

func TestDownloadVerifiesChecksum(t *testing.T) {
	binary := []byte("#!/bin/sh\necho restockd v0.2.0\n")
	dst := filepath.Join(t.TempDir(), "bin")
	good := fakeGitHub(t, binary, sha(binary))
	if err := (Source{Repo: "o/r", Web: good.URL}).Download(context.Background(), "v0.2.0", "amd64", dst); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != string(binary) {
		t.Fatal("content")
	}
	bad := fakeGitHub(t, append(binary, 'x'), sha(binary))
	err := (Source{Repo: "o/r", Web: bad.URL}).Download(context.Background(), "v0.2.0", "amd64", dst)
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("tampered binary must be rejected: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("rejected download must not be left behind")
	}
	if err := (Source{Repo: "o/r", Web: good.URL}).Download(context.Background(), "v0.2.0/../../x", "amd64", dst); err == nil {
		t.Fatal("invalid tag accepted")
	}
}

// helperFixture 数据目录、当前二进制与假的 systemd：restart 时按 onRestart 模拟新进程行为。
type helperFixture struct {
	data, target string
	env          HelperEnv
	restarts     int
	calls        []string
}

func newHelperFixture(t *testing.T, binary []byte, onRestart func(f *helperFixture)) *helperFixture {
	t.Helper()
	server := fakeGitHub(t, binary, sha(binary))
	f := &helperFixture{data: t.TempDir(), target: filepath.Join(t.TempDir(), "restockd")}
	if err := os.WriteFile(f.target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = HelperEnv{
		Source: Source{Repo: "o/r", Web: server.URL},
		Target: f.target,
		Arch:   "amd64",
		Systemctl: func(args ...string) error {
			f.calls = append(f.calls, strings.Join(args, " "))
			return nil
		},
		Restart: func(service string) error {
			f.calls = append(f.calls, "restart "+service)
			f.restarts++
			onRestart(f)
			return nil
		},
		Version: func(bin string) (string, error) {
			data, err := os.ReadFile(bin)
			if err != nil {
				return "", err
			}
			return strings.Fields(string(data))[1], nil
		},
		HealthTimeout: 300 * time.Millisecond,
		StableFor:     30 * time.Millisecond,
		Poll:          10 * time.Millisecond,
		Log:           func(string, ...any) {},
	}
	return f
}

func (f *helperFixture) markHealthyAs(t *testing.T) {
	data, _ := os.ReadFile(f.target)
	fields := strings.Fields(string(data))
	if len(fields) > 1 {
		if err := MarkHealthy(f.data, fields[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHelperUpgrades(t *testing.T) {
	binary := []byte("restockd v0.2.0")
	var f *helperFixture
	f = newHelperFixture(t, binary, func(*helperFixture) { f.markHealthyAs(t) })
	now := time.Now()
	if err := RequestUpgrade(f.data, "v0.2.0", "v0.1.0", now); err != nil {
		t.Fatal(err)
	}
	if err := RequestUpgrade(f.data, "v0.2.0", "v0.1.0", now); err != ErrBusy {
		t.Fatalf("second request while pending: %v", err)
	}
	if status := ReadStatus(f.data, ModeSystemd, now); status.Pending == nil || status.Pending.Tag != "v0.2.0" {
		t.Fatalf("pending: %+v", status)
	}
	if err := Helper(context.Background(), f.data, "restockd", f.env); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(f.target); string(data) != string(binary) {
		t.Fatalf("target not replaced: %q", data)
	}
	if data, _ := os.ReadFile(f.target + ".prev"); string(data) != "old" {
		t.Fatal("previous binary not kept")
	}
	status := ReadStatus(f.data, ModeSystemd, time.Now())
	if status.Pending != nil || status.Running != nil || status.Last == nil || status.Last.State != StateSuccess || status.Last.Tag != "v0.2.0" || status.Last.From != "v0.1.0" {
		t.Fatalf("status: %+v %+v", status, status.Last)
	}
	// 没有请求时什么也不做
	if err := Helper(context.Background(), f.data, "restockd", f.env); err != nil || f.restarts != 1 {
		t.Fatalf("idle helper: %v restarts=%d", err, f.restarts)
	}
}

func TestHelperRollsBackWhenNewVersionNeverHealthy(t *testing.T) {
	var f *helperFixture
	f = newHelperFixture(t, []byte("restockd v0.2.0"), func(*helperFixture) {
		// 新版本起不来（不写健康标记）；回滚后的旧版本照常
		if f.restarts == 2 {
			_ = MarkHealthy(f.data, "v0.1.0")
		}
	})
	if err := RequestUpgrade(f.data, "v0.2.0", "v0.1.0", time.Now()); err != nil {
		t.Fatal(err)
	}
	err := Helper(context.Background(), f.data, "restockd", f.env)
	if err == nil || !strings.Contains(err.Error(), "restored the previous binary") {
		t.Fatalf("want rollback error, got %v", err)
	}
	if data, _ := os.ReadFile(f.target); string(data) != "old" {
		t.Fatalf("old binary not restored: %q", data)
	}
	if status := ReadStatus(f.data, ModeSystemd, time.Now()); status.Last == nil || status.Last.State != StateRolledBack {
		t.Fatalf("status: %+v", status.Last)
	}
	if f.restarts != 2 {
		t.Fatalf("restarts = %d", f.restarts)
	}
}

func TestHelperRejectsWrongVersionWithoutTouchingTarget(t *testing.T) {
	f := newHelperFixture(t, []byte("restockd v0.1.5"), func(*helperFixture) {})
	if err := RequestUpgrade(f.data, "v0.2.0", "v0.1.0", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := Helper(context.Background(), f.data, "restockd", f.env); err == nil || !strings.Contains(err.Error(), "reports v0.1.5") {
		t.Fatalf("want version mismatch, got %v", err)
	}
	if data, _ := os.ReadFile(f.target); string(data) != "old" || f.restarts != 0 {
		t.Fatalf("target touched: %q restarts=%d", data, f.restarts)
	}
	if status := ReadStatus(f.data, ModeSystemd, time.Now()); status.Last == nil || status.Last.State != StateFailed {
		t.Fatalf("status: %+v", status.Last)
	}
}

func TestInstallUpgrader(t *testing.T) {
	data, units, bin := t.TempDir(), t.TempDir(), t.TempDir()
	exe := filepath.Join(bin, "restockd")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	err := InstallUpgrader(exe, data, "restockd", units, func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	path, _ := os.ReadFile(filepath.Join(units, "restockd-upgrade.path"))
	service, _ := os.ReadFile(filepath.Join(units, "restockd-upgrade.service"))
	if !strings.Contains(string(path), "PathExists="+filepath.Join(data, "upgrade", "request.json")) ||
		!strings.Contains(string(service), "ExecStart="+exe+" upgrade-helper -data "+data+" -service restockd") ||
		!strings.Contains(string(service), "ReadWritePaths="+bin+" "+data) ||
		strings.Contains(string(service), "User=root") || !strings.Contains(string(service), "User=") {
		t.Fatalf("units:\n%s\n%s", path, service)
	}
	if dropIn, _ := os.ReadFile(filepath.Join(units, "restockd.service.d", "restockd-upgrade.conf")); !strings.Contains(string(dropIn), "Restart=always") {
		t.Fatalf("drop-in: %s", dropIn)
	}
	if strings.Join(calls, ";") != "daemon-reload;enable --now restockd-upgrade.path" {
		t.Fatalf("systemctl calls: %v", calls)
	}
	if DetectMode(units) != ModeSystemd {
		t.Fatal("mode after install")
	}
}

func TestManagerDetectsUpgraderInstalledAfterStart(t *testing.T) {
	t.Setenv("RESTOCKD_CONTAINER", "")
	t.Setenv("INVOCATION_ID", "x")
	unitDir := t.TempDir()
	m := &Manager{Checker: &Checker{Current: "v0.1.0"}, DataDir: t.TempDir(), UnitDir: unitDir}
	if got := m.State().Mode; got != ModeNoHelper {
		t.Fatalf("before install: %s", got)
	}
	if err := os.WriteFile(filepath.Join(unitDir, pathUnitName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := m.State().Mode; got != ModeSystemd {
		t.Fatalf("after install: %s", got)
	}
}
