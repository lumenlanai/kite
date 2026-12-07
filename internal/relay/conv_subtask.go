package relay

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

type sessionSubtasksView struct {
	Running          int   `json:"running"`
	Done             int   `json:"done"`
	Failed           int   `json:"failed"`
	Stopped          int   `json:"stopped"`
	LongestRunningMs int64 `json:"longestRunningMs"`
}

func (s *SessionStore) SetSubtaskSummary(summary wire.ConvSubtaskSummary) {
	if summary.Running < 0 || summary.Done < 0 || summary.Failed < 0 || summary.Stopped < 0 || summary.LongestRunningSince < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[summary.SessionID]
	if sess == nil {
		return
	}
	if sess.EndedAt != nil || sess.SuspendedAt != nil {
		summary.Stopped += summary.Running
		summary.Running = 0
		summary.LongestRunningSince = 0
	}
	sess.SubtaskSummary = &summary
}

func (a *App) sessionSubtasksOf(sess Session, now time.Time) *sessionSubtasksView {
	if conn, online := a.hub.DaemonConn(sess.MachineID); online && !conn.convSubtaskCap {
		return nil
	}
	if sess.SubtaskSummary == nil {
		return nil
	}
	summary := *sess.SubtaskSummary
	if sess.EndedAt != nil || sess.SuspendedAt != nil || !sess.Running {
		summary.Stopped += summary.Running
		summary.Running = 0
		summary.LongestRunningSince = 0
	}
	view := &sessionSubtasksView{Running: summary.Running, Done: summary.Done, Failed: summary.Failed, Stopped: summary.Stopped}
	if summary.Running > 0 && summary.LongestRunningSince > 0 && now.UnixMilli() > summary.LongestRunningSince {
		view.LongestRunningMs = now.UnixMilli() - summary.LongestRunningSince
	}
	return view
}
