package relay

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 走 ACP 的 DSH 的续接与结束闸（D1 @4）。
//
// 一次续接是这样走的：relay 发 SessionResume{RequestID=r}，同时把 r 与发出时刻写进会话记录；
// daemon 起新对象后回 SessionStarted{RequestID=r}。relay 只接受带着 r 的那一帧，接受它的那条写入
// 同时把 pending 清空——所以 r 只能用一次；relay 在两步之间重启，r 还在库里，照样认得。

// BeginPendingResume 把一次续接请求记进会话记录。已有未过期的 pending 时返回 false（同一会话同一时刻只有一次在途）。
func (s *SessionStore) BeginPendingResume(sessionID, requestID string, at time.Time) (bool, error) {
	began := false
	_, err := s.updateSession(sessionID, sessionUpdatePendingResume, func(next *Session) bool {
		if next.PendingResumeRequestID != "" && at.Sub(next.PendingResumeAt) <= pendingResumeTTL {
			return false
		}
		next.PendingResumeRequestID, next.PendingResumeAt = requestID, at
		began = true
		return true
	})
	return began && err == nil, err
}

// ClearPendingResume 清掉会话记录里的 pending。requestID 非空时只清这一次（别人后来发起的不动）。
func (s *SessionStore) ClearPendingResume(sessionID, requestID string) (bool, error) {
	return s.updateSession(sessionID, sessionUpdatePendingResume, func(next *Session) bool {
		if next.PendingResumeRequestID == "" || requestID != "" && next.PendingResumeRequestID != requestID {
			return false
		}
		next.PendingResumeRequestID, next.PendingResumeAt = "", time.Time{}
		return true
	})
}

// pendingResumeMatches：这一帧 SessionStarted 带的 RequestID 是不是 relay 自己发出、还没用掉、还没过期的那一次。
func pendingResumeMatches(sess Session, requestID string, now time.Time) bool {
	return requestID != "" && sess.PendingResumeRequestID == requestID &&
		!sess.PendingResumeAt.IsZero() && now.Sub(sess.PendingResumeAt) <= pendingResumeTTL
}

// dshStartedAdmitted 是结束闸对 SessionStarted 的处理，返回 true 表示放行。
//
//   - 不是走 ACP 的 DSH：照旧放行（旧路径上的 DSH 与其它家一点不变）。
//   - relay 记录为已结束：只认带着自己发出、还没用掉、没过期的那个 RequestID 的帧；其余一律丢弃并记审计。
//   - 已在运行：带 RequestID 的帧只可能是已经用掉的那次续接的重放，丢弃；不带的（可靠重试同一次启动）照旧。
func (a *App) dshStartedAdmitted(machineID string, ev wire.SessionStarted) bool {
	sess, ok := a.sessions.Get(ev.SessionID)
	if !ok || !isACPSession(sess) {
		return true
	}
	if sess.Phase == wire.PhasePreparing && sess.PendingResumeRequestID == "" {
		if pending, found := a.phaseStarts.Load(phaseStartKey(machineID, ev.RequestID)); found {
			start := pending.(phaseStartPending)
			return start.sessionID == ev.SessionID && start.runID == sess.RunID
		}
	}
	now := a.sessions.now()
	if sess.EndedAt != nil || (sess.Phase == wire.PhasePreparing && sess.PendingResumeRequestID != "") {
		if pendingResumeMatches(sess, ev.RequestID, now) {
			return true
		}
		a.dshGateAudit(machineID, sess, string(wire.TypeSessionStarted), "resume_request_mismatch")
		return false
	}
	if ev.RequestID != "" {
		a.dshGateAudit(machineID, sess, string(wire.TypeSessionStarted), "resume_request_replayed")
		return false
	}
	return true
}

// dshEndedGateDrops：relay 记录为已结束的 ACP 的 DSH 会话，不再接受会改变活动状态或产生副作用的帧。
// 闸放在类型分派之后，由各个 case 自己调用；TermDelivered 与 SessionDone 不调用它（必须照常落账 / 幂等）。
func (a *App) dshEndedGateDrops(machineID, sessionID string, frame wire.Type) bool {
	sess, ok := a.sessions.Get(sessionID)
	if !ok || !isACPSession(sess) || sess.EndedAt == nil {
		return false
	}
	a.dshGateAudit(machineID, sess, string(frame), "session_ended")
	return true
}

// dshGateAudit 留痕。只落结构化日志：新增审计动作名要平台先登记，本版不新增。
func (a *App) dshGateAudit(machineID string, sess Session, frame, reason string) {
	if a.log != nil {
		a.log.Warn("relay: 已结束的 DSH 会话收到不该有的帧，已丢弃",
			zap.String("machine", machineID), zap.String("session", sess.ID), zap.String("frame", frame), zap.String("reason", reason))
	}
}

// newResumeRequestID：续接请求编号，只在 relay 里生成。
func newResumeRequestID() string { return "rr-" + uuid.NewString() }

// beginDSHResume 在下发 SessionResume 之前登记 pending。返回要放进帧里的 RequestID（非 ACP 的 DSH 返回空串，帧不变）。
func (a *App) beginDSHResume(sess Session) (requestID string, began bool, err error) {
	if !isACPSession(sess) {
		return "", true, nil
	}
	id := newResumeRequestID()
	ok, err := a.sessions.BeginPendingResume(sess.ID, id, a.sessions.now())
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	return id, true, nil
}

// expirePendingResumes 把过期的 pending 清掉：会话保持已结束，网页收到一条 resume_incomplete 的会话错误
// （文案由网页按码查，见 P4）。返回清了几个。
func (a *App) expirePendingResumes(ctx context.Context) int {
	now := a.sessions.now()
	n := 0
	for _, sess := range a.sessions.List() {
		if sess.PendingResumeRequestID == "" || now.Sub(sess.PendingResumeAt) <= pendingResumeTTL {
			continue
		}
		if err := a.failPreparingResume(sess.MachineID, sess.ID, sess.PendingResumeRequestID); err != nil {
			continue
		}
		cleared, err := a.sessions.ClearPendingResume(sess.ID, sess.PendingResumeRequestID)
		if err != nil || !cleared {
			continue
		}
		n++
		a.resumeInflight.clear(sess.ID)
		a.emitResumeIncomplete(sess)
	}
	return n
}

func (a *App) emitResumeIncomplete(sess Session) {
	f, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{SessionID: sess.ID, Code: resumeIncompleteCode})
	if err != nil {
		return
	}
	f.MachineID = sess.MachineID
	f.Seq = a.sessions.Append(sess.ID, f)
	a.broadcastSessionEvent(sess.ID, f)
}
