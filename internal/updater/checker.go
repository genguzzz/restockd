package updater

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Info 更新检查结果（GET /api/update 的主体）。
type Info struct {
	Current string `json:"current"`
	// Latest 最新正式版本；未检查成功过为空。
	Latest string `json:"latest,omitempty"`
	// Available 有比当前新的正式版本。
	Available bool `json:"available"`
	// Releases 比当前新的版本（新的在前，含更新日志）；没有更新时为最新一版，便于查看日志。
	Releases  []Release `json:"releases"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// Checker 定期检查新版本。
type Checker struct {
	Source   Source
	Current  string
	Interval time.Duration // 默认 6 小时
	Log      *slog.Logger
	// OnChange 检查结果变化（发现新版本、出错恢复等）时回调，用于 SSE 推送。
	OnChange func(Info)

	mu      sync.Mutex
	info    Info
	running chan struct{}
}

// Info 最近一次检查结果。
func (c *Checker) Info() Info {
	c.mu.Lock()
	defer c.mu.Unlock()
	info := c.info
	info.Current = c.Current
	if info.Releases == nil {
		info.Releases = []Release{}
	}
	return info
}

// Check 立即检查一次（并发调用合并为一次）。
func (c *Checker) Check(ctx context.Context) Info {
	c.mu.Lock()
	if wait := c.running; wait != nil {
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		return c.Info()
	}
	done := make(chan struct{})
	c.running = done
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = nil
		c.mu.Unlock()
		close(done)
	}()

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	releases, err := c.Source.Releases(ctx)
	next := Info{Current: c.Current, CheckedAt: time.Now().UTC(), Releases: []Release{}}
	if err != nil {
		next.Error = err.Error()
		if c.Log != nil {
			c.Log.Warn("update check failed", "err", err)
		}
		c.mu.Lock()
		// 出错时保留上次成功的版本列表，只更新错误与时间
		next.Latest, next.Available, next.Releases = c.info.Latest, c.info.Available, c.info.Releases
		c.mu.Unlock()
	} else if len(releases) > 0 {
		next.Latest = releases[0].Tag
		for _, release := range releases {
			if Newer(release.Tag, c.Current) {
				next.Releases = append(next.Releases, release)
			}
		}
		next.Available = len(next.Releases) > 0
		if !next.Available {
			next.Releases = releases[:1]
		}
	}
	c.mu.Lock()
	changed := c.info.Latest != next.Latest || c.info.Available != next.Available || c.info.Error != next.Error
	c.info = next
	c.mu.Unlock()
	if changed && c.OnChange != nil {
		c.OnChange(c.Info())
	}
	return c.Info()
}

// Run 启动后 1 分钟检查一次，之后按 Interval 周期检查，直到 ctx 结束。
func (c *Checker) Run(ctx context.Context) {
	interval := c.Interval
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c.Check(ctx)
			timer.Reset(interval)
		}
	}
}
