package api

import (
	"errors"
	"net/http"

	"github.com/genguzzz/restockd/internal/updater"
)

// ---- 版本与在线升级 ----

func (s *Server) updateState() updater.State {
	if s.updates == nil {
		return updater.State{Info: updater.Info{Current: updater.Version, Releases: []updater.Release{}}, Status: updater.Status{Mode: updater.ModeDev}}
	}
	return s.updates.State()
}

// handleUpdate 当前版本、检查到的新版本（含更新日志）与升级状态。
func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.updateState())
}

// handleUpdateCheck 立即检查新版本。
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if s.updates == nil {
		writeJSON(w, http.StatusOK, s.updateState())
		return
	}
	writeJSON(w, http.StatusOK, s.updates.Check(r.Context()))
}

// handleUpdateApply 请求升级到 {"tag": "vX.Y.Z"}：由 root 侧的升级器下载、替换并重启，服务随即重启。
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tag string `json:"tag"`
	}
	if !decode(w, r, &body) {
		return
	}
	if s.updates == nil {
		writeError(w, http.StatusBadRequest, "online upgrade is not available")
		return
	}
	state, err := s.updates.Apply(body.Tag)
	var unsupported updater.ErrUnsupported
	var notNewer updater.ErrNotNewer
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, state)
	case errors.Is(err, updater.ErrBusy):
		writeError(w, http.StatusConflict, err.Error())
	case errors.As(err, &unsupported), errors.As(err, &notNewer):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, err)
	}
}
