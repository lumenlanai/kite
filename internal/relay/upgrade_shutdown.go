package relay

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/updatepolicy"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// upgrade_shutdown.go —— 升级时一次关停全部对话、新版健康后按名单恢复。
//
// 名单（shutdown list）是 relay 里唯一的恢复依据：决定执行升级时先把要恢复的会话逐个写进
// sessions.auto_upgrade_resume_json（Result=planned），再发关停帧；新版健康、兜底扫描或 relay 重启后的
// 重扫都读同一份名单。每条记录只能单向走 planned → pending → done|failed，或 planned → expired，
// 所以健康帧、hello、兜底扫描重复触发都是空操作（I3）。

const (
	// 名单记录的状态（autoUpgradeResume.Result）。pending / ok / failed 是基线已有的取值。
	upgradeResumePlanned = "planned"
	upgradeResumePending = "pending"
	upgradeResumeExpired = "expired"
	// An exclusion tracks a possible interruption without creating a recovery list entry.
	upgradeResumeExcluded = "excluded"
	upgradeCannotContinue = "agent_cannot_continue"

	upgradeOutcomeUpdated    = "updated"
	upgradeOutcomeRolledBack = "rolled_back"
	upgradeOutcomeNotRun     = "not_run"

	// upgradeShutdownCloseLimit 之外再留 10s 给 daemon 收尾与回执，到点无论回没回齐都下发 Force（I2）。
	upgradeShutdownForceGrace = updatepolicy.UpgradeShutdownForceGrace
)

// upgradeMember 是与主持一并进入关停名单、会在主持说明中点名的成员（I5）。
type upgradeMember struct {
	SessionID string `json:"sessionId"`
	Lane      string `json:"lane,omitempty"`
}

func upgradeShutdownListKey(machineID, to string) string {
	return machineID + ":" + to
}

// shutdownKindOf 是「这次升级关停后要不要自动恢复」的唯一判据。
// host（行动主持）、solo（单独在跑的对话）与 member（行动成员）进名单。
func (a *App) shutdownKindOf(s Session) (kind, reason string) {
	switch {
	case s.Kind == wire.SessionKindShell:
		return "", "shell"
	case s.ActionRole != "":
		return "", "action_role"
	case !s.TUI && s.Phase != wire.PhasePreparing && !a.acpSupportsUpgradeResume(s):
		return "", upgradeCannotContinue
	case s.TaskRole == taskRoleMain:
		return "host", ""
	case s.TaskRole == taskRoleMember:
		return "member", ""
	default:
		return "solo", ""
	}
}

func (a *App) acpSupportsUpgradeResume(s Session) bool {
	// Resumable is reported for ended sessions. While live, use the recorded carrier
	// and the machine's agent capabilities, then let session.done/hello verify the saved context.
	if !isACPSession(s) {
		return false
	}
	// Older daemons (including rc.4) leave Caps.Resume false for managed DeepSeek ACP,
	// which persists its native ID and has its own resume path.
	if dshACPSession(s) {
		return true
	}
	info, ok := a.reportedAgentInfo(s.MachineID, s.Agent)
	return ok && info.Caps != nil && info.Caps.ACP && info.Caps.Resume
}

// shutdownStateOf 记下关停那一刻这个对话在做什么，恢复说明里如实告诉它（state.*）。
func shutdownStateOf(s Session) string {
	switch {
	case s.PhaseWaiting || s.Blocked:
		return "waiting"
	case s.Phase == wire.PhasePreparing:
		return "idle"
	case s.Phase == wire.PhaseTurnRunning:
		return "interrupted"
	default:
		return "idle"
	}
}

// openUpgradeShutdownRecords 取这台电脑上还没结的名单记录（内存里的会话行；relay 启动时随会话回填）。
func (a *App) openUpgradeShutdownRecords(machineID string) []Session {
	var out []Session
	for _, s := range a.sessions.List() {
		if s.MachineID != machineID || s.AutoUpgradeResume == nil {
			continue
		}
		rec := s.AutoUpgradeResume
		if rec.Result == upgradeResumePlanned && rec.ListKey != "" {
			out = append(out, s)
		}
	}
	return out
}

// hasOpenUpgradeShutdown 是控制作业谓词：这台电脑上还有没结的关停名单。
func (a *App) hasOpenUpgradeShutdown(machineID string) bool {
	return len(a.openUpgradeShutdownRecords(machineID)) > 0
}

// A list entry with no attempt time is waiting for upgrade admission to reopen.
func (r *autoUpgradeResume) awaitingDispatch() bool {
	return r != nil && r.Result == upgradeResumePending && r.ListKey != "" && r.At.IsZero()
}

// activeUpgradeShutdownList 返回这台电脑上正在进行的名单标识（可能属于另一个目标版本）。
func (a *App) activeUpgradeShutdownList(machineID string) (string, bool) {
	records := a.openUpgradeShutdownRecords(machineID)
	if len(records) == 0 {
		return "", false
	}
	return records[0].AutoUpgradeResume.ListKey, true
}

// upgradeResumePlanView 返回最近一次关停名单，包含已落定的恢复结果。
func (a *App) upgradeResumePlanView(machineID string) []map[string]any {
	out := []map[string]any{}
	var listKey string
	var decidedAt time.Time
	for _, s := range a.sessions.List() {
		if s.MachineID != machineID || s.AutoUpgradeResume == nil {
			continue
		}
		rec := s.AutoUpgradeResume
		if rec.ListKey == "" {
			continue
		}
		if listKey == "" || rec.DecidedAt.After(decidedAt) {
			listKey, decidedAt = rec.ListKey, rec.DecidedAt
			out = out[:0]
		}
		if rec.ListKey != listKey || !rec.DecidedAt.Equal(decidedAt) {
			continue
		}
		entry := map[string]any{"sessionId": s.ID, "kind": rec.Kind, "state": rec.State, "result": rec.Result}
		if rec.Shells > 0 {
			entry["backgroundCommandsAtShutdown"] = rec.Shells
		}
		if rec.Code != "" {
			entry["code"] = rec.Code
		}
		out = append(out, entry)
	}
	return out
}

// hasUpgradeShutdownWork keeps the sweeper running for lists and excluded conversations.
func (s *SessionStore) hasUpgradeShutdownWork() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.sessions {
		if sess == nil || sess.AutoUpgradeResume == nil {
			continue
		}
		if sess.AutoUpgradeResume.awaitingDispatch() ||
			sess.AutoUpgradeResume.Result == upgradeResumePlanned && sess.AutoUpgradeResume.ListKey != "" ||
			sess.AutoUpgradeResume.Result == upgradeResumeExcluded {
			return true
		}
	}
	return false
}

// prepareShutdownList writes a complete recovery list before a frame can be sent.
func (a *App) prepareShutdownList(ctx context.Context, machineID string, attempt *upgradeAttempt) (func(), error) {
	now, target := attempt.ReservedAt, attempt.Target
	hello, _ := a.upgradeScheduler.candidate(machineID)
	from := daemonBuildID(hello)
	listKey := upgradeShutdownListKey(machineID, target)
	records := make(map[string]*autoUpgradeResume, len(attempt.Rows))
	members := make(map[string][]upgradeMember)
	for _, row := range attempt.Rows {
		kind, reason := a.shutdownKindOf(row)
		if kind == "" {
			if reason == upgradeCannotContinue {
				records[row.ID] = &autoUpgradeResume{Result: upgradeResumeExcluded, Code: "not_resumable", To: target, At: now, DecidedAt: now}
			}
			continue
		}
		attempt.ListSize++
		records[row.ID] = &autoUpgradeResume{
			At: now, DecidedAt: now, Result: upgradeResumePlanned, Code: reason, ListKey: listKey,
			From: from, To: target, Kind: kind, State: shutdownStateOf(row), Shells: row.BackgroundShells,
			AttemptID: attempt.ID, RunID: attempt.RunID, Owner: attempt.Owner,
		}
		if kind == "member" {
			members[row.TaskID] = append(members[row.TaskID], upgradeMember{SessionID: row.ID, Lane: row.TaskLane})
		}
	}
	previous := make(map[string]*autoUpgradeResume, len(records))
	written := make(map[string]*autoUpgradeResume, len(records))
	rollback := func() {
		ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
		defer cancel()
		for id, old := range previous {
			if _, err := a.sessions.updateSessionContext(ctx, id, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
				if next.AutoUpgradeResume != written[id] {
					return false
				}
				next.AutoUpgradeResume = old
				return true
			}); err != nil {
				a.log.Warn("upgrade shutdown rollback failed", zap.String("session", id), zap.Error(err))
			}
		}
	}
	for _, row := range attempt.Rows {
		record := records[row.ID]
		if record == nil {
			continue
		}
		if record.Kind == "host" {
			record.Members = members[row.TaskID]
		}
		if record.Result == upgradeResumePlanned {
			record.ListSize = attempt.ListSize
		}
		var original *autoUpgradeResume
		if row.AutoUpgradeResume != nil && row.AutoUpgradeResume.Result == upgradeResumePending && row.Running && row.Phase != wire.PhasePreparing {
			closed := *row.AutoUpgradeResume
			closed.Result, closed.Code = "ok", ""
			settled, err := a.sessions.updateSessionContext(ctx, row.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
				if next.AutoUpgradeResume != row.AutoUpgradeResume || !next.Running || next.Phase == wire.PhasePreparing {
					return false
				}
				next.AutoUpgradeResume = &closed
				return true
			})
			if err != nil {
				rollback()
				return func() {}, err
			}
			if settled {
				previous[row.ID], written[row.ID] = row.AutoUpgradeResume, &closed
			}
		}
		changed, err := a.sessions.updateSessionContext(ctx, row.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			original = next.AutoUpgradeResume
			if original != nil {
				if original.Result == upgradeResumePlanned {
					return false
				}
				if original.Result == upgradeResumePending && (!next.Running || next.Phase == wire.PhasePreparing) {
					return false
				}
			}
			next.AutoUpgradeResume = record
			return true
		})
		if err != nil || !changed {
			rollback()
			return func() {}, fmt.Errorf("prepare shutdown for %s: %v (written=%t)", row.ID, err, changed)
		}
		if _, exists := previous[row.ID]; !exists {
			previous[row.ID] = original
		}
		written[row.ID] = record
	}
	return rollback, nil
}

func (a *App) commitShutdownLocked(machineID string, attempt *upgradeAttempt) {
	attempt.Phase = "shutdown_sent"
	a.sendUpgradeShutdownFrames(machineID, a.recordsForAttempt(machineID, attempt))
	a.armUpgradeShutdownDeadline(machineID, attempt.ID)
	a.closeUpdateWindowLocked(machineID, updateWindowHandedOff, a.sessions.now())
	a.deferUpgradeAudit(machineID, AuditEntry{Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: attempt.RunOwner,
		Detail: fmt.Sprintf("shutdown list %s: %d sessions, run=%s", upgradeShutdownListKey(machineID, attempt.Target), attempt.ListSize, attempt.RunID)})
}

func (a *App) recordsForAttempt(machineID string, attempt *upgradeAttempt) []Session {
	var rows []Session
	for _, s := range a.openUpgradeShutdownRecords(machineID) {
		if s.AutoUpgradeResume.AttemptID == attempt.ID || attempt.Legacy && s.AutoUpgradeResume.To == attempt.Target && s.AutoUpgradeResume.AttemptID == "" {
			rows = append(rows, s)
		}
	}
	return rows
}

func (a *App) sendUpgradeShutdownFrames(machineID string, records []Session) {
	if _, ok := a.upgradeScheduler.candidate(machineID); !ok {
		return
	}
	for _, s := range records {
		if !s.Running || s.SuspendedAt != nil {
			continue
		}
		runID := s.RunID
		if s.PhaseLegacy {
			runID = ""
		}
		f, err := wire.NewFrame(wire.TypeSessionUpgradeDrain, wire.SessionUpgradeDrain{SessionID: s.ID, RunID: runID, Shutdown: true})
		if err == nil {
			_ = a.hub.SendToDaemon(machineID, f)
		}
	}
}

// noteSessionStartedDuringShutdown：名单已经不收新会话，但 daemon 手里还可能有一个正在起的会话
// （决定时刻之后才报 session.started）。它报到的这一刻补发一帧，别让它漏在关停之外。
func (a *App) noteSessionStartedDuringShutdown(machineID, sessionID, runID string) {
	attempt := a.currentUpgradeAttempt(machineID)
	if attempt == nil || attempt.Phase != "shutdown_sent" {
		return
	}
	records := a.recordsForAttempt(machineID, attempt)
	if len(records) != attempt.ListSize {
		return
	}
	if _, ok := a.upgradeScheduler.candidate(machineID); !ok {
		return
	}
	for _, s := range records {
		if s.ID != sessionID {
			continue
		}
		f, err := wire.NewFrame(wire.TypeSessionUpgradeDrain, wire.SessionUpgradeDrain{SessionID: sessionID, RunID: runID, Shutdown: true})
		if err == nil {
			_ = a.hub.SendToDaemon(machineID, f)
		}
		return
	}
}

// The callback only wakes the executor, and only for the attempt that armed it.
func (a *App) armUpgradeShutdownDeadline(machineID, attemptID string) {
	attempt := a.currentUpgradeAttempt(machineID)
	if attempt == nil || attempt.ID != attemptID || !attempt.Deadline.IsZero() {
		return
	}
	attempt.Deadline = a.sessions.now().Add(a.upgradeShutdownForceDelay)
	a.upgradeAfterFunc(a.upgradeShutdownForceDelay, func() {
		unlock := a.lockMachineLifecycle(machineID)
		current := a.currentUpgradeAttempt(machineID)
		matches := current != nil && current.ID == attemptID
		unlock()
		if matches {
			a.wakeUpgrade(machineID)
		}
	})
}

// upgradeSendWaitReason uses the currently admitted connection and ignores audit rows.
func (a *App) upgradeSendWaitReason(machineID, target string, now time.Time, immediate bool) (wire.UpdateWaitReason, string) {
	reason := wire.UpdateWaitReason{Target: target}
	conn, online := a.hub.DaemonConn(machineID)
	if !online {
		reason.Code = "not_applicable"
		return reason, ""
	}
	var need bool
	var err error
	if conn.upgradeVersion != "" {
		need, err = release.NeedsUpgrade(release.Baseline(conn.upgradeVersion), conn.upgradeBuildID, target)
	} else if machine, ok := a.registry.Get(machineID); ok {
		need, err = machineNeedsUpgrade(&machine, target)
	} else if hello, ok := a.upgradeScheduler.candidate(machineID); ok {
		need, err = release.NeedsUpgrade(release.Baseline(hello.Version), daemonBuildID(hello), target)
	}
	if err != nil || !need {
		reason.Code = "not_applicable"
		return reason, ""
	}
	if progress := conn.upgradeProgress.Load(); progress != nil && progress.InProgress {
		reason.Code, reason.RunID = "update_in_progress", progress.RunID
		if progress.Target != "" {
			reason.Target = progress.Target
		}
		return reason, ""
	}
	var failure upgradeFailBackoff
	if !immediate {
		failure = a.upgradeScheduler.failureBackoff(machineID, target)
	}
	source := "send"
	if remaining := a.upgradeBackoff.remaining(machineID, target, now); remaining > 0 {
		reason.NextAt = now.Add(remaining)
	}
	if failure.nextAt.After(now) && !failure.nextAt.Before(reason.NextAt) {
		reason.NextAt = failure.nextAt
		source = "relay"
		if failure.daemonRetry {
			source = "daemon"
		}
	}
	if !reason.NextAt.IsZero() {
		reason.Code, reason.Count, reason.NextAtSource = "backoff", failure.failures, source
		return reason, source
	}
	return wire.UpdateWaitReason{}, ""
}

func (a *App) sendAttemptForceLocked(machineID, attemptID, detail string) (bool, wire.UpdateWaitReason) {
	attempt := a.currentUpgradeAttempt(machineID)
	if attempt == nil || attempt.ID != attemptID || attempt.Phase == "reserved" {
		return false, wire.UpdateWaitReason{Code: "not_applicable"}
	}
	reason := wire.UpdateWaitReason{Target: attempt.Target, RunID: attempt.RunID}
	conn, _ := a.hub.DaemonConn(machineID)
	if conn == nil || conn.admissionGen != attempt.ConnGen || !a.hub.isCurrentDaemon(machineID, conn) {
		reason.Code = "not_applicable"
		return false, reason
	}
	if !a.attemptTargetAvailable(machineID, attempt) {
		reason.Code = "not_applicable"
		return false, reason
	}
	if !attempt.ForcedAt.IsZero() {
		reason.Code = "update_in_progress"
		return false, reason
	}
	m, _ := a.registry.Get(machineID)
	if !m.UpgradeBlockersKnown {
		reason.Code = "blockers_unknown"
		return false, reason
	}
	if jobs := machineUpdateReleaseJobs(m.UpgradeBlockers); len(jobs) > 0 {
		reason.Code, reason.JobID = "release_job", jobs[0].JobID
		return false, reason
	}
	now := a.sessions.now()
	if wait, _ := a.upgradeSendWaitReason(machineID, attempt.Target, now, attempt.Owner == "manual"); wait.Code != "" {
		return false, wait
	}
	frame := wire.DaemonUpgrade{TargetVersion: attempt.Target, NoDelta: !a.cfg.UpdateDelta, Force: true,
		RunID: attempt.RunID, ExpiresAt: attempt.ReservedAt.Add(a.updatePolicy.InstallTimeout).Format(time.RFC3339Nano)}
	if attempt.Owner == "manual" {
		frame.Reason = wire.UpgradeReasonUserForced
	}
	f, err := wire.NewFrame(wire.TypeDaemonUpgrade, frame)
	if err != nil {
		reason.Code = "state_unavailable"
		return false, reason
	}
	f.MachineID = machineID
	attempt.ForcedAt = now
	if _, err := a.hub.sendToDaemonCheckedGen(machineID, f, attempt.ConnGen); err != nil {
		attempt.ForcedAt = time.Time{}
		reason.Code = "state_unavailable"
		return false, reason
	}
	attempt.Phase = "forced"
	a.upgradeScheduler.markShutdown(machineID, attempt.Target, attempt.Deadline)
	a.upgradeScheduler.markShutdownForced(machineID, attempt.Target)
	a.upgradeBackoff.mark(machineID, attempt.Target, now)
	a.registry.SetUpgradeStatus(machineID, "upgrading", "")
	a.deferUpgradeAudit(machineID, AuditEntry{Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: attempt.RunOwner,
		Detail: fmt.Sprintf("force upgrade to %s (%s), run=%s", attempt.Target, detail, attempt.RunID)})
	return true, wire.UpdateWaitReason{}
}

// resumeFromShutdownList 是恢复的唯一入口：逐条 planned → pending（I3），等这台电脑不再有未结的
// 关停名单和升级尝试，放开准入后再起会话并登记确认上限（I8）。
func (a *App) resumeFromShutdownList(machineID, version, outcome string) {
	if machineID == "" || version == "" {
		return
	}
	a.claimShutdownList(machineID, version, outcome)
	unlock := a.lockMachineLifecycle(machineID)
	resumes := a.releaseShutdownResumesLocked(machineID)
	unlock()
	a.startShutdownResumes(machineID, resumes)
}

type shutdownResume struct {
	sessionID, outcome string
	at                 time.Time
}

// claimShutdownList moves the list's planned rows to pending without an attempt time; a
// row left planned by a failed write keeps the list open, so nothing is started yet.
func (a *App) claimShutdownList(machineID, version, outcome string) {
	if machineID == "" || version == "" {
		return
	}
	listKey := upgradeShutdownListKey(machineID, version)
	for _, s := range a.openUpgradeShutdownRecords(machineID) {
		if s.AutoUpgradeResume.ListKey != listKey {
			continue
		}
		_, err := a.sessions.updateSession(s.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if next.AutoUpgradeResume == nil || next.AutoUpgradeResume.Result != upgradeResumePlanned || next.AutoUpgradeResume.ListKey != listKey {
				return false
			}
			attempt := *next.AutoUpgradeResume
			attempt.Result, attempt.Outcome, attempt.At = upgradeResumePending, outcome, time.Time{}
			next.AutoUpgradeResume = &attempt
			return true
		})
		if err != nil {
			a.log.Warn("升级恢复名单转移失败", zap.String("session", s.ID), zap.Error(err))
		}
	}
}

// releaseShutdownResumesLocked runs under the machine lifecycle lock. Once no attempt and no
// open shutdown list hold the computer, it reopens admission and stamps every waiting entry;
// the caller starts the returned resumes after unlocking, so they pass the same drain gate
// as a user's resume.
func (a *App) releaseShutdownResumesLocked(machineID string) []shutdownResume {
	if a.currentUpgradeAttempt(machineID) != nil || a.hasOpenUpgradeShutdown(machineID) {
		return nil
	}
	var waiting []Session
	for _, s := range a.sessions.ListByMachine(machineID) {
		if s.AutoUpgradeResume.awaitingDispatch() {
			waiting = append(waiting, s)
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	a.upgradeScheduler.clearShutdown(machineID)
	a.upgradeScheduler.clearDrain(machineID)
	type listOutcome struct{ listKey, outcome string }
	var resumes []shutdownResume
	lists := map[listOutcome]int{}
	for _, s := range waiting {
		// I8：确认从各自发出恢复的这一刻算，不从决定时刻算。
		at := time.Now().UTC()
		var outcome string
		changed, err := a.sessions.updateSession(s.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if !next.AutoUpgradeResume.awaitingDispatch() {
				return false
			}
			attempt := *next.AutoUpgradeResume
			attempt.At, outcome = at, attempt.Outcome
			next.AutoUpgradeResume = &attempt
			return true
		})
		if err != nil {
			a.log.Warn("升级恢复发起记录保存失败", zap.String("session", s.ID), zap.Error(err))
		}
		if changed {
			resumes = append(resumes, shutdownResume{sessionID: s.ID, outcome: outcome, at: at})
			lists[listOutcome{s.AutoUpgradeResume.ListKey, outcome}]++
		}
	}
	if len(resumes) == 0 {
		return nil
	}
	for list, n := range lists {
		a.audit.Log(AuditEntry{
			Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "relay",
			Detail: fmt.Sprintf("resume from shutdown list %s: %d sessions outcome=%s", list.listKey, n, list.outcome),
		})
	}
	a.broadcastFleet()
	return resumes
}

func (a *App) startShutdownResumes(machineID string, resumes []shutdownResume) {
	var started sync.WaitGroup
	for _, r := range resumes {
		started.Add(1)
		go func() {
			defer started.Done()
			a.resumeShutdownSession(r.sessionID, r.outcome, r.at)
		}()
	}
	if hook := a.shutdownResumesStartedHook; hook != nil && len(resumes) > 0 {
		hook(machineID, started.Wait)
	}
}

// resumeShutdownSession 按名单记录恢复一个会话：与网页「继续」同一入口，再投一条说明。
func (a *App) resumeShutdownSession(sessionID, outcome string, at time.Time) {
	session, ok := a.sessions.Get(sessionID)
	if !ok || session.AutoUpgradeResume == nil {
		return
	}
	record := *session.AutoUpgradeResume
	owner, owned, err := lookupMachineOwner(a.authn, session.MachineID)
	if err != nil || !owned || owner == "" {
		a.finishUpgradeActionResume(sessionID, "failed", "machine_owner_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 30*time.Second)
	defer cancel()
	var releaseSlot func()
	if record.Kind == "member" {
		task, found, err := a.TaskEntity().Get(ctx, session.TaskID)
		if err != nil {
			a.finishUpgradeActionResume(sessionID, "failed", "request_unavailable")
			if !isACPSession(session) || session.TUI {
				_ = a.notifyUpgradeResumeFailed(owner, sessionID, "request_unavailable", time.Time{})
			}
			return
		}
		if !found || task.EndedAt != nil || task.DeletedAt != nil || task.State == actionStateEnded || task.State == actionStateDraft {
			a.finishUpgradeActionResume(sessionID, "failed", "action_ended")
			return
		}
		_, _, attempt, reserved, err := a.reserveMemberSlot(ctx, task, sessionID, session.MachineID, reservationKindResume, sessionDispatch{TaskID: session.TaskID, TaskRole: taskRoleMember}, nil)
		if err != nil {
			code := actionToolErrorCode(err)
			if code == "action_failed" {
				code = "request_unavailable"
			}
			a.finishUpgradeActionResume(sessionID, "failed", code)
			return
		}
		if !reserved {
			a.finishUpgradeActionResume(sessionID, "failed", codeActionConcurrencyFull)
			return
		}
		releaseSlot = func() {
			if err := a.actionGrants.releaseReservation(ctx, sessionID, attempt); err != nil {
				a.log.Warn("升级恢复占位释放失败", zap.String("session", sessionID), zap.Error(err))
			}
		}
	}
	switch code := a.reopenSessionAs(ctx, owner, sessionID, "upgrade-shutdown", ""); code {
	case "", "resuming":
		a.watchUpgradeActionResume(sessionID, at)
		if !isACPSession(session) || session.TUI {
			a.enqueueUpgradeResumeNotice(owner, sessionID, record, outcome)
		}
	case "session_not_ended":
		if releaseSlot != nil {
			releaseSlot()
		}
		// 已经自己接回来了（或用户在网页上先点了继续）：不必再起一次，按成功收口。
		if cur, ok := a.sessions.Get(sessionID); ok && cur.Running {
			a.finishUpgradeActionResume(sessionID, "ok", "")
			if !isACPSession(session) || session.TUI {
				a.enqueueUpgradeResumeNotice(owner, sessionID, record, outcome)
			}
			return
		}
		a.finishUpgradeActionResume(sessionID, "failed", code)
	default:
		if releaseSlot != nil {
			releaseSlot()
		}
		a.finishUpgradeActionResume(sessionID, "failed", code)
	}
}

// enqueueUpgradeResumeNotice 把升级说明与续接一起入队，由会话就绪事件放行。
func (a *App) enqueueUpgradeResumeNotice(owner, sessionID string, record autoUpgradeResume, outcome string) {
	text := upgradeResumeNoticeText(a.agentLocaleOf(sessionID), record, outcome)
	if strings.TrimSpace(text) == "" {
		return
	}
	id := fmt.Sprintf("upgrade-notice:%s:%d", sessionID, record.DecidedAt.UnixMilli())
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 30*time.Second)
	defer cancel()
	if _, err := a.queueSessionDelivery(ctx, owner, sessionID, id, text, "resume", nil, deliveryOpts{}); err != nil {
		a.log.Warn("升级恢复说明未送达", zap.String("session", sessionID), zap.Error(err))
	}
}

// upgradeResumeNoticeText 拼恢复说明：lead + state +（只有主持才有）members。
func upgradeResumeNoticeText(loc agenttext.Locale, record autoUpgradeResume, outcome string) string {
	leadKey := ""
	switch outcome {
	case upgradeOutcomeUpdated:
		leadKey = "upgrade.resumed_notice.lead.updated"
	case upgradeOutcomeRolledBack:
		leadKey = "upgrade.resumed_notice.lead.rolled_back"
	case upgradeOutcomeNotRun:
		leadKey = "upgrade.resumed_notice.lead.not_run"
	default:
		return ""
	}
	at := record.DecidedAt.UTC().Format("2006-01-02 15:04:05")
	parts := []string{agenttext.T(loc, leadKey, agenttext.P{"from": record.From, "to": record.To, "at": at})}
	stateKey := "upgrade.resumed_notice.state." + record.State
	switch record.State {
	case "idle", "interrupted", "waiting":
		parts = append(parts, agenttext.T(loc, stateKey, nil))
	default:
		parts = append(parts, agenttext.T(loc, "upgrade.resumed_notice.state.idle", nil))
	}
	if record.Shells > 0 {
		parts = append(parts, agenttext.T(loc, "upgrade.resumed_notice.shells_stopped", nil))
	}
	if record.Kind != "host" {
		return strings.Join(parts, " ")
	}
	if len(record.Members) == 0 {
		parts = append(parts, agenttext.T(loc, "upgrade.resumed_notice.members.none", nil))
		return strings.Join(parts, " ")
	}
	names := make([]string, 0, len(record.Members))
	for _, m := range record.Members {
		if m.Lane != "" {
			names = append(names, m.Lane+"（"+m.SessionID+"）")
			continue
		}
		names = append(names, m.SessionID)
	}
	parts = append(parts, agenttext.T(loc, "upgrade.resumed_notice.members.some", agenttext.P{"members": strings.Join(names, "、")}))
	return strings.Join(parts, " ")
}

func (a *App) shutdownListSettled(machineID string, attempt *upgradeAttempt) bool {
	for _, row := range a.recordsForAttempt(machineID, attempt) {
		if row.Running && row.SuspendedAt == nil {
			return false
		}
	}
	return true
}

func (a *App) attemptTargetAvailable(machineID string, attempt *upgradeAttempt) bool {
	if a.manualTargetFor(machineID) != attempt.Target || a.rollout.isHalted(attempt.Target) {
		return false
	}
	hello, ok := a.upgradeScheduler.candidate(machineID)
	// A user-confirmed install may retry a version this computer marked as bad; A and S may not.
	return !ok || attempt.Owner == "manual" || !containsStr(hello.FailedVersions, attempt.Target)
}

// upgradeAttemptAbandoned reports whether the replacement connection proves the
// forced attempt is no longer installing: the connection that received Force is
// gone, the computer still runs an older version, and a connection that reports
// install state in every heartbeat reports no install in progress. A reconnect
// that is still installing reports UpgradeInProgress, a missing report is
// treated as unknown, and a replaced binary reports the target version, so none
// is mistaken for an abandoned attempt.
func (a *App) upgradeAttemptAbandoned(machineID string, attempt *upgradeAttempt) bool {
	if attempt == nil || attempt.ForcedAt.IsZero() || attempt.Phase == "reserved" || attempt.Phase == "ending" {
		return false
	}
	conn, online := a.hub.DaemonConn(machineID)
	if !online || conn == nil || !a.hub.isCurrentDaemon(machineID, conn) || conn.admissionGen == attempt.ConnGen {
		return false
	}
	if !conn.upgradeStateInHeartbeatCap || !conn.upgradeHeartbeatSeen.Load() {
		return false
	}
	progress := conn.upgradeProgress.Load()
	if progress == nil || progress.InProgress || progress.RunID != "" {
		return false
	}
	var need bool
	var err error
	if conn.upgradeVersion != "" {
		need, err = release.NeedsUpgrade(release.Baseline(conn.upgradeVersion), conn.upgradeBuildID, attempt.Target)
	} else if machine, ok := a.registry.Get(machineID); ok {
		need, err = machineNeedsUpgrade(&machine, attempt.Target)
	} else {
		return false
	}
	return err == nil && need
}

// recoverUpgradeAttemptLocked reads the persisted list only when no attempt is being prepared.
// runOwner is the machine owner, read before the lock; it is restored on attempts bound to a run.
func (a *App) recoverUpgradeAttemptLocked(m Machine, now time.Time, runOwner string) (*upgradeAttempt, []Session) {
	rows := a.openUpgradeShutdownRecords(m.ID)
	if len(rows) == 0 {
		return nil, nil
	}
	record := rows[0].AutoUpgradeResume
	var group []Session
	for _, row := range rows {
		next := row.AutoUpgradeResume
		if next.AttemptID == record.AttemptID && next.ListKey == record.ListKey {
			group = append(group, row)
		}
	}
	if record.AttemptID != "" && len(group) != record.ListSize {
		return nil, group
	}
	owner := record.Owner
	for _, row := range group {
		r := row.AutoUpgradeResume
		if r.ListSize != record.ListSize || r.RunID != record.RunID {
			return nil, group
		}
		if r.Owner == "manual" {
			// A manual join rewrites the rows' owner after the fact; one rewritten row is enough.
			owner = "manual"
		}
	}
	attempt := &upgradeAttempt{ID: record.AttemptID, Target: record.To, Owner: owner, RunID: record.RunID,
		ReservedAt: record.DecidedAt, Deadline: now, Phase: "shutdown_sent", ListSize: len(group)}
	if attempt.ID == "" {
		attempt.ID, attempt.Legacy, attempt.Owner = uuid.NewString(), true, "auto"
	} else if owner == "manual" || owner == "scheduled" || attempt.RunID != attempt.ID {
		// CR D4: the run this attempt was bound to stays bound after a relay restart.
		attempt.RunOwner = runOwner
		if attempt.RunOwner == "" {
			attempt.RunOwner = "relay"
		}
	}
	if conn, ok := a.hub.DaemonConn(m.ID); ok {
		attempt.ConnGen, attempt.ConnectedAt = conn.admissionGen, m.ConnectedAt
	}
	if hello, ok := a.upgradeScheduler.candidate(m.ID); ok && attempt.RunID != "" && hello.UpgradeRunID == attempt.RunID && hello.UpgradeInProgress {
		attempt.ForcedAt, attempt.Phase = now, "forced"
	}
	a.upgradeScheduler.beginDrainAt(m.ID, attempt.Target, attempt.ReservedAt)
	a.setUpgradeAttemptLocked(m.ID, attempt)
	return attempt, nil
}

// expireIncompleteUpgradeList reports whether every row was expired.
func (a *App) expireIncompleteUpgradeList(rows []Session) bool {
	ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
	defer cancel()
	ok := true
	for _, row := range rows {
		_, err := a.sessions.updateSessionContext(ctx, row.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if next.AutoUpgradeResume != row.AutoUpgradeResume {
				return false
			}
			record := *row.AutoUpgradeResume
			record.Result, record.Code = upgradeResumeExpired, "list_incomplete"
			next.AutoUpgradeResume = &record
			return true
		})
		if err != nil {
			ok = false
			a.log.Warn("incomplete shutdown list expiration failed", zap.String("session", row.ID), zap.Error(err))
		}
	}
	return ok
}

// continueUpgradeShutdown is evaluated by the executor after a wake or a deadline.
func (a *App) continueUpgradeShutdown(m Machine, attempt *upgradeAttempt, now time.Time) string {
	if attempt.Phase == "reserved" || attempt.Phase == "joining" || attempt.Phase == "ending" {
		return ""
	}
	if now.Before(attempt.RosterRetryAt) {
		a.scheduleUpgradeRetry(m.ID, attempt.RosterRetryAt.Sub(now))
		return ""
	}
	if attempt.FinishOutcome != "" {
		attempt.Phase = "ending"
		return attempt.FinishOutcome
	}
	conn, online := a.hub.DaemonConn(m.ID)
	need, err := a.daemonNeedsUpgrade(&m, attempt.Target)
	if online && err == nil && !need {
		if now.Sub(m.ConnectedAt) >= updatepolicy.UpgradeHealthBackstop {
			attempt.Phase = "ending"
			return upgradeOutcomeUpdated
		}
		// CR F2: the new version is already connected, so admission reopens now; the
		// attempt ends as updated at the backstop unless the healthy report comes first.
		a.upgradeScheduler.clearDrain(m.ID)
		a.scheduleUpgradeRetry(m.ID, m.ConnectedAt.Add(updatepolicy.UpgradeHealthBackstop).Sub(now))
		return ""
	}
	if now.Sub(attempt.ReservedAt) > updatepolicy.UpgradeShutdownListTTL ||
		!a.daemonReleaseChecking(attempt.Target) && !a.attemptTargetAvailable(m.ID, attempt) {
		attempt.Phase = "ending"
		return upgradeOutcomeNotRun
	}
	if attempt.Owner == "auto" && attempt.ForcedAt.IsZero() && !a.releaseHooks().RolloutOpen() {
		// CR D2: an automatic attempt that has not sent Force stops when the rollout closes.
		a.noteAttemptWait(m.ID, attempt, wire.UpdateWaitReason{Code: "rollout_closed", Target: attempt.Target}, now)
		attempt.Phase = "ending"
		return upgradeOutcomeNotRun
	}
	if !online || !m.UpgradeBlockersKnown || a.daemonReleaseChecking(attempt.Target) {
		a.noteAttemptWait(m.ID, attempt, wire.UpdateWaitReason{Code: "blockers_unknown", Target: attempt.Target, RunID: attempt.RunID}, now)
		return ""
	}
	if a.upgradeAttemptAbandoned(m.ID, attempt) {
		// The computer came back on the old version with no install in progress:
		// the forced attempt ended (or never started) and must not pin the drain.
		attempt.Phase = "ending"
		attempt.FinishOutcome = upgradeOutcomeNotRun
		attempt.FinishReason = upgradeFinishReasonDeviceIdle
		return upgradeOutcomeNotRun
	}
	for _, blocker := range m.UpgradeBlockers {
		if blocker.JobID != "" {
			a.noteAttemptWait(m.ID, attempt, wire.UpdateWaitReason{Code: "release_job", Target: attempt.Target, RunID: attempt.RunID, JobID: blocker.JobID}, now)
			return ""
		}
	}
	// The first known heartbeat of a new connection continues an attempt whose Force was not
	// sent: target, rollout and bad version were checked above, so it sends at once. A forced
	// attempt is never sent again.
	reconnected := attempt.ConnGen != conn.admissionGen && attempt.ForcedAt.IsZero()
	if reconnected {
		attempt.ConnGen, attempt.ConnectedAt = conn.admissionGen, m.ConnectedAt
	}
	if !attempt.ForcedAt.IsZero() {
		a.noteAttemptWait(m.ID, attempt, wire.UpdateWaitReason{Code: "update_in_progress", Target: attempt.Target, RunID: attempt.RunID}, now)
		return ""
	}
	if !reconnected && !a.shutdownListSettled(m.ID, attempt) && now.Before(attempt.Deadline) {
		return ""
	}
	_, reason := a.sendAttemptForceLocked(m.ID, attempt.ID, "shutdown list")
	a.noteAttemptWait(m.ID, attempt, reason, now)
	return ""
}

func (a *App) finishUpgradeAttempt(machineID string, attempt *upgradeAttempt, outcome string) {
	if outcome == upgradeOutcomeNotRun {
		if attempt.FinishReason == upgradeFinishReasonDeviceIdle {
			a.finishAbandonedUpgradeRun(machineID, attempt)
		} else {
			a.cancelPreparedUpgradeRun(machineID, attempt, "target_changed")
		}
	}
	a.claimShutdownList(machineID, attempt.Target, outcome)
	unlock := a.lockMachineLifecycle(machineID)
	var resumes []shutdownResume
	retryClaim := false
	if a.currentUpgradeAttempt(machineID) == attempt && len(a.recordsForAttempt(machineID, attempt)) == 0 {
		a.setUpgradeAttemptLocked(machineID, nil)
		a.upgradeScheduler.clearShutdown(machineID)
		a.upgradeScheduler.clearDrain(machineID)
		if outcome == upgradeOutcomeNotRun && attempt.FinishReason == upgradeFinishReasonDeviceIdle {
			a.registry.clearUpgradingStatus(machineID)
		}
		if outcome == upgradeOutcomeUpdated {
			s := a.upgradeScheduler
			s.mu.Lock()
			s.stateLocked(machineID).shellsWaited = ""
			s.mu.Unlock()
		}
		resumes = a.releaseShutdownResumesLocked(machineID)
	} else if a.currentUpgradeAttempt(machineID) == attempt {
		attempt.Phase = "shutdown_sent"
		attempt.FinishOutcome = outcome
		attempt.RosterRetryAt = a.sessions.now().Add(a.updatePolicy.Heartbeat)
		retryClaim = true
	}
	unlock()
	// The resumes pass the same drain gate as a user's resume: start them only after this
	// attempt has released the machine.
	a.startShutdownResumes(machineID, resumes)
	if retryClaim {
		a.scheduleUpgradeRetry(machineID, a.updatePolicy.Heartbeat)
		return
	}
	a.wakeUpgrade(machineID)
}

// sweepUpgradeShutdownLists 是兜底：planned 的名单交给执行者推进；relay 在发起恢复前重启时，
// 已经转为 pending 却还没发出的记录由这里在电脑在线时补发。
func (a *App) sweepUpgradeShutdownLists(ctx context.Context, now time.Time) {
	machines := map[string]bool{}
	waiting := map[string]bool{}
	for _, s := range a.sessions.List() {
		if ctx.Err() != nil {
			return
		}
		if s.AutoUpgradeResume == nil {
			continue
		}
		switch {
		case s.AutoUpgradeResume.Result == upgradeResumeExcluded:
			a.settleUpgradeExclusion(s.ID, now, "")
		case s.AutoUpgradeResume.Result == upgradeResumePlanned:
			if s.AutoUpgradeResume.ListKey != "" {
				machines[s.MachineID] = true
			}
		case s.AutoUpgradeResume.awaitingDispatch():
			waiting[s.MachineID] = true
		}
	}
	for machineID := range machines {
		a.wakeUpgrade(machineID)
	}
	for machineID := range waiting {
		if ctx.Err() != nil {
			return
		}
		if machines[machineID] {
			continue
		}
		if machine, ok := a.registry.Get(machineID); !ok || !machine.Online {
			continue
		}
		unlock := a.lockMachineLifecycle(machineID)
		resumes := a.releaseShutdownResumesLocked(machineID)
		unlock()
		a.startShutdownResumes(machineID, resumes)
	}
}

// Healthy reports carry the immutable RC build ID even for promoted stable targets.
func (a *App) resumeShutdownListForReported(machineID, reported string) {
	targets := map[string]bool{}
	for _, s := range a.sessions.ListByMachine(machineID) {
		rec := s.AutoUpgradeResume
		if rec == nil {
			continue
		}
		if (rec.Result == upgradeResumePlanned && rec.ListKey != "" || rec.awaitingDispatch()) &&
			!targets[rec.To] && release.IsAtTarget(release.Baseline(reported), reported, rec.To) {
			targets[rec.To] = true
			a.resumeFromShutdownList(machineID, rec.To, upgradeOutcomeUpdated)
		}
		if rec.Result == upgradeResumeExcluded {
			a.settleUpgradeExclusion(s.ID, time.Now().UTC(), reported)
		}
	}
}
