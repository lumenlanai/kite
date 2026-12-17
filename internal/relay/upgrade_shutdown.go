package relay

import (
	"context"
	"fmt"
	"strings"
	"time"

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
	// upgradeShutdownSettle 是「版本已对、但这次更新没有进行 / 回滚了」时要求连接稳住的时长。
	upgradeShutdownSettle = 60 * time.Second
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

// beginUpgradeShutdown 是「决定执行升级」的唯一入口。调用方必须持这台电脑的 lifecycle 锁。
//
// I1：名单先于关停帧，一机一目标一份。已有同目标未结名单时不改写，只补做缺的那一步
// （补发关停帧、补下发 Force）。默认由本入口负责 Force；手动确认传 callerSendsForce，
// 由调用方在持久保存关联回执后下发唯一一帧。返回 true 表示关停名单已建立。
func (a *App) beginUpgradeShutdown(machineID, to, actor string, callerSendsForce ...bool) bool {
	// Confirmed manual updates persist their run and send its correlated frame.
	// Automatic callers keep the existing shutdown-owned Force dispatch.
	forceByCaller := len(callerSendsForce) > 0 && callerSendsForce[0]
	if machineID == "" || to == "" || a.sessions == nil {
		return false
	}
	if existing := a.openUpgradeShutdownRecords(machineID); len(existing) > 0 {
		listKey := upgradeShutdownListKey(machineID, to)
		for _, s := range existing {
			if s.AutoUpgradeResume.ListKey != listKey {
				// 另一个目标还在进行：不并发开第二份名单。
				return false
			}
		}
		// 新目标已决定升级：关住新会话与新消息入口（已经关过就再调一次，幂等）。
		a.upgradeScheduler.beginDrain(machineID, to)
		a.sendUpgradeShutdownFrames(machineID, existing)
		a.armUpgradeShutdownDeadline(machineID, to)
		if !forceByCaller {
			a.dispatchShutdownForceIfSettledLocked(machineID, to)
		}
		return true
	}

	now := time.Now().UTC()
	listKey := upgradeShutdownListKey(machineID, to)
	hello, hasHello := a.upgradeScheduler.candidate(machineID)
	from := ""
	if hasHello {
		from = daemonBuildID(hello)
	} else if machine, ok := a.registry.Get(machineID); ok {
		from = machine.DaemonBuildRef
		if from == "" {
			from = machine.DaemonVersion
		}
	}

	running := a.sessions.RunningByMachine(machineID)
	type shutdownRow struct {
		id, kind, reason, state, taskID string
	}
	rows := make([]shutdownRow, 0, len(running))
	members := map[string][]upgradeMember{}
	for _, id := range running {
		s, ok := a.sessions.Get(id)
		if !ok {
			continue
		}
		kind, reason := a.shutdownKindOf(s)
		if kind == "" {
			if reason == upgradeCannotContinue {
				if err := a.trackUpgradeExclusion(s.ID, to, now); err != nil {
					a.log.Warn("升级未入名单记录保存失败", zap.String("session", s.ID), zap.Error(err))
					return false
				}
			}
			continue
		}
		rows = append(rows, shutdownRow{id: id, kind: kind, reason: reason, state: shutdownStateOf(s), taskID: s.TaskID})
		if kind == "member" {
			members[s.TaskID] = append(members[s.TaskID], upgradeMember{SessionID: id, Lane: s.TaskLane})
		}
	}

	if len(rows) == 0 {
		// 无对话时由退避防止重复下发，过窗的旧 Force 标记作废。
		a.upgradeScheduler.markShutdown(machineID, to, time.Now().UTC())
		if !forceByCaller && a.upgradeBackoff.ready(machineID, to, time.Now()) {
			a.upgradeScheduler.clearShutdownForced(machineID)
		}
		if !forceByCaller && a.upgradeScheduler.markShutdownForced(machineID, to) {
			if !a.sendUpgradeForceLocked(machineID, to, "no sessions") {
				a.upgradeScheduler.clearShutdownForced(machineID)
			}
		}
		a.audit.Log(AuditEntry{
			Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: actor,
			Detail: fmt.Sprintf("shutdown list %s: 0 sessions", listKey),
		})
		return true
	}

	written := 0
	for _, row := range rows {
		record := &autoUpgradeResume{
			At: now, Result: upgradeResumePlanned, Code: row.reason,
			ListKey: listKey, From: from, To: to, DecidedAt: now,
			Kind: row.kind, State: row.state,
		}
		if row.kind == "host" {
			record.Members = members[row.taskID]
		}
		changed, err := a.sessions.updateSession(row.id, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if next.AutoUpgradeResume != nil {
				switch next.AutoUpgradeResume.Result {
				case upgradeResumePlanned, upgradeResumePending:
					return false // 已有未结记录：不改写
				}
			}
			next.AutoUpgradeResume = record
			return true
		})
		if err != nil {
			a.log.Warn("升级关停名单写入失败", zap.String("session", row.id), zap.Error(err))
			continue
		}
		if changed {
			written++
		}
	}
	if written == 0 {
		return false
	}
	a.upgradeScheduler.beginDrain(machineID, to)
	a.sendUpgradeShutdownFrames(machineID, a.openUpgradeShutdownRecords(machineID))
	a.armUpgradeShutdownDeadline(machineID, to)
	a.audit.Log(AuditEntry{
		Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: actor,
		Detail: fmt.Sprintf("shutdown list %s: %d sessions, %d members, from=%s to=%s", listKey, written, countUpgradeMembers(members), from, to),
	})
	a.broadcastFleet()
	return true
}

func countUpgradeMembers(m map[string][]upgradeMember) int {
	n := 0
	for _, v := range m {
		n += len(v)
	}
	return n
}

// sendUpgradeShutdownFrames 给名单里仍在跑的会话补发关停帧。旧 daemon 没有这个能力，一个都不发；
// 它由调用方直接下发 Force，靠自己的 CloseAllForUpgrade 关会话。
func (a *App) sendUpgradeShutdownFrames(machineID string, records []Session) {
	hello, ok := a.upgradeScheduler.candidate(machineID)
	if !ok || !wire.HasCap(hello.Caps, wire.CapSessionUpgradeShutdown) {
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
	records := a.openUpgradeShutdownRecords(machineID)
	if len(records) == 0 {
		return
	}
	hello, ok := a.upgradeScheduler.candidate(machineID)
	if !ok || !wire.HasCap(hello.Caps, wire.CapSessionUpgradeShutdown) {
		return
	}
	if a.upgradeScheduler.shutdownForced(machineID) {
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

// armUpgradeShutdownDeadline 记下关停截止点；同一目标只布一次。relay 重启后内存清空，由兜底扫描重新接手。
func (a *App) armUpgradeShutdownDeadline(machineID, to string) {
	delay := a.upgradeShutdownForceDelay
	if !a.upgradeScheduler.markShutdown(machineID, to, time.Now().UTC().Add(delay)) {
		return
	}
	// poll-ok: 一次性截止点，到点由它自己下发 Force；兜底扫描另有一条独立路径。
	time.AfterFunc(delay, func() { a.dispatchShutdownForce(machineID, to) })
}

// dispatchShutdownForceIfSettledLocked：名单里的会话都结束了，不必等到截止点，立刻下发 Force。
func (a *App) dispatchShutdownForceIfSettledLocked(machineID, to string) {
	records := a.openUpgradeShutdownRecords(machineID)
	if len(records) == 0 {
		return
	}
	for _, s := range records {
		if s.Running && s.SuspendedAt == nil {
			return
		}
	}
	a.dispatchShutdownForceLocked(machineID, to)
}

// dispatchShutdownForce 在下发前取 lifecycle 锁（定时器 / 兜底扫描调用）。
func (a *App) dispatchShutdownForce(machineID, to string) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	a.dispatchShutdownForceLocked(machineID, to)
}

func (a *App) dispatchShutdownForceLocked(machineID, to string) {
	listKey := upgradeShutdownListKey(machineID, to)
	found := false
	for _, s := range a.openUpgradeShutdownRecords(machineID) {
		if s.AutoUpgradeResume.ListKey == listKey {
			found = true
			break
		}
	}
	if !found {
		return
	}
	if !a.upgradeScheduler.markShutdownForced(machineID, to) {
		return // 这一份已经发过 Force
	}
	if !a.sendUpgradeForceLocked(machineID, to, "shutdown list") {
		a.upgradeScheduler.clearShutdownForced(machineID)
	}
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

// enqueueMachineUpgradeLocked sends the original command, preserving run identity and mode.
func (a *App) enqueueMachineUpgradeLocked(machineID string, frame wire.Frame, target string, conn *wsConn, now time.Time) bool {
	if conn == nil || !a.hub.isCurrentDaemon(machineID, conn) {
		return false
	}
	if _, err := a.hub.sendToDaemonCheckedGen(machineID, frame, conn.admissionGen); err != nil {
		return false
	}
	a.upgradeBackoff.mark(machineID, target, now)
	a.noteUpdateWait(machineID, "auto", nil)
	a.noteUpdateWait(machineID, "scheduled", nil)
	return true
}

// sendUpgradeForceLocked 下发自动关停名单的升级帧。调用方持 lifecycle 锁。
func (a *App) sendUpgradeForceLocked(machineID, to, detail string) bool {
	hello, ok := a.upgradeScheduler.candidate(machineID)
	if !ok || !wire.HasCap(hello.Caps, wire.CapAutoUpdate) {
		return false
	}
	conn, _ := a.hub.DaemonConn(machineID)
	now := a.sessions.now()
	if reason, source := a.upgradeSendWaitReason(machineID, to, now, false); reason.Code != "" {
		a.noteUpdateWait(machineID, "auto", []wire.UpdateWaitReason{reason})
		a.logUpgradeBlocked(machineID, reason, source)
		return false
	}
	frame, err := wire.NewFrame(wire.TypeDaemonUpgrade, wire.DaemonUpgrade{
		TargetVersion: to,
		NoDelta:       !a.cfg.UpdateDelta,
		Force:         true,
		ExpiresAt:     now.UTC().Add(updatepolicy.InstallTimeout).Format(time.RFC3339Nano),
	})
	if err != nil {
		return false
	}
	frame.MachineID = machineID
	if !a.enqueueMachineUpgradeLocked(machineID, frame, to, conn, now) {
		return false
	}
	// A machine without sessions gets Force without a shutdown list. The drain
	// record still starts here so the install timeout can cancel and count it.
	a.upgradeScheduler.beginDrainAt(machineID, to, now)
	a.registry.SetUpgradeStatus(machineID, "upgrading", "")
	a.audit.Log(AuditEntry{
		Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "relay",
		Detail: fmt.Sprintf("force upgrade to %s (%s)", to, detail),
	})
	a.log.Info("升级关停：下发强制升级", zap.String("machine", machineID), zap.String("target", to), zap.String("detail", detail))
	return true
}

// continueUpgradeShutdown lets a replacement connection continue an open shutdown
// list. It runs on the connection's first heartbeat with known blockers.
func (a *App) continueUpgradeShutdown(machineID string, hello wire.Hello, conn *wsConn) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	if !a.hub.isCurrentDaemon(machineID, conn) {
		return
	}
	if m, ok := a.registry.Get(machineID); !ok || !m.UpgradeBlockersKnown {
		return
	}
	records := a.openUpgradeShutdownRecords(machineID)
	if len(records) == 0 {
		return
	}
	to := records[0].AutoUpgradeResume.To
	if to == "" || a.manualTargetFor(machineID) != to || containsStr(hello.FailedVersions, to) {
		return
	}
	if a.sendUpgradeForceLocked(machineID, to, "daemon restarted mid-update; shutdown continued") {
		a.upgradeScheduler.markShutdownForced(machineID, to)
	}
}

// resumeFromShutdownList 是恢复的唯一入口：逐条 planned → pending（I3、I8），再起会话并登记确认上限。
// 版本对不上时只留一条审计，不恢复。
func (a *App) resumeFromShutdownList(machineID, version, outcome string) {
	if machineID == "" || version == "" {
		return
	}
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	a.resumeFromShutdownListLocked(machineID, version, outcome)
}

func (a *App) resumeFromShutdownListLocked(machineID, version, outcome string) {
	listKey := upgradeShutdownListKey(machineID, version)
	matched := false
	for _, s := range a.sessions.ListByMachine(machineID) {
		rec := s.AutoUpgradeResume
		if rec == nil || rec.ListKey != listKey {
			continue
		}
		if rec.awaitingDispatch() {
			matched = true
		}
		if rec.Result != upgradeResumePlanned {
			continue
		}
		matched = true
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
	if !matched || a.hasOpenUpgradeShutdown(machineID) {
		return
	}
	a.upgradeScheduler.clearShutdown(machineID)
	a.upgradeScheduler.clearDrain(machineID)
	started := 0
	for _, s := range a.sessions.ListByMachine(machineID) {
		if !s.AutoUpgradeResume.awaitingDispatch() {
			continue
		}
		// I8: start the confirmation window when recovery is dispatched.
		at := time.Now().UTC()
		changed, err := a.sessions.updateSession(s.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if !next.AutoUpgradeResume.awaitingDispatch() {
				return false
			}
			attempt := *next.AutoUpgradeResume
			attempt.At = at
			next.AutoUpgradeResume = &attempt
			return true
		})
		if err != nil {
			a.log.Warn("升级恢复发起记录保存失败", zap.String("session", s.ID), zap.Error(err))
		}
		if changed {
			started++
			go a.resumeShutdownSession(s.ID, s.AutoUpgradeResume.Outcome, at)
		}
	}
	if started == 0 {
		return
	}
	a.audit.Log(AuditEntry{
		Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "relay",
		Detail: fmt.Sprintf("resume from shutdown list %s: %d sessions outcome=%s", listKey, started, outcome),
	})
	a.broadcastFleet()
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

// sweepUpgradeShutdownLists 是兜底：healthy 丢了、relay 在恢复前重启、daemon 中途重启、版本回滚或目标被撤，
// 都由它把名单从 planned 推出去。挂在控制作业 sb.machine.upgrade_shutdown 上，随 relay 启动；
// relay 重启后的第一次执行就是「重扫名单」。
func (a *App) sweepUpgradeShutdownLists(ctx context.Context, now time.Time) {
	grouped := map[string][]Session{}
	waiting := map[string]Session{}
	for _, s := range a.sessions.List() {
		if ctx.Err() != nil {
			return
		}
		if s.AutoUpgradeResume != nil && s.AutoUpgradeResume.Result == upgradeResumeExcluded {
			a.settleUpgradeExclusion(s.ID, now, "")
			continue
		}
		if s.AutoUpgradeResume.awaitingDispatch() {
			waiting[s.AutoUpgradeResume.ListKey] = s
			continue
		}
		if s.AutoUpgradeResume == nil || s.AutoUpgradeResume.Result != upgradeResumePlanned || s.AutoUpgradeResume.ListKey == "" {
			continue
		}
		grouped[s.AutoUpgradeResume.ListKey] = append(grouped[s.AutoUpgradeResume.ListKey], s)
	}
	for listKey, group := range grouped {
		if err := ctx.Err(); err != nil {
			return
		}
		machineID, to, ok := strings.Cut(listKey, ":")
		if !ok || machineID == "" || to == "" {
			continue
		}
		decidedAt := group[0].AutoUpgradeResume.DecidedAt
		if !decidedAt.IsZero() && now.Sub(decidedAt) > updatepolicy.UpgradeShutdownListTTL {
			for _, s := range group {
				_, _ = a.sessions.updateSession(s.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
					if next.AutoUpgradeResume == nil || next.AutoUpgradeResume.Result != upgradeResumePlanned || next.AutoUpgradeResume.ListKey != listKey {
						return false
					}
					attempt := *next.AutoUpgradeResume
					attempt.Result = upgradeResumeExpired
					next.AutoUpgradeResume = &attempt
					return true
				})
			}
			a.log.Warn("升级关停名单已过期，不再恢复", zap.String("machine", machineID), zap.String("target", to))
			continue
		}
		machine, ok := a.registry.Get(machineID)
		if !ok || !machine.Online {
			continue // 电脑不在线：等它上线后按 hello 继续
		}
		hello, hasHello := a.upgradeScheduler.candidate(machineID)
		if !hasHello {
			continue
		}
		stableFor := now.Sub(machine.ConnectedAt)
		if release.IsAtTarget(release.Baseline(hello.Version), daemonBuildID(hello), to) {
			if stableFor >= updatepolicy.UpgradeHealthBackstop {
				a.resumeFromShutdownList(machineID, to, upgradeOutcomeUpdated)
			}
			continue
		}
		if containsStr(hello.FailedVersions, to) {
			if stableFor >= upgradeShutdownSettle {
				a.resumeFromShutdownList(machineID, to, upgradeOutcomeRolledBack)
			}
			continue
		}
		if a.daemonReleaseChecking(to) {
			continue
		}
		current := a.manualTargetFor(machineID)
		if current != "" && current != to {
			unlock := a.lockMachineLifecycle(machineID)
			if conn, online := a.hub.DaemonConn(machineID); online {
				// A nil marker is a legacy install that a terminal report already ended.
				progress := conn.upgradeProgress.Load()
				if progress == nil || !progress.InProgress || progress.Target != "" && progress.Target != to {
					a.resumeFromShutdownListLocked(machineID, to, upgradeOutcomeNotRun)
				}
			}
			unlock()
			continue
		}
		need := false
		if current != "" {
			var err error
			need, err = release.NeedsUpgrade(release.Baseline(hello.Version), daemonBuildID(hello), current)
			if err != nil {
				continue
			}
		}
		if need {
			if !a.upgradeScheduler.shutdownForced(machineID) {
				a.dispatchShutdownForce(machineID, to)
			}
			continue
		}
		if stableFor >= upgradeShutdownSettle {
			a.resumeFromShutdownList(machineID, to, upgradeOutcomeNotRun)
		}
	}
	for listKey, s := range waiting {
		if ctx.Err() != nil {
			return
		}
		if len(grouped[listKey]) != 0 {
			continue
		}
		if machine, ok := a.registry.Get(s.MachineID); ok && machine.Online {
			a.resumeFromShutdownList(s.MachineID, s.AutoUpgradeResume.To, s.AutoUpgradeResume.Outcome)
		}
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
