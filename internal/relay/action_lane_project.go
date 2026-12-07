package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

const (
	laneStatusSessionEnded = "session_ended"
	laneStatusOffline      = "offline"
)

func (a *App) laneReconnectGrace() time.Duration {
	if a.cfg.LaneReconnectGrace > 0 {
		return a.cfg.LaneReconnectGrace
	}
	return unhostedSuspendGrace
}

func laneSessionState(s Session, now time.Time, grace time.Duration) string {
	if s.EndedAt != nil {
		return "ended"
	}
	if s.SuspendedAt != nil {
		if now.Sub(*s.SuspendedAt) <= grace {
			return "reconnecting"
		}
		return "offline"
	}
	if s.Running {
		if s.Blocked {
			return "waiting"
		}
		return "running"
	}
	return "ended"
}

func laneSessionActive(state string) bool {
	return state == "running" || state == "waiting" || state == "reconnecting"
}

// All read surfaces project from the same session snapshot. Stored review/completion
// decisions remain intact; an ended pointer cannot hide a newly resumed conversation.
func (a *App) projectActionLanes(t AgentTask, lanes []ActionLane, now time.Time) []resumeLaneView {
	sessions := a.taskSessions(t.ID)
	archived, err := a.sessions.ArchivedIDsByTask(context.Background(), t.ID)
	if err != nil {
		a.log.Warn("relay: 查询行动已归档对话失败", zap.String("task", t.ID), zap.Error(err))
	}
	governance, governanceErr := governanceOf(t)
	out := make([]resumeLaneView, 0, len(lanes))
	conflicts := map[string]string{}
	for _, lane := range lanes {
		v := resumeLaneView{actionLaneWire: projectLaneWire(lane), DeclaredStatus: lane.Status}
		var best *Session
		for i := range sessions {
			s := &sessions[i]
			if s.ID != lane.SessionID && s.TaskLane != lane.LaneKey {
				continue
			}
			active := laneSessionActive(laneSessionState(*s, now, a.laneReconnectGrace()))
			if best == nil || (active && !laneSessionActive(laneSessionState(*best, now, a.laneReconnectGrace()))) ||
				(active == laneSessionActive(laneSessionState(*best, now, a.laneReconnectGrace())) && s.StartedAt.After(best.StartedAt)) {
				best = s
			}
		}
		if best != nil {
			sv := a.resumeSessionViewOf(*best)
			sv.State = laneSessionState(*best, now, a.laneReconnectGrace())
			v.Session, v.SessionID = &sv, best.ID
		} else if lane.SessionID != "" {
			state := "removed"
			if archived[lane.SessionID] {
				state = "archived"
			}
			v.Session = &resumeSessionView{SessionID: lane.SessionID, State: state}
		}
		switch lane.Status {
		case laneStatusDone, laneStatusDropped:
			// A human completion decision is never undone by a lingering session.
		default:
			if v.Session != nil && laneSessionActive(v.Session.State) {
				if lane.Status == laneStatusRunning || lane.Status == laneStatusPlanned || best.ID != lane.SessionID || best.StartedAt.After(lane.UpdatedAt) {
					v.Status = laneStatusRunning
				}
			} else if lane.Status == laneStatusRunning {
				v.Status = laneStatusSessionEnded
				if v.Session != nil && v.Session.State == "offline" {
					v.Status = laneStatusOffline
				}
			}
		}
		if governance.Mode == "enforce" && v.Contract == nil {
			v.Contract = &LaneContract{}
		}
		declaredDeliveredWithoutFacts := laneDeliveredWithoutFacts(v)
		v = projectLaneFacts(v, lanes, governance.Mode == "enforce")
		if declaredDeliveredWithoutFacts {
			// 主持在 upsert_lane 里标了 delivered / in_review、还没补交付事实：保留声明状态，
			// 只在摘要里列「待补交付事实」，不算状态冲突（EF §E3）。
			v.Status = v.DeclaredStatus
		}
		startedAt := time.Time{}
		if best != nil {
			startedAt = best.StartedAt
		}
		conflicts[lane.LaneKey] = laneConflictOf(v.DeclaredStatus, v.Session, lane.SessionID != "" || len(lane.History) > 0, startedAt, lane.UpdatedAt)
		if c := v.Contract; c != nil {
			v.DependencyOverrideReason = c.DependencyOverrideReason
			v.Scenes = c.Scenes
			for _, r := range c.Reviews {
				if r.Verdict == "must_fix" {
					v.ReworkCount++
				}
			}
			v.Kind, v.Tags, v.Covers, v.DependsOn, v.Deliverables, v.Reviews = c.Kind, c.Tags, c.Covers, c.DependsOn, c.Deliverables, c.Reviews
			v.Brief = &laneBriefView{Path: v.BriefDoc, Version: c.BriefVersion}
			v.Carrier = &laneCarrierView{Planned: c.Planned, Actual: c.Actual}
		}
		out = append(out, v)
	}
	// Resolve dependencies from the same completed-delivery projection as dispatch.
	// Completion is determined before this pass, so roster order cannot affect it.
	completed := map[string]bool{}
	for _, v := range out {
		completed[v.LaneKey] = v.Status == laneStatusDone
	}
	for i := range out {
		v := &out[i]
		if c := v.Contract; c != nil && c.DependencyOverrideReason == "" &&
			(v.Status == laneStatusQueued || v.Status == laneStatusPlanned || v.Status == laneStatusRunning || v.Status == laneStatusDispatched || v.Status == laneStatusSessionEnded || v.Status == laneStatusOffline) {
			for _, dep := range c.DependsOn {
				if !completed[dep] {
					v.Status = laneStatusBlocked
					break
				}
			}
		}
		v.Derived = laneDerived{Status: v.Status, Reason: v.Status}
		declaredNoFacts := laneDeliveredWithoutFacts(*v)
		if declaredNoFacts {
			v.Derived.Reason = "delivered_without_facts"
		}
		if governanceErr != nil {
			v.Status = laneStatusBlocked
			v.Derived.Status = laneStatusBlocked
			v.Derived.Conflict = "action_policy_invalid"
		}
		if governanceErr == nil {
			v.Derived.Conflict = conflicts[v.LaneKey]
		}
	}
	return out
}

// laneDerived is the same projection on Web, MCP, resume and digest surfaces.
type laneDerived struct {
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Conflict string `json:"conflict,omitempty"`
}

func projectLaneFacts(v resumeLaneView, lanes []ActionLane, enforce bool) resumeLaneView {
	if !enforce && (v.Status == laneStatusDone || v.Status == laneStatusDropped) {
		return v
	}
	c := v.Contract
	if c == nil {
		return v
	} // Existing actions retain their declared completion decisions.
	if v.Status == laneStatusDropped || v.Status == laneStatusBlocked {
		return v
	}
	var delivered, reviewed time.Time
	verdict := ""
	for _, d := range c.Deliverables {
		if d.At.After(delivered) {
			delivered = d.At
		}
	}
	for _, r := range c.Reviews {
		if r.At.After(reviewed) {
			reviewed = r.At
			verdict = r.Verdict
		}
	}
	if reviewed.After(delivered) && verdict == "must_fix" {
		v.Status = laneStatusRework
		return v
	}
	if !delivered.IsZero() && (c.DispatchedAt == nil || delivered.After(*c.DispatchedAt)) {
		if v.DeclaredStatus == laneStatusDone {
			v.Status = laneStatusDone
			return v
		}
		v.Status = laneStatusDelivered
		for _, l := range lanes {
			if l.Contract == nil || l.Contract.Kind != "review" || l.Status != laneStatusRunning {
				continue
			}
			for _, cover := range l.Contract.Covers {
				if cover.Kind == "support" && cover.LaneKey == v.LaneKey {
					v.Status = laneStatusInReview
				}
			}
		}
		return v
	}
	if v.Status == laneStatusDone || v.Status == laneStatusDelivered || v.Status == laneStatusInReview {
		// 声明 delivered / in_review 却没有交付事实、对话也已结束：保留声明（不降级），由上层记 delivered_without_facts。
		if laneDeliveredWithoutFacts(v) {
			return v
		}
		v.Status = laneStatusSessionEnded
		if v.Session != nil && laneSessionActive(v.Session.State) {
			v.Status = laneStatusRunning
		}
	}
	if v.Status == laneStatusPlanned && len(v.History) == 0 {
		v.Status = laneStatusQueued
	}
	return v
}

// laneConflictOf 只在两类真矛盾时返回 lane_status_conflict（EF §E3）：
//  1. 声明在跑 / 已派出，或 queued 但已经有过对话，而对话已结束 / 已移除 / 找不到；
//  2. 声明 done / dropped，而对话还在跑，且这个对话开始晚于路的最后更新。
//
// 其余（planned→queued、依赖导致 blocked、交付事实推出 delivered、待审推出 in_review、must_fix 推出 rework、
// delivered + 已关）都不算冲突，只显示推导状态。
func laneConflictOf(declared string, sess *resumeSessionView, hadSession bool, sessionStarted, laneUpdated time.Time) string {
	active := sess != nil && laneSessionActive(sess.State)
	switch declared {
	case laneStatusRunning, laneStatusDispatched:
		if hadSession && !active {
			return "lane_status_conflict"
		}
	case laneStatusQueued:
		if hadSession && !active {
			return "lane_status_conflict"
		}
	case laneStatusDone, laneStatusDropped:
		if active && !sessionStarted.IsZero() && sessionStarted.After(laneUpdated) {
			return "lane_status_conflict"
		}
	}
	return ""
}

// One definition for roster, digest and fact projection: facts from a previous
// dispatch cannot satisfy the current declaration.
func laneDeliveredWithoutFacts(v resumeLaneView) bool {
	if v.DeclaredStatus != laneStatusDelivered && v.DeclaredStatus != laneStatusInReview {
		return false
	}
	if v.Session != nil && laneSessionActive(v.Session.State) {
		return false
	}
	if c := v.Contract; c != nil {
		for _, d := range c.Deliverables {
			if c.DispatchedAt == nil || d.At.After(*c.DispatchedAt) {
				return false
			}
		}
	}
	return true
}
