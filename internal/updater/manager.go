package updater

import (
	"context"
	"time"
)

// Manager 服务内的更新入口：检查结果 + 升级状态 + 提交升级。
type Manager struct {
	Checker *Checker
	DataDir string
	// Mode 固定的部署方式；为空时每次按 UnitDir 重新判断（装好升级器后不用重启服务就能生效）。
	Mode    string
	UnitDir string
}

func (m *Manager) mode() string {
	if m.Mode != "" {
		return m.Mode
	}
	return DetectMode(m.UnitDir)
}

// State GET /api/update 的响应。
type State struct {
	Info
	Status
	// CanApply 能在界面里一键升级（已装升级器且有新版本、没有进行中的升级）。
	CanApply bool `json:"can_apply"`
}

// State 当前检查结果与升级状态。
func (m *Manager) State() State {
	info := m.Checker.Info()
	mode := m.mode()
	status := ReadStatus(m.DataDir, mode, time.Now())
	return State{Info: info, Status: status, CanApply: CanUpgrade(mode) && info.Available && status.Pending == nil && status.Running == nil}
}

// Check 立即检查。
func (m *Manager) Check(ctx context.Context) State {
	m.Checker.Check(ctx)
	return m.State()
}

// CanUpgrade 这种部署方式能否在界面里一键升级。
func CanUpgrade(mode string) bool { return mode == ModeSystemd || mode == ModeSupervisor }

// ErrUnsupported 当前部署不能在线升级。
type ErrUnsupported struct{ Hint string }

func (e ErrUnsupported) Error() string { return "online upgrade is not available here: " + e.Hint }

// ErrNotNewer 请求的版本不比当前新（或不在已发布列表里）。
type ErrNotNewer struct{ Tag string }

func (e ErrNotNewer) Error() string { return e.Tag + " is not a newer published release" }

// Apply 请求升级到 tag（必须是检查到的、比当前新的正式版本）。
func (m *Manager) Apply(tag string) (State, error) {
	if mode := m.mode(); !CanUpgrade(mode) {
		return m.State(), ErrUnsupported{Hint: ReadStatus(m.DataDir, mode, time.Now()).Hint}
	}
	known := false
	for _, release := range m.Checker.Info().Releases {
		if release.Tag == tag && Newer(tag, m.Checker.Current) {
			known = true
		}
	}
	if !known {
		return m.State(), ErrNotNewer{Tag: tag}
	}
	if err := RequestUpgrade(m.DataDir, tag, m.Checker.Current, time.Now()); err != nil {
		return m.State(), err
	}
	return m.State(), nil
}
