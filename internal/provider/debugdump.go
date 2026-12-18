package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Rejected order pages are kept on disk so a site-side refusal can be inspected after the fact
// (the error box text alone often hides the real cause: hidden fields, scripts, extra notices).

const debugKeep = 100

var (
	debugMu  sync.Mutex
	debugDir string
	unsafeCh = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// SetDebugDir enables SaveDebugPage; empty disables it.
func SetDebugDir(dir string) {
	debugMu.Lock()
	defer debugMu.Unlock()
	debugDir = dir
}

// SaveDebugPage writes body to <debug dir>/<time>-<name>.html, keeps the newest debugKeep files,
// and returns the path ("" when disabled).
func SaveDebugPage(name string, body []byte) (string, error) {
	debugMu.Lock()
	defer debugMu.Unlock()
	if debugDir == "" {
		return "", nil
	}
	if err := os.MkdirAll(debugDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(debugDir, fmt.Sprintf("%s-%s.html", time.Now().UTC().Format("20060102T150405.000"), unsafeCh.ReplaceAllString(name, "_")))
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return "", err
	}
	if files, err := filepath.Glob(filepath.Join(debugDir, "*.html")); err == nil && len(files) > debugKeep {
		sort.Strings(files)
		for _, old := range files[:len(files)-debugKeep] {
			_ = os.Remove(old)
		}
	}
	return path, nil
}
