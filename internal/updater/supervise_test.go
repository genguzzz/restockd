package updater

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// fakeService 用 shell 脚本冒充 restockd：注释里写版本，起来后写 healthy.json 然后常驻（或直接退出）。
func fakeService(version string, crash bool) []byte {
	body := "#!/bin/sh\n# restockd " + version + "\n" +
		`echo "{\"version\":\"` + version + `\",\"pid\":$$}" > "$DATA/upgrade/healthy.json"` + "\n"
	if crash {
		return []byte(body + "exit 1\n")
	}
	return []byte(body + "exec sleep 60\n")
}

var scriptVersion = regexp.MustCompile(`# restockd (\S+)`)

func readScriptVersion(bin string) (string, error) {
	data, err := os.ReadFile(bin)
	if err != nil {
		return "", err
	}
	if m := scriptVersion.FindSubmatch(data); m != nil {
		return string(m[1]), nil
	}
	return "", os.ErrInvalid
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func runSupervisor(t *testing.T, newBinary []byte) (data string, stop func() int) {
	t.Helper()
	data = t.TempDir()
	t.Setenv("DATA", data)
	if err := os.MkdirAll(Dir(data), 0o755); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(t.TempDir(), "restockd")
	if err := os.WriteFile(self, fakeService("v0.1.0", false), 0o755); err != nil {
		t.Fatal(err)
	}
	server := fakeGitHub(t, newBinary, sha(newBinary))
	s := &Supervisor{
		Self: self, DataDir: data, Current: "v0.1.0", Poll: 20 * time.Millisecond, RestartDelay: 50 * time.Millisecond,
		Helper: HelperEnv{
			Source: Source{Repo: "o/r", Web: server.URL}, Arch: "amd64", Version: readScriptVersion,
			HealthTimeout: 3 * time.Second, StableFor: 300 * time.Millisecond, Poll: 20 * time.Millisecond,
		},
		Log: t.Logf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- s.Run(ctx) }()
	waitFor(t, "first start", func() bool { return healthyVersion(data) == "v0.1.0" })
	return data, func() int {
		cancel()
		select {
		case code := <-done:
			return code
		case <-time.After(5 * time.Second):
			t.Fatal("supervisor did not stop")
			return -1
		}
	}
}

func healthyVersion(data string) string {
	var h Healthy
	_ = readJSON(filepath.Join(Dir(data), healthyFile), &h)
	return h.Version
}

func lastResult(data string) *Result {
	var r Result
	if readJSON(filepath.Join(Dir(data), resultFile), &r) != nil {
		return nil
	}
	return &r
}

func TestSupervisorUpgradesInPlace(t *testing.T) {
	data, stop := runSupervisor(t, fakeService("v0.2.0", false))
	defer stop()
	if err := RequestUpgrade(data, "v0.2.0", "v0.1.0", time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "upgrade result", func() bool { return lastResult(data) != nil })
	if r := lastResult(data); r.State != StateSuccess {
		t.Fatalf("result: %+v", r)
	}
	if healthyVersion(data) != "v0.2.0" {
		t.Fatalf("running %s", healthyVersion(data))
	}
	if v, _ := readScriptVersion(SupervisedBinary(data)); v != "v0.2.0" {
		t.Fatalf("data binary %s", v)
	}
}

func TestSupervisorRollsBackCrashingRelease(t *testing.T) {
	data, stop := runSupervisor(t, fakeService("v0.2.0", true))
	defer stop()
	if err := RequestUpgrade(data, "v0.2.0", "v0.1.0", time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "upgrade result", func() bool { return lastResult(data) != nil })
	if r := lastResult(data); r.State != StateRolledBack {
		t.Fatalf("result: %+v", r)
	}
	waitFor(t, "old version back", func() bool { return healthyVersion(data) == "v0.1.0" })
}

func TestSupervisorPrefersNewerImage(t *testing.T) {
	data := t.TempDir()
	target := SupervisedBinary(data)
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	_ = os.WriteFile(target, fakeService("v0.2.0", false), 0o755)
	s := &Supervisor{Self: "/image/restockd", DataDir: data, Current: "v0.3.0", Helper: HelperEnv{Version: readScriptVersion}, Log: t.Logf}
	if got := s.pick(); got != "/image/restockd" {
		t.Fatalf("picked %s", got)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("stale downloaded binary kept")
	}
	_ = os.WriteFile(target, fakeService("v0.4.0", false), 0o755)
	if got := s.pick(); got != target {
		t.Fatalf("picked %s", got)
	}
}
