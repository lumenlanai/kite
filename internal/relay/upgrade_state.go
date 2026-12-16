package relay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/updatepolicy"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

var fleetUpdatePolicy updatepolicy.Timing

func init() {
	var err error
	fleetUpdatePolicy, err = updatepolicy.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kite-relay: invalid fleet update policy:", err)
		os.Exit(1)
	}
	if fleetUpdatePolicy.AutoWhenIdleResumable {
		_, _ = fmt.Fprintln(os.Stderr, "kite-relay: auto-when-idle-resumable is reserved and not implemented")
	}
	if !automaticUpgradeDrained(0, 0) || automaticUpgradeDrained(1, 0) || automaticUpgradeDrained(0, 1) {
		fmt.Fprintln(os.Stderr, "kite-relay: invalid fleet update policy: invariant 6 automatic drain")
		os.Exit(1)
	}
	upgradeWaitingNoticeAfter = fleetUpdatePolicy.BusyNotice
	upgradeWaitingRenotifyAfter = fleetUpdatePolicy.Renotify
}

// machineWaiting：这台电脑有没有「在等更新的对话」，等待时钟（since）和提醒都据此起算。
// 保持 PH 之前的口径——只要有活着的对话（含此刻空闲的）、或有在途的启动 / 已放行的写入，就在等；
// 契约 E9 只规定排空闸只等 preparing 与 turn_running（升级专用查询 UpgradeBlockingByMachine 管那一件事），
// 没有改等待时钟，所以这里不能收窄成「只数挡排空的会话」：那样空闲对话和终端会话都不再起算，「空闲时安装」提醒就不会发。
func (a *App) machineWaiting(m Machine, target string) bool {
	return target != "" && m.Online && (len(a.sessions.RunningByMachine(m.ID)) > 0 || a.upgradeScheduler.pendingStarts(m.ID) > 0 || a.upgradeScheduler.pendingPhaseDeliveries(m.ID) > 0)
}

// updateWaitingState derives the waiting state from all running sessions and
// pending starts. The observation is conservative until a daemon has reported
// activity. Idle is reached only after a continuous quiet interval.
type machineUpdateActivity struct {
	ids                    []string
	reasons                []wire.UpdateWaitReason
	pending, idle, working int
	busy, known            bool
}

// machineActivity derives B once from running sessions and in-flight starts.
// Release jobs remain a busy guard but are not counted as conversations.
func (a *App) machineActivity(ctx context.Context, m Machine) machineUpdateActivity {
	v := machineUpdateActivity{ids: a.sessions.RunningByMachine(m.ID), pending: a.upgradeScheduler.pendingStarts(m.ID), known: true}
	active := map[string]bool{}
	// An admitted write must finish before closing admission, but it is not an
	// additional conversation in the user-visible waiting count.
	phaseDeliveries := a.upgradeScheduler.pendingPhaseDeliveries(m.ID)
	v.busy = v.pending > 0 || phaseDeliveries > 0
	if v.pending > 0 {
		v.reasons = append(v.reasons, wire.UpdateWaitReason{Code: "starting", Count: v.pending})
	}
	if phaseDeliveries > 0 {
		v.reasons = append(v.reasons, wire.UpdateWaitReason{Code: "phase_delivery", Count: phaseDeliveries})
	}
	for _, blocker := range m.UpgradeBlockers {
		if blocker.JobID != "" {
			v.busy = true
			v.reasons = append(v.reasons, wire.UpdateWaitReason{Code: "release_job", JobID: blocker.JobID})
		} else if blocker.SessionID != "" {
			if _, known := a.sessions.Get(blocker.SessionID); !known {
				v.busy = true // Do not discard an unaccounted-for daemon process.
				v.reasons = append(v.reasons, wire.UpdateWaitReason{Code: "unknown_session", SessionID: blocker.SessionID})
			}
		}
	}
	for _, id := range v.ids {
		session, ok := a.sessions.Get(id)
		if !ok {
			v.known = false
			continue
		}
		reason, known := "", true
		if session.Phase == "" {
			reason, known = a.updateSessionActivity(ctx, session, m.UpgradeBlockers)
		} else if session.Phase.BlocksDrain() {
			reason = "turn"
		} else if session.Kind == wire.SessionKindShell || upgradeShellBlocked(m.UpgradeBlockers, id) {
			reason = "shell"
		} else if slices.ContainsFunc(m.UpgradeBlockers, func(blocker wire.UpgradeBlocker) bool {
			return blocker.SessionID == id && blocker.Reason == wire.UpgradeBlockerAwaitingInput
		}) {
			reason = "awaiting_input"
		}
		if hold := a.upgradeHoldReason(session, time.Now()); hold != "" {
			reason = hold
		}
		if !known {
			v.known = false
		}
		if reason != "" {
			v.busy = true
			active[id] = true
			wait := wire.UpdateWaitReason{Code: reason, SessionID: id}
			switch reason {
			case "shells":
				wait.Code, wait.Count = "background_shells", session.BackgroundShells
				if session.PhaseAt > 0 {
					wait.Since = time.UnixMilli(session.PhaseAt).UTC()
				}
			case "composing":
				wait.NextAt = a.draftActivity.expiry(id, a.sessions.now())
			}
			v.reasons = append(v.reasons, wait)
		}
	}
	for _, id := range v.ids {
		if active[id] {
			v.working++
		} else {
			v.idle++
		}
	}
	v.working += v.pending
	return v
}

// upgradeShellBlocked：daemon 是否把这个会话报成终端（shell）阻塞。
func upgradeShellBlocked(blockers []wire.UpgradeBlocker, sessionID string) bool {
	for _, b := range blockers {
		if b.SessionID == sessionID && b.Reason == wire.UpgradeBlockerShell {
			return true
		}
	}
	return false
}

func (a *App) snapshotWorkingSessions(m Machine) int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	activity := a.machineActivity(ctx, m)
	if !activity.known {
		return m.UpgradeWaitingSessions
	}
	return activity.working
}

// updateWaitingState evaluates the machine's activity and keeps its waiting row.
// reasons are the machine's wait reasons as recorded together with this
// activity evaluation, so a view never pairs this state with another
// evaluation's reasons. admit is the caller's generation check, run under each
// lock before that lock's writes; a stale caller gets errUpgradeObserveStale.
func (a *App) updateWaitingState(ctx context.Context, m Machine, now time.Time, admit ...func() bool) (state string, since time.Time, idle, working int, reasons []wire.UpdateWaitReason, err error) {
	activity := a.machineActivity(ctx, m)
	reasons, admitted := a.noteUpdateWait(m.ID, "activity", activity.reasons, admit...)
	if !admitted {
		return "", time.Time{}, 0, 0, nil, errUpgradeObserveStale
	}
	ids, pending, busy, known := activity.ids, activity.pending, activity.busy, activity.known
	idle, working = activity.idle, activity.working

	u := &a.upgradeWaiting
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, current := range admit {
		if !current() {
			return "", time.Time{}, 0, 0, nil, errUpgradeObserveStale
		}
	}
	rec, exists := u.rows[m.ID]
	if !exists {
		if !m.Online || !m.UpgradeBlockersKnown || !known {
			return "unavailable", time.Time{}, idle, working, reasons, nil
		}
		if busy && !a.upgradeScheduler.isDraining(m.ID) {
			return "busy", time.Time{}, idle, working, reasons, nil
		}
		return "", time.Time{}, idle, working, reasons, nil
	}
	switch {
	case !m.Online || !m.UpgradeBlockersKnown || !known:
		state = "unavailable"
		rec.IdleSince = time.Time{}
	case a.upgradeScheduler.isDraining(m.ID):
		state = "installing"
		rec.IdleSince = time.Time{}
	case rec.ScheduleRunID != "" && now.Before(rec.ScheduledUntil):
		state = "scheduled"
		if busy {
			rec.IdleSince = time.Time{}
		} else if rec.IdleSince.IsZero() || now.Before(rec.IdleSince) {
			rec.IdleSince = now
		}
	case busy:
		state = "busy"
		rec.IdleSince = time.Time{}
	case len(ids) == 0 && pending == 0:
		state = "ready"
		rec.IdleSince = time.Time{}
	default:
		if rec.IdleSince.IsZero() || now.Before(rec.IdleSince) {
			rec.IdleSince = now
		}
		if now.Sub(rec.IdleSince) >= fleetUpdatePolicy.Stability {
			state = "idle"
		} else {
			state = "busy"
		}
	}
	if state != rec.State {
		rec.State, rec.StateSince = state, now.UTC()
		if u.db != nil {
			if _, err := u.db.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET state=?, state_since=?, updated_at=? WHERE machine_id=?`, state, rec.StateSince, now.UTC(), m.ID); err != nil {
				return "", time.Time{}, idle, working, reasons, err
			}
		}
	}
	u.rows[m.ID] = rec
	return rec.State, rec.StateSince, idle, working, reasons, nil
}

// updateSessionActivity returns false for unknown turn state so a database
// failure cannot be interpreted as an idle machine.
func (a *App) updateSessionActivity(_ context.Context, s Session, blockers []wire.UpgradeBlocker) (string, bool) {
	for _, b := range blockers {
		if b.SessionID != s.ID {
			continue
		}
		switch b.Reason {
		case wire.UpgradeBlockerShell:
			return "shell", true
		case wire.UpgradeBlockerAwaitingInput:
			return "awaiting_input", true
		case wire.UpgradeBlockerActive:
			return "recent_io", true
		default:
			return "recent_io", true
		}
	}
	if _, waiting := a.currentSessionQuestions(s.ID); waiting || s.Blocked {
		return "awaiting_input", true
	}
	// 这一轮在不在跑只看会话阶段（与排队条、送达闸同一个判据）；阶段在内存里，不会读不出来。
	if turnStartBlockedReason(s, false) == turnStartBlockedRunning {
		return "turn", true
	}
	return "", true
}

// populateMachineUpdateView is shared by the fleet and machine notices.
//
// The reasons come from one read: the activity evaluation returns them with its
// state, so the view never pairs that state with another evaluation's reasons.
// Paths that end before evaluating activity read the reasons once. admit is the
// caller's generation check; stale=true means the caller was replaced before
// its writes, which were then skipped.
func (a *App) populateMachineUpdateView(m *Machine, now time.Time, admit ...func() bool) (stale bool) {
	if m == nil {
		return
	}
	var noted []wire.UpdateWaitReason
	recorded := false
	defer func() {
		if stale {
			return
		}
		if !recorded {
			noted = a.upgradeWaiting.updateWaitReasons(m.ID)
		}
		m.UpdateWaitingFor = noted
	}()
	m.UpdateWaitingFor = nil
	m.UpdateNotifiedTarget, m.UpdateNotifiedAt, m.UpdateFailures = "", time.Time{}, 0
	m.UpgradeWaitingSessions = 0
	m.UpdateState, m.UpdateUnavailable = "", ""
	m.UpdateHeld = false
	m.UpdateWindowUntil = nil
	m.UpdateStateSince, m.UpdateWaitingSince, m.UpdateIdleSessions, m.UpdateScheduledUntil, m.UpdateLastRun = nil, nil, nil, nil, nil
	a.upgradeWaiting.mu.Lock()
	if last, ok := a.upgradeWaiting.lastRuns[m.ID]; ok && now.Sub(last.FinishedAt) <= 24*time.Hour && !now.Before(last.FinishedAt) {
		v := last
		m.UpdateLastRun = &v
	}
	if rec, ok := a.upgradeWaiting.rows[m.ID]; ok {
		m.UpdateNotifiedTarget, m.UpdateNotifiedAt = rec.NotifiedTarget, rec.NotifiedAt
		if !rec.Since.IsZero() {
			t := rec.Since
			m.UpdateWaitingSince = &t
		}
	}
	a.upgradeWaiting.mu.Unlock()
	if !a.releaseHooks().RolloutOpen() {
		m.UpdateWaitingSince = nil
	}
	if m.BelowMin != nil {
		noted, recorded = []wire.UpdateWaitReason{*m.BelowMin}, true
		return
	}
	target := a.manualTargetFor(m.ID)
	if target == "" {
		return
	}
	need, err := machineNeedsUpgrade(m, target)
	if err != nil || !need {
		return
	}
	m.UpdateFailures = a.upgradeScheduler.updateFailureCount(m.ID, target)
	m.UpdateHeld = !a.releaseHooks().RolloutOpen()
	if a.rollout.isHalted(target) {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "paused"
		return
	}
	hello, knownHello := a.upgradeScheduler.candidate(m.ID)
	if knownHello && containsStr(hello.FailedVersions, target) {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "bad_version"
		return
	}
	if knownHello && !wire.HasCap(hello.Caps, wire.CapAutoUpdate) {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "connector_too_old"
		return
	}
	if !m.Online {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "offline"
		return
	}
	if !m.UpgradeBlockersKnown {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "activity_unknown"
		return
	}
	if a.hasActiveUpgradeSchedule(m.ID, now) && !supportsUpgradeCancel(*m) {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "connector_too_old"
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	state, since, idle, working, reasons, err := a.updateWaitingState(ctx, *m, now, admit...)
	if errors.Is(err, errUpgradeObserveStale) {
		stale = true
		return
	}
	noted, recorded = reasons, true
	if err != nil {
		m.UpdateState, m.UpdateUnavailable = "unavailable", "activity_unknown"
		return
	}
	if state == "" {
		if a.upgradeScheduler.isDraining(m.ID) {
			state = "installing"
		} else if len(a.sessions.UpgradeBlockingByMachine(m.ID)) == 0 && a.upgradeScheduler.pendingStarts(m.ID) == 0 && a.upgradeScheduler.pendingPhaseDeliveries(m.ID) == 0 {
			state = "ready"
		} else {
			state = "busy"
		}
	}
	if (state == "ready" || state == "idle" || state == "busy") && !m.UpdateHeld {
		if window := a.upgradeScheduler.activeUpdateWindow(m.ID); window.id != "" && window.target == target {
			m.UpdateWindowUntil = &window.until
			if state != "busy" {
				state = "window"
			}
		}
	}
	m.UpdateState = state
	if state == "unavailable" {
		m.UpdateUnavailable = "activity_unknown"
	}
	if !since.IsZero() {
		t := since
		m.UpdateStateSince = &t
	}
	if state != "unavailable" {
		m.UpdateIdleSessions = &idle
		m.UpgradeWaitingSessions = working
	}
	a.upgradeWaiting.mu.Lock()
	if rec, ok := a.upgradeWaiting.rows[m.ID]; ok {
		if a.releaseHooks().RolloutOpen() && !rec.Since.IsZero() {
			t := rec.Since
			m.UpdateWaitingSince = &t
		}
		if state == "scheduled" && !rec.ScheduledUntil.IsZero() {
			t := rec.ScheduledUntil
			m.UpdateScheduledUntil = &t
		}
	}
	a.upgradeWaiting.mu.Unlock()
	return false
}

func (a *App) hasActiveUpgradeSchedule(machineID string, now time.Time) bool {
	a.upgradeWaiting.mu.Lock()
	defer a.upgradeWaiting.mu.Unlock()
	rec, ok := a.upgradeWaiting.rows[machineID]
	return ok && rec.ScheduleRunID != "" && now.Before(rec.ScheduledUntil)
}

// Cancel was introduced in ; older daemons silently ignore it.
func supportsUpgradeCancel(m Machine) bool {
	version := m.DaemonBuildRef
	if version == "" {
		version = m.DaemonVersion
	}
	cmp, err := release.Compare(version, "v0.4.3")
	return err == nil && cmp >= 0
}

// scheduledUpdateReady is called under the machine lifecycle lock by R2.
// It never authorizes work when activity or pending starts are unknown.
func (a *App) scheduledUpdateReady(ctx context.Context, m Machine, now time.Time) bool {
	var reasons []wire.UpdateWaitReason
	defer func() { a.noteUpdateWait(m.ID, "scheduled", reasons) }()
	if !m.Online || !m.UpgradeBlockersKnown || !supportsUpgradeCancel(m) {
		return false
	}
	activity := a.machineActivity(ctx, m)
	for _, reason := range activity.reasons {
		switch reason.Code {
		case "starting", "phase_delivery", "unknown_session":
			reasons = append(reasons, reason)
		}
	}
	if len(reasons) != 0 || len(a.sessions.RunningByMachine(m.ID)) != 0 {
		return false
	}
	target := a.manualPendingTargetFor(&m)
	hello, ok := a.upgradeScheduler.candidate(m.ID)
	if target == "" || !ok || !wire.HasCap(hello.Caps, wire.CapAutoUpdate) || containsStr(hello.FailedVersions, target) {
		return false
	}
	state, _, _, _, _, err := a.updateWaitingState(ctx, m, now)
	if err != nil || state != "scheduled" {
		return false
	}
	a.upgradeWaiting.mu.Lock()
	rec, ok := a.upgradeWaiting.rows[m.ID]
	a.upgradeWaiting.mu.Unlock()
	if !ok || rec.ScheduleRunID == "" || !now.Before(rec.ScheduledUntil) || rec.IdleSince.IsZero() {
		return false
	}
	if next := rec.IdleSince.Add(fleetUpdatePolicy.Stability); now.Before(next) {
		reasons = append(reasons, wire.UpdateWaitReason{Code: "stability", Target: target, RunID: rec.ScheduleRunID, NextAt: next})
		return false
	}
	return true
}

// cancelTimedOutUpgrade sends the existing cancel frame exactly once per drain.
// On an offline daemon it keeps the drain so that cancellation can be retried.
func (a *App) cancelTimedOutUpgrade(ctx context.Context, machineID string, now time.Time) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	target := a.upgradeScheduler.expiredDrain(machineID, now, fleetUpdatePolicy.InstallTimeout)
	if target == "" {
		return
	}
	frame, err := wire.NewFrame(wire.TypeDaemonUpgrade, wire.DaemonUpgrade{TargetVersion: target, Cancel: true, ExpiresAt: now.UTC().Add(fleetUpdatePolicy.InstallTimeout).Format(time.RFC3339Nano)})
	if err != nil || !a.hub.SendToDaemon(machineID, frame) {
		return
	}
	a.upgradeScheduler.clearDrain(machineID)
	a.upgradeScheduler.clearShutdownForced(machineID)
	a.upgradeScheduler.noteFailure(machineID, target, now, time.Time{})
	u := &a.upgradeWaiting
	u.mu.Lock()
	defer u.mu.Unlock()
	rec := u.rows[machineID]
	runID := rec.ScheduleRunID
	if runID == "" {
		runID = uuid.NewString()
	}
	if u.lastRuns == nil {
		u.lastRuns = map[string]MachineUpdateRunSummary{}
	}
	u.lastRuns[machineID] = MachineUpdateRunSummary{RunID: runID, Target: target, FinishedAt: now.UTC(), Outcome: "not_in_time"}
	if rec.ScheduleRunID != "" && now.Before(rec.ScheduledUntil) {
		rec.State = "scheduled"
	} else if len(a.sessions.UpgradeBlockingByMachine(machineID)) != 0 || a.upgradeScheduler.pendingStarts(machineID) != 0 || a.upgradeScheduler.pendingPhaseDeliveries(machineID) != 0 {
		rec.State = "busy"
	} else {
		rec.State = "ready"
	}
	rec.StateSince = now.UTC()
	if _, exists := u.rows[machineID]; exists {
		if u.db != nil {
			if _, err := u.db.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET state=?,state_since=?,updated_at=? WHERE machine_id=?`, rec.State, rec.StateSince, now.UTC(), machineID); err != nil {
				a.log.Warn("机器等更新：超时状态落库失败", zap.Error(err))
			}
		}
		u.rows[machineID] = rec
	}
}

// expireScheduledUpgrade never dispatches an expired schedule. Notification
// delivery uses the run id as its idempotency key and is retried on failure.
func (a *App) expireScheduledUpgrade(ctx context.Context, m Machine, now time.Time) {
	unlock := a.lockMachineLifecycle(m.ID)
	defer unlock()
	if a.upgradeScheduler.isDraining(m.ID) {
		return
	}
	u := &a.upgradeWaiting
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.rows[m.ID]
	if !ok || rec.State == "installing" || rec.ScheduleRunID == "" || rec.ScheduledUntil.IsZero() || now.Before(rec.ScheduledUntil) {
		return
	}
	if a.notifyEnabled() {
		owner, owned, err := lookupMachineOwner(a.authn, m.ID)
		if err != nil {
			return
		}
		if owned && owner != "" && !isDevEscapeActor(owner) {
			name := machineName(m)
			_, _, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: owner, Type: TypeUpgradeWaiting, Category: notify.CategorySession,
				Title: "空闲时安装已取消", Body: fmt.Sprintf("「%s」一直没有空下来，空闲时安装已取消。", name),
				Payload: jsonx.Must(map[string]any{"machineId": m.ID}), DedupeKey: "kite:upgrade-schedule-expired:" + m.ID + ":" + rec.ScheduleRunID})
			if err != nil {
				a.log.Warn("通知：排队取消提醒投递失败", zap.String("machine", m.ID), zap.Error(err))
				return
			}
		}
	}
	if u.db != nil {
		result, err := u.db.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET scheduled_by='', scheduled_until=NULL, schedule_run_id='', updated_at=? WHERE machine_id=? AND schedule_run_id=?`, now.UTC(), m.ID, rec.ScheduleRunID)
		if err != nil {
			a.log.Warn("机器等更新：取消排队失败", zap.String("machine", m.ID), zap.Error(err))
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return
		}
	}
	rec.ScheduledBy, rec.ScheduleRunID, rec.ScheduledUntil = "", "", time.Time{}
	u.rows[m.ID] = rec
}

// refreshMachineUpdateSnapshot projects the latest state into the registry.
// The heartbeat and periodic lifecycle sweep call this after observing activity.
//
// With a source connection the caller holds the machine lifecycle lock. The
// generation is checked before the registry snapshot is read and again inside
// observe before any write, so a replaced connection never erases facts the
// new connection produced.
func (a *App) refreshMachineUpdateSnapshot(machineID string, now time.Time, source ...*wsConn) bool {
	var admit []func() bool
	if len(source) != 0 {
		conn := source[0]
		current := func() bool { return a.hub.isCurrentDaemon(machineID, conn) }
		if !current() {
			return false
		}
		admit = append(admit, current)
	}
	m, ok := a.registry.Get(machineID)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	target := a.manualPendingTargetFor(&m)
	waiting := a.machineWaiting(m, target)
	_, _, err := a.upgradeWaiting.observe(ctx, machineID, waiting, a.upgradeCurrent(&m), now, admit...)
	cancel()
	if errors.Is(err, errUpgradeObserveStale) {
		return false
	}
	if err != nil {
		a.log.Warn("机器等更新：刷新状态失败", zap.String("machine", machineID), zap.Error(err))
		return false
	}
	if a.populateMachineUpdateView(&m, now, admit...) {
		return false
	}
	// The ingress gate is not taken here: some callers hold the lifecycle lock,
	// and the read loop takes the lifecycle lock while holding the gate.
	if len(admit) != 0 && !admit[0]() {
		return false
	}
	return a.storeMachineUpdateSnapshot(machineID, m)
}

func (a *App) storeMachineUpdateSnapshot(machineID string, m Machine) bool {
	a.registry.mu.Lock()
	defer a.registry.mu.Unlock()
	current, ok := a.registry.machines[machineID]
	if !ok || current.BelowMin != m.BelowMin {
		return false
	}
	changed := !slices.Equal(current.UpdateWaitingFor, m.UpdateWaitingFor) || current.UpgradeWaitingSessions != m.UpgradeWaitingSessions || current.UpdateState != m.UpdateState || current.UpdateUnavailable != m.UpdateUnavailable ||
		!reflect.DeepEqual(current.UpdateStateSince, m.UpdateStateSince) || !reflect.DeepEqual(current.UpdateWaitingSince, m.UpdateWaitingSince) ||
		!reflect.DeepEqual(current.UpdateWindowUntil, m.UpdateWindowUntil) || !reflect.DeepEqual(current.UpdateIdleSessions, m.UpdateIdleSessions) || !reflect.DeepEqual(current.UpdateScheduledUntil, m.UpdateScheduledUntil) || !reflect.DeepEqual(current.UpdateLastRun, m.UpdateLastRun)
	changed = changed || current.UpdateNotifiedTarget != m.UpdateNotifiedTarget ||
		!current.UpdateNotifiedAt.Equal(m.UpdateNotifiedAt) || current.UpdateFailures != m.UpdateFailures
	current.UpdateNotifiedTarget, current.UpdateNotifiedAt, current.UpdateFailures = m.UpdateNotifiedTarget, m.UpdateNotifiedAt, m.UpdateFailures
	current.UpdateWaitingFor = m.UpdateWaitingFor
	current.UpgradeWaitingSessions = m.UpgradeWaitingSessions
	current.UpdateState, current.UpdateUnavailable = m.UpdateState, m.UpdateUnavailable
	current.UpdateWindowUntil = m.UpdateWindowUntil
	current.UpdateStateSince, current.UpdateWaitingSince = m.UpdateStateSince, m.UpdateWaitingSince
	current.UpdateIdleSessions, current.UpdateScheduledUntil, current.UpdateLastRun = m.UpdateIdleSessions, m.UpdateScheduledUntil, m.UpdateLastRun
	return changed
}

// machineUpdateActions shares the owner-facing state table with the web badge.
func machineUpdateActions(m Machine) []string {
	if !m.Online {
		return []string{}
	}
	switch m.UpdateState {
	case "ready", "idle":
		return []string{"now"}
	case "busy":
		return []string{"when_idle"}
	case "window":
		return []string{"now", "skip"}
	case "scheduled":
		return []string{"cancel"}
	case "unavailable":
		if m.UpdateUnavailable == "bad_version" && m.UpgradeBlockersKnown {
			return []string{"now"}
		}
	}
	return []string{}
}
