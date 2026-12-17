package proxypool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/include"
	sblog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	sjson "github.com/sagernet/sing/common/json"

	"github.com/genguzzz/restockd/internal/proxypool/internal/jsonval"
	"github.com/genguzzz/restockd/internal/proxypool/internal/privacy"
)

// SingBoxRunner runs sing-box embedded as a library (Python's SingBoxRunner owned a child
// process). The config is built and decoded in memory with sing-box's context-aware option
// decoding; nothing is written to disk, so node credentials never touch the disk. Config
// changes are validated by constructing the new instance first (what `sing-box check` does),
// then the old instance is closed and the new one started on the same loopback ports. When the
// start fails (a port is still busy, say) the runner retries with backoff, at most
// MaxRestartsInWindow times per RestartWindowSeconds, like Python's watchdog.
//
// Build with the tags in BuildTags (see GO_PORT.md) so Hysteria2/TUIC (with_quic) and
// REALITY/uTLS fingerprints (with_utls) are available.
type SingBoxRunner struct {
	mu        sync.Mutex
	instance  *box.Box
	cancel    context.CancelFunc
	config    map[string]any // last applied config (memory only), for start retries
	lastError string
	startedAt string
	gen       uint64      // bumped by Apply/Shutdown; a pending retry of an older gen is dropped
	restarts  []time.Time // start retries within RestartWindowSeconds
	retry     *time.Timer

	logMu    sync.Mutex
	logLines []string
	logLevel sblog.Level
}

// BuildTags are the Go build tags the binary needs for every protocol sub_parser emits.
const BuildTags = "with_quic,with_utls"

const maxLogLines = 400

// NewSingBoxRunner returns the embedded runner.
func NewSingBoxRunner() *SingBoxRunner { return &SingBoxRunner{logLevel: sblog.LevelWarn} }

// Available is always true: sing-box is linked into the binary.
func (r *SingBoxRunner) Available() bool { return true }

var singboxVersion = func() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == "github.com/sagernet/sing-box" {
				return strings.TrimPrefix(d.Version, "v")
			}
		}
	}
	return ""
}()

// Version is the linked sing-box module version (Python parsed `sing-box version`).
func (r *SingBoxRunner) Version() string { return singboxVersion }

// Status has the Python keys. pid is this process's pid while sing-box runs (it runs in-process).
func (r *SingBoxRunner) Status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	running := r.instance != nil
	var pid any
	started := ""
	if running {
		pid = os.Getpid()
		started = r.startedAt
	}
	return map[string]any{
		"available":  true,
		"version":    r.Version(),
		"running":    running,
		"pid":        pid,
		"started_at": started,
		"error":      r.lastError,
	}
}

// WriteMessage implements sing-box's log.PlatformWriter: messages at or above the configured
// level go to the panel logger (redacted) and the in-memory tail.
func (r *SingBoxRunner) WriteMessage(level sblog.Level, message string) {
	r.logMu.Lock()
	min := r.logLevel
	r.logMu.Unlock()
	if level > min {
		return
	}
	msg := privacy.RedactText(cleanSingboxLine(message))
	r.logMu.Lock()
	r.logLines = append(r.logLines, strings.Split(msg, "\n")...)
	if len(r.logLines) > maxLogLines {
		r.logLines = r.logLines[len(r.logLines)-maxLogLines:]
	}
	r.logMu.Unlock()
	l := slog.Default().With("logger", "backend.proxy_pool.sing-box")
	if level <= sblog.LevelError {
		l.Error(msg)
	} else if level <= sblog.LevelWarn {
		l.Warn(msg)
	} else {
		l.Info(msg)
	}
}

// build decodes config and constructs (but does not start) a sing-box instance.
func (r *SingBoxRunner) build(config map[string]any) (instance *box.Box, cancel context.CancelFunc, level sblog.Level, err error) {
	defer func() {
		// A panic inside sing-box must not take the panel down.
		if p := recover(); p != nil {
			if cancel != nil {
				cancel()
			}
			instance, cancel, err = nil, nil, fmt.Errorf("sing-box panicked: %v", p)
		}
	}()
	return r.buildUnsafe(config)
}

func (r *SingBoxRunner) buildUnsafe(config map[string]any) (*box.Box, context.CancelFunc, sblog.Level, error) {
	level := sblog.LevelWarn
	cfg := make(map[string]any, len(config))
	for k, v := range config {
		cfg[k] = v
	}
	if lc, ok := asMap(cfg["log"]); ok {
		if lv, ok := lc["level"].(string); ok && lv != "" {
			if parsed, err := sblog.ParseLevel(lv); err == nil {
				level = parsed
			}
		}
	}
	// Console output stays silent (panic level); messages reach WriteMessage, which applies
	// the configured level. Output must be empty: a file path would write a log to disk.
	cfg["log"] = map[string]any{"level": "panic"}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, level, err
	}
	ctx, cancel := context.WithCancel(include.Context(context.Background()))
	opts, err := sjson.UnmarshalExtendedContext[option.Options](ctx, raw)
	if err != nil {
		cancel()
		return nil, nil, level, err
	}
	instance, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		cancel()
		return nil, nil, level, err
	}
	// Attaching after New avoids box.Options.PlatformLogWriter, which would also enable the
	// on-disk cache file.
	if f, ok := instance.LogFactory().(interface{ AttachPlatformWriter(sblog.PlatformWriter) }); ok {
		f.AttachPlatformWriter(r)
	}
	return instance, cancel, level, nil
}

func clip600(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 600 {
		return string(r[len(r)-600:])
	}
	return s
}

// Check returns "" when sing-box accepts config, else its error text (`sing-box check`).
func (r *SingBoxRunner) Check(config map[string]any) string {
	instance, cancel, _, err := r.build(config)
	if err != nil {
		return clip600(privacy.RedactText(err.Error()))
	}
	closeBox(instance)
	cancel()
	return ""
}

// Apply starts, restarts or stops sing-box for config (nil = no nodes). Returns an error or "".
// A config sing-box rejects keeps the running instance.
func (r *SingBoxRunner) Apply(config map[string]any) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if config == nil {
		r.newGenLocked()
		r.config = nil
		r.terminateLocked()
		r.lastError = ""
		return ""
	}
	instance, cancel, level, err := r.build(config)
	if err != nil {
		// The previous config stays in charge (running, or still being retried).
		r.lastError = clip600(privacy.RedactText(err.Error()))
		lines := strings.Split(r.lastError, "\n")
		logWarning("sing-box rejected the generated config: %s", lines[len(lines)-1])
		return r.lastError
	}
	r.newGenLocked()
	r.config = config
	r.terminateLocked()
	if !r.startLocked(instance, cancel, level) {
		r.scheduleRetryLocked()
	}
	return r.lastError
}

// startLocked starts a built instance and makes it current; false when it failed to start.
func (r *SingBoxRunner) startLocked(instance *box.Box, cancel context.CancelFunc, level sblog.Level) bool {
	r.logMu.Lock()
	r.logLevel = level
	r.logMu.Unlock()
	if err := startBox(instance); err != nil {
		closeBox(instance)
		cancel()
		r.lastError = "sing-box failed to start: " + clip600(privacy.RedactText(err.Error()))
		return false
	}
	r.instance, r.cancel = instance, cancel
	r.startedAt = jsonval.NowISO()
	r.lastError = ""
	return true
}

// startBox is instance.Start with a panic turned into an error.
func startBox(instance *box.Box) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return instance.Start()
}

func closeBox(instance *box.Box) {
	defer func() {
		if p := recover(); p != nil {
			logWarning("sing-box close panicked: %v", p)
		}
	}()
	if err := instance.Close(); err != nil {
		logWarning("sing-box close: %s", privacy.RedactText(err.Error()))
	}
}

// restartBackoff is the delay before the first start retry; it doubles per retry.
var restartBackoff = 2 * time.Second

// scheduleRetryLocked retries the start of r.config after a backoff, unless the retry budget of
// the window is spent.
func (r *SingBoxRunner) scheduleRetryLocked() {
	now := time.Now()
	kept := r.restarts[:0]
	for _, t := range r.restarts {
		if now.Sub(t) < RestartWindowSeconds*time.Second {
			kept = append(kept, t)
		}
	}
	r.restarts = kept
	if len(r.restarts) >= MaxRestartsInWindow {
		r.lastError = "sing-box keeps failing to start; automatic restart paused. " + r.lastError
		logWarning("%s", r.lastError)
		return
	}
	delay := min(restartBackoff<<len(r.restarts), time.Minute)
	r.restarts = append(r.restarts, now)
	logWarning("%s; retrying in %s", r.lastError, delay)
	gen := r.gen
	r.retry = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.gen != gen || r.config == nil || r.instance != nil {
			return
		}
		r.retry = nil
		instance, cancel, level, err := r.build(r.config)
		if err != nil {
			r.lastError = "cannot start sing-box: " + clip600(privacy.RedactText(err.Error()))
		} else if r.startLocked(instance, cancel, level) {
			return
		}
		r.scheduleRetryLocked()
	})
}

// newGenLocked starts a new config generation: a pending retry is dropped and the retry budget
// resets.
func (r *SingBoxRunner) newGenLocked() {
	r.gen++
	if r.retry != nil {
		r.retry.Stop()
		r.retry = nil
	}
	r.restarts = nil
}

func (r *SingBoxRunner) terminateLocked() {
	if r.instance == nil {
		return
	}
	closeBox(r.instance)
	r.cancel()
	r.instance, r.cancel = nil, nil
}

// TailLog returns the last lines of sing-box's log (kept in memory).
func (r *SingBoxRunner) TailLog(lines int) string {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	out := r.logLines
	if len(out) > lines {
		out = out[len(out)-lines:]
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// Shutdown stops sing-box.
func (r *SingBoxRunner) Shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.newGenLocked()
	r.config = nil
	r.terminateLocked()
}

var _ Runner = (*SingBoxRunner)(nil)

var (
	ansiRE     = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	sbPrefixRE = regexp.MustCompile(`^(?:[+-]\d{4} \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} )?(?:TRACE|DEBUG|INFO|WARN|ERROR|FATAL|PANIC)\[\d+\] `)
)

// cleanSingboxLine drops colours and sing-box's own "LEVEL[secs] " prefix; our logger adds
// time and level.
func cleanSingboxLine(m string) string {
	m = ansiRE.ReplaceAllString(strings.TrimRight(m, "\n"), "")
	return sbPrefixRE.ReplaceAllString(m, "")
}
