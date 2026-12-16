package relay

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// fleet 自更新错峰参数（thundering herd）。
const (
	// upgradeSpacingSec 每台机占的错峰间隔——窗口 = 在线机数 × 它，daemon 在 [0, 窗口] 内随机延时下载。
	upgradeSpacingSec = 3
)

// daemonUpgradeScheduler is the relay-side, per-machine drain state.  SessionStore
// is authoritative for started sessions; pendingStarts closes the smaller window
// after session.start was enqueued but before the daemon reports session.started.
// State is intentionally process-local: a relay restart makes every online daemon
// reconnect with an authoritative running-session hello before autoupdate is retried.
type daemonUpgradeScheduler struct {
	mu       sync.Mutex
	machines map[string]*daemonUpgradeMachineState
}

type daemonUpgradeMachineState struct {
	failure           upgradeFailBackoff
	hello             wire.Hello
	hasHello          bool
	pendingStarts     int
	pendingDeliveries int
	drainingTarget    string
	drainingAt        time.Time
	// 关停名单：同一目标只布一次截止点、只发一次 Force。内存态；relay 重启后由兜底扫描接手。
	shutdownTarget   string
	shutdownDeadline time.Time
	shutdownForcedAt time.Time
	retryTimer       *time.Timer
	retrySeq         uint64
	window           updateWindow
	windowRetry      *time.Timer
}

type upgradeFailBackoff struct {
	target      string
	failures    int
	nextAt      time.Time
	daemonRetry bool
}

func (s *daemonUpgradeScheduler) noteFailure(machineID, target string, now, daemonNext time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	failure := state.failure
	if failure.target != target {
		failure = upgradeFailBackoff{target: target}
	}
	failure.failures++
	failure.nextAt = now.Add(min(10*time.Minute<<min(failure.failures-1, 3), time.Hour))
	failure.daemonRetry = daemonNext.After(failure.nextAt)
	if failure.daemonRetry {
		failure.nextAt = daemonNext
	}
	state.failure = failure
}

func (s *daemonUpgradeScheduler) failureBackoff(machineID, target string) upgradeFailBackoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		if state.failure.target == target {
			return state.failure
		}
		state.failure = upgradeFailBackoff{}
	}
	return upgradeFailBackoff{}
}

func (s *daemonUpgradeScheduler) updateFailureCount(machineID, target string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil && state.failure.target == target {
		return state.failure.failures
	}
	return 0
}

func (s *daemonUpgradeScheduler) clearFailureBackoff(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		state.failure = upgradeFailBackoff{}
	}
}

func newDaemonUpgradeScheduler() *daemonUpgradeScheduler {
	return &daemonUpgradeScheduler{machines: make(map[string]*daemonUpgradeMachineState)}
}

func (s *daemonUpgradeScheduler) stateLocked(machineID string) *daemonUpgradeMachineState {
	state := s.machines[machineID]
	if state == nil {
		state = &daemonUpgradeMachineState{}
		s.machines[machineID] = state
	}
	return state
}

func cloneUpgradeHello(hello wire.Hello) wire.Hello {
	if hello.LauncherRecovery != nil {
		copy := *hello.LauncherRecovery
		hello.LauncherRecovery = &copy
	}
	hello.FailedVersionReasons = maps.Clone(hello.FailedVersionReasons)
	hello.Caps = slices.Clone(hello.Caps)
	hello.FailedVersions = slices.Clone(hello.FailedVersions)
	hello.RunningSessions = slices.Clone(hello.RunningSessions)
	hello.EndedSessions = slices.Clone(hello.EndedSessions)
	return hello
}

// observeReconnect drops reservations belonging to the replaced socket.  The new
// hello's running-session set is reconciled before maybeDispatchUpgrade is called.
func (s *daemonUpgradeScheduler) observeReconnect(machineID string, hello wire.Hello) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.hasHello && state.hello.Version != hello.Version {
		state.failure = upgradeFailBackoff{}
	}
	state.hello = cloneUpgradeHello(hello)
	state.hasHello = true
	state.pendingStarts = 0
}

func (s *daemonUpgradeScheduler) rememberHello(machineID string, hello wire.Hello) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.hasHello && state.hello.Version != hello.Version {
		state.failure = upgradeFailBackoff{}
	}
	state.hello = cloneUpgradeHello(hello)
	state.hasHello = true
}

func (s *daemonUpgradeScheduler) candidate(machineID string) (wire.Hello, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	if state == nil || !state.hasHello {
		return wire.Hello{}, false
	}
	return cloneUpgradeHello(state.hello), true
}

func (s *daemonUpgradeScheduler) reserveStart(machineID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.drainingTarget != "" {
		return false
	}
	state.pendingStarts++
	return true
}

func (s *daemonUpgradeScheduler) completeStart(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	if state != nil && state.pendingStarts > 0 {
		state.pendingStarts--
	}
}

func (s *daemonUpgradeScheduler) pendingStarts(machineID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		return state.pendingStarts
	}
	return 0
}

// beginDrain 关住这台电脑的新会话与新消息入口（升级关停一开始就关）。false 表示同目标已经在关。
func (s *daemonUpgradeScheduler) beginDrain(machineID, target string) bool {
	return s.beginDrainAt(machineID, target, time.Now())
}

// beginDrainAt is beginDrain with the dispatch clock; the install timeout is measured from at.
func (s *daemonUpgradeScheduler) beginDrainAt(machineID, target string, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.drainingTarget == target {
		return false
	}
	state.drainingTarget = target
	state.drainingAt = at.UTC()
	return true
}

func (s *daemonUpgradeScheduler) clearDrain(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		state.drainingTarget = ""
		state.drainingAt = time.Time{}
	}
}

// markShutdown 布下关停截止点；同一目标已经布过就返回 false（不重复布）。
func (s *daemonUpgradeScheduler) markShutdown(machineID, target string, deadline time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.shutdownTarget == target && !state.shutdownDeadline.IsZero() {
		return false
	}
	state.shutdownTarget, state.shutdownDeadline, state.shutdownForcedAt = target, deadline, time.Time{}
	return true
}

// markShutdownForced 记「这一份名单已经发过 Force」。false = 已经发过，不再重复。
func (s *daemonUpgradeScheduler) markShutdownForced(machineID, target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	if state == nil || state.shutdownTarget != target || !state.shutdownForcedAt.IsZero() {
		return false
	}
	state.shutdownForcedAt = time.Now().UTC()
	return true
}

func (s *daemonUpgradeScheduler) clearShutdownForced(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		state.shutdownForcedAt = time.Time{}
	}
}

func (s *daemonUpgradeScheduler) shutdownForced(machineID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	return state != nil && !state.shutdownForcedAt.IsZero()
}

func (s *daemonUpgradeScheduler) clearShutdown(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		state.shutdownTarget, state.shutdownDeadline, state.shutdownForcedAt = "", time.Time{}, time.Time{}
	}
}

func (s *daemonUpgradeScheduler) expiredDrain(machineID string, now time.Time, timeout time.Duration) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	if state == nil || state.drainingTarget == "" || state.drainingAt.IsZero() || now.Sub(state.drainingAt) < timeout {
		return ""
	}
	return state.drainingTarget
}

func (s *daemonUpgradeScheduler) isDraining(machineID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	return state != nil && state.drainingTarget != ""
}

func (s *daemonUpgradeScheduler) cancelRetry(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	if state == nil {
		return
	}
	state.retrySeq++
	if state.retryTimer != nil {
		state.retryTimer.Stop()
		state.retryTimer = nil
	}
}

func (s *daemonUpgradeScheduler) scheduleRetry(machineID string, delay time.Duration, retry func()) {
	s.mu.Lock()
	state := s.stateLocked(machineID)
	state.retrySeq++
	seq := state.retrySeq
	if state.retryTimer != nil {
		state.retryTimer.Stop()
	}
	state.retryTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		current := s.machines[machineID]
		if current == nil || current.retrySeq != seq {
			s.mu.Unlock()
			return
		}
		current.retryTimer = nil
		s.mu.Unlock()
		retry()
	})
	s.mu.Unlock()
}

func (s *daemonUpgradeScheduler) forget(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		if state.retryTimer != nil {
			state.retryTimer.Stop()
		}
		if state.windowRetry != nil {
			state.windowRetry.Stop()
		}
	}
	delete(s.machines, machineID)
}

// daemonBuildID 取 hello 上报的完整构建标识，供自更新比较。
func daemonBuildID(hello wire.Hello) string {
	return buildIDOf(hello.Version, hello.BuildRef)
}

// buildIDOf 优先取完整的 buildRef。开源发布构建和旧 daemon 不带 buildRef，改用上报版本。
func buildIDOf(version, buildRef string) string {
	if buildRef != "" {
		return buildRef
	}
	return version
}

// automaticUpgradeDrained is the automatic path's session superset gate.
func automaticUpgradeDrained(running, pending int) bool { return running == 0 && pending == 0 }

// maybeDispatchUpgrade 在 daemon 接入后判是否下发自更新。
//
// 守门顺序（任一不满足都静默 return，不下发）：
//  1. 自更新总开关开（默认关， 红线）；
//  2. relay 配了目标版本 cfg.DaemonVersion（= 完整 tag，既是下载 URL pin 也是自更新目标）；
//  3. 该 daemon 声明了 autoupdate 能力（旧 daemon 不声明 → 不打扰、回落手动 install）；
//  4. daemon 当前 build 标识已知且 != 目标（比 buildRef，非基线版本）；
//  5. 目标**比当前新**（relay 侧也防降级——只推升级；daemon 侧验签 + CheckUpgrade 再挡一道）。
//
// 满足则下发 daemon.upgrade{TargetVersion, DelaySeconds=错峰窗口} 并记审计。
func (a *App) maybeDispatchUpgrade(machineID string, hello wire.Hello) {
	unlockMachine := a.lockMachineLifecycle(machineID)
	defer unlockMachine()
	a.upgradeScheduler.rememberHello(machineID, hello)
	a.maybeDispatchUpgradeLocked(machineID, hello)
}

// maybeDispatchDeferredUpgrade re-evaluates the latest hello after a session
// lifecycle or pending start finishes.  No reconnect/manual rollout edit is needed.
func (a *App) maybeDispatchDeferredUpgrade(machineID string) {
	unlockMachine := a.lockMachineLifecycle(machineID)
	defer unlockMachine()
	a.maybeDispatchDeferredUpgradeLocked(machineID)
}

func (a *App) maybeDispatchDeferredUpgradeLocked(machineID string) {
	hello, ok := a.upgradeScheduler.candidate(machineID)
	if ok {
		a.maybeDispatchUpgradeLocked(machineID, hello)
	}
}

// maybeDispatchUpgradeLocked runs under the machine lifecycle stripe shared with
// session.start admission.  Once the machine is truly empty it establishes drain
// before enqueueing the upgrade, closing the last-session-done/new-start race.
func (a *App) maybeDispatchUpgradeLocked(machineID string, hello wire.Hello) {
	windowNow := a.sessions.now()
	target := a.targetVersionFor(machineID)
	var reasons []wire.UpdateWaitReason
	var source string
	defer func() {
		a.noteUpdateWait(machineID, "auto", reasons)
		if len(reasons) > 0 {
			a.logUpgradeBlocked(machineID, reasons[0], source)
		}
	}()
	waitFor := func(code string) {
		reasons = []wire.UpdateWaitReason{{Code: code, Target: target}}
	}
	if !a.releaseHooks().RolloutOpen() {
		target = a.manualTargetFor(machineID)
		if target != "" {
			need, _ := release.NeedsUpgrade(release.Baseline(hello.Version), daemonBuildID(hello), target)
			if need {
				waitFor("rollout_closed")
			}
		}
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	if target == "" {
		if a.cfg.DaemonVersion == "" {
			waitFor("not_applicable")
		} else {
			waitFor("target_unverified")
			reasons[0].Target = a.cfg.DaemonVersion
			if check := a.daemonRelease; check != nil {
				check.mu.Lock()
				if release := check.targets[a.cfg.DaemonVersion]; release != nil {
					reasons[0].NextAt = release.nextAt
				}
				check.mu.Unlock()
			}
		}
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	// A container daemon's version is fixed by its image digest and the container is
	// discarded after use; a fleet rollout would only restart it mid-start.
	if !wire.HasCap(hello.Caps, wire.CapAutoUpdate) || wire.HasCap(hello.Caps, wire.CapContainerMode) {
		waitFor("not_applicable")
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	// 收敛判据（[根治 2026-06-26 生产 P0]，relay 与 daemon 共用 internal/release）：
	//   - 正式版 target（vX.Y.Z）→ 按 daemon **基线**比对。promote 把 RC 二进制字节复制为正式版、
	//     其 buildRef 编译期烤死恒为 vX.Y.Z-rcN（永不等于 vX.Y.Z）；若按 buildRef 判收敛，relay 把
	//     正式版二进制永远当「未达标」→ 无限下发→ daemon churn/回滚/离线。按基线则第一次升成功即收敛。
	//   - RC target（vX.Y.Z-rcN）→ 按 buildRef 精确比对（保测试 track 同基线 rc1→rc2 递进）。
	// NeedsUpgrade 内含防降级（仅 target 严格新于所选身份才 true），版本串非法 / 身份未知一律不推。
	cur := daemonBuildID(hello) // 完整身份串，仅用于审计 / 日志 from
	need, err := release.NeedsUpgrade(release.Baseline(hello.Version), cur, target)
	if err != nil {
		waitFor("not_applicable")
		// 畸形版本串（dev 构建 / 非法 tag）：保守不推，但落一行 debug 留痕便于排查（否则无声忽略）。
		a.log.Debug("kite-relay: 自更新收敛判据无法比较，跳过下发",
			zap.String("machine", machineID), zap.String("cur", cur), zap.String("target", target), zap.Error(err))
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	if !need {
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	// halt-on-error：该目标版本已被多机报失败而 halt → 不再向任何机推，等运维换版本。
	if a.rollout.isHalted(target) {
		waitFor("target_halted")
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		a.log.Warn("kite-relay: 目标版本已 halt，跳过下发自更新",
			zap.String("machine", machineID), zap.String("target", target))
		return
	}
	// 单机防回滚循环：该机已把目标记为坏版本（launcher 回滚过）→ 不再向它重推。
	if hello.FailedVersionReasons[target] == selfupdate.ReasonSteadyPayloadVanished || hello.LauncherRecovery != nil && hello.LauncherRecovery.Reason == selfupdate.ReasonSteadyPayloadVanished && hello.LauncherRecovery.VanishedVersion != "" && hello.LauncherRecovery.VanishedVersion == target {
		waitFor("target_failed_here")
		source = selfupdate.ReasonSteadyPayloadVanished
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		return
	}
	if containsStr(hello.FailedVersions, target) {
		waitFor("target_failed_here")
		source = hello.FailedVersionReasons[target]
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.cancelRetry(machineID)
		a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		a.log.Warn("kite-relay: 该机已标目标为坏版本（曾回滚），跳过下发",
			zap.String("machine", machineID), zap.String("target", target))
		return
	}

	window := a.upgradeScheduler.activeUpdateWindow(machineID)
	if window.id != "" {
		switch {
		case window.target != target || a.hasActiveUpgradeSchedule(machineID, windowNow):
			a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, windowNow)
		case !windowNow.Before(window.until):
			a.closeUpdateWindowLocked(machineID, updateWindowExpired, windowNow)
		}
	}

	// Without an activity report, absence of daemon blockers is not evidence of idle.
	machine, present := a.registry.Get(machineID)
	if !present || !machine.UpgradeBlockersKnown {
		waitFor("blockers_unknown")
		return
	}
	// Confirmed schedules own their dispatch and resume plan.
	a.upgradeWaiting.mu.Lock()
	scheduled := a.upgradeWaiting.rows[machineID]
	a.upgradeWaiting.mu.Unlock()
	if scheduled.ScheduleRunID != "" && windowNow.Before(scheduled.ScheduledUntil) {
		waitFor("schedule_active")
		reasons[0].RunID, reasons[0].NextAt = scheduled.ScheduleRunID, scheduled.ScheduledUntil
		return
	}
	if reason, origin := a.upgradeSendWaitReason(machineID, target, windowNow, false); reason.Code != "" {
		reasons, source = []wire.UpdateWaitReason{reason}, origin
		if !reason.NextAt.IsZero() {
			// poll-ok: connection and upgrade status changes trigger immediate evaluation; this wakes at the backoff deadline.
			a.upgradeScheduler.scheduleRetry(machineID, reason.NextAt.Sub(windowNow), func() { a.maybeDispatchDeferredUpgrade(machineID) })
		}
		return
	}
	if active, ok := a.activeUpgradeShutdownList(machineID); ok && active != upgradeShutdownListKey(machineID, target) {
		waitFor("other_target_shutdown")
		_, reasons[0].Target, _ = strings.Cut(active, ":")
		return
	}
	if busy, at := a.upgradeSessionHold(machineID, windowNow); busy {
		for _, id := range a.sessions.RunningByMachine(machineID) {
			session, ok := a.sessions.Get(id)
			if !ok {
				continue
			}
			if session.BackgroundShells > 0 {
				reasons = []wire.UpdateWaitReason{{Code: "background_shells", Target: target, SessionID: id,
					Count: session.BackgroundShells, Since: time.UnixMilli(session.PhaseAt).UTC()}}
				break
			}
			if expiry := a.draftActivity.expiry(id, windowNow); !expiry.IsZero() {
				reasons = []wire.UpdateWaitReason{{Code: "composing", Target: target, SessionID: id, NextAt: expiry}}
				break
			}
		}
		if wire.HasCap(hello.Caps, wire.CapSessionUpgradeShutdown) {
			a.maybeOpenUpdateWindowLocked(machineID, target, windowNow)
		}
		if !at.IsZero() {
			// poll-ok: session and draft activity changes trigger evaluation; this wakes when the hold expires.
			a.upgradeScheduler.scheduleRetry(machineID, at.Sub(windowNow), func() { a.maybeDispatchDeferredUpgrade(machineID) })
		}
		return
	}
	for _, blocker := range machine.UpgradeBlockers {
		if blocker.JobID != "" {
			waitFor("release_job")
			reasons[0].JobID = blocker.JobID
			return
		}
	}
	if !wire.HasCap(hello.Caps, wire.CapUpgradeStateInHeartbeat) {
		for _, reason := range a.machineActivity(context.Background(), machine).reasons {
			switch reason.Code {
			case "turn", "awaiting_input", "recent_io", "shell":
				reason.Target = target
				reasons = []wire.UpdateWaitReason{reason}
				return
			}
		}
	}
	// 决定执行：一次关停这台电脑上的全部对话，名单先落库，关停帧后发。
	if wire.HasCap(hello.Caps, wire.CapSessionUpgradeShutdown) {
		if a.beginUpgradeShutdown(machineID, target, "relay") {
			a.closeUpdateWindowLocked(machineID, updateWindowHandedOff, windowNow)
		}
		return
	}
	// 旧 daemon 没有关停能力：写名单后直接下发 Force，由它自己的 CloseAllForUpgrade 关会话。
	// 它不发 healthy，恢复由兜底扫描在「新版本 hello + 连稳 90s」时接住。
	if a.beginUpgradeShutdown(machineID, target, "relay") {
		a.dispatchShutdownForceLocked(machineID, target)
	}
}

// upgradeDelaySeconds 据当前在线 fleet 规模算错峰窗口：relay 重启 = 全 fleet 同时
// 重连，必须 relay 侧主导错峰。窗口 = 在线机数 × 间隔，封顶 maxUpgradeWindowSec；daemon 在 [0, 窗口]
// 内随机延时。单机（≤1）窗口 0 = 立即。
func (a *App) upgradeDelaySeconds() int {
	n := a.hub.DaemonCount()
	if n <= 1 {
		return 0
	}
	w := n * upgradeSpacingSec
	limit := int(fleetUpdatePolicy.MaxSpread / time.Second)
	if w > limit {
		w = limit
	}
	return w
}

// targetVersionFor 返回 fleet 的单一自更新目标。不再用持久 machine-id 名单切割
// 自动更新：总开关打开后，当前在线机器在各自会话排空时收敛；后续新注册/重连机器也自动取得
// 同一目标。machineID 仅保留在签名中兼容调用点，不参与资格判断。
func (a *App) targetVersionFor(machineID string) string {
	_ = machineID
	if !a.daemonReleaseVerified(a.cfg.DaemonVersion) {
		return ""
	}
	return a.cfg.DaemonVersion
}

// manualTargetFor keeps the frozen fleet target separate from explicit updates.
func (a *App) manualTargetFor(machineID string) string {
	if a.releaseHooks().RolloutOpen() {
		return a.targetVersionFor(machineID)
	}
	if !a.daemonReleaseVerified(a.cfg.DaemonManualVersion) {
		return ""
	}
	return a.cfg.DaemonManualVersion
}

// noteUpgradeOnConnect 在 daemon 接入时据 hello 更新该机自更新状态 + 聚合回滚信号。
//
// hello.FailedVersions 是「该机 launcher 回滚过的坏版本」权威信号（回滚由独立 launcher 进程执行、不连
// relay，只能经 daemon 重连捎带）。对每个 == 当前目标的坏版本计入 halt 聚合；并据当前版本置机器升级状态：
// 已在目标版本=ok；否则报过坏版本=rolled-back。
func (a *App) noteUpgradeOnConnect(machineID string, hello wire.Hello) {
	target := a.targetVersionFor(machineID)
	failed := target != "" && slices.Contains(hello.FailedVersions, target)
	if failed {
		a.recordUpgradeHalt(machineID, target)
	}
	// 正式版按基线收敛，RC 按完整构建标识收敛。
	switch {
	case target != "" && release.IsAtTarget(release.Baseline(hello.Version), daemonBuildID(hello), target):
		a.registry.SetUpgradeStatus(machineID, "ok", "")
	case failed:
		a.registry.SetUpgradeStatus(machineID, "rolled-back", rollbackDetail(target, hello.FailedVersionReasons[target]))
	case !wire.HasCap(hello.Caps, wire.CapAutoUpdate):
		// 新连接已无更新能力，旧连接的进度和结果不能继续占用手动更新徽标。
		a.registry.clearUpgradeStatus(machineID, "")
	default:
		// 仍具备更新能力的连接可能正在处理已下发的 Force，保留其升级状态。
		a.registry.SetUpgradeStatus(machineID, "", "")
	}
}

// 回滚原因文案码。**只回码不回文案**——这两句是给用户看的操作指引
// （尤其「把安装目录加进信任列表」），服务端没有账号语言这个概念，必须由前端按码查。
// 前端对认不出的码退回通用徽标文字，绝不把码本身漏到界面上。
const (
	upgradeRolledBackPayloadVanishedCode = "upgrade.rolledBack.payloadVanished"
	upgradeRolledBackCrashLoopCode       = "upgrade.rolledBack.crashLoop"
)

// rollbackDetail 给「已回滚」配一个能分辨原因的码。
//
// 只说版本号是不够的：所有回滚都长成同一句「已回滚」，读起来像「这版代码有问题」。
// 2026-09-07 实撞的那次，新版根本没崩、还成功连上过 relay，是杀软把刚落盘的二进制隔离了——
// 用户看着「已回滚」只会去等下一个版本，而真正该做的是把安装目录加进白名单。
//
// 原因缺失（旧 daemon 没上报 / 名单是老 daemon 留下的）时退回原来那句既有详情，不编造原因。
func rollbackDetail(target, reason string) string {
	switch reason {
	case selfupdate.ReasonPayloadVanished:
		return upgradeRolledBackPayloadVanishedCode
	case selfupdate.ReasonCrashLoop:
		return upgradeRolledBackCrashLoopCode
	default:
		return "已回滚当前目标版本: " + target
	}
}

// handleUpgradeStatus 处理 daemon 上行的自更新状态帧：更新机器升级状态 + alert 级
// 计入 halt 聚合 + 落审计 + 刷 fleet。
//
// source 是回报所在的连接。连接一旦被顶替，它的回报只记日志：内存状态（安装标记、
// 退避、徽标、排水、强制标记）在机器生命周期锁内、核对代次之后才写，新连接 hello 的
// 升级状态也在同一把锁内建立；恢复名单在锁外，写前再核一次代次。锁内不做 SQL。
func (a *App) handleUpgradeStatus(machineID string, st wire.DaemonUpgradeStatus, source ...*wsConn) {
	now := a.sessions.now()
	current := func() bool { return len(source) == 0 || a.hub.isCurrentDaemon(machineID, source[0]) }
	unlock := a.lockMachineLifecycle(machineID)
	if !current() {
		unlock()
		a.log.Info("upgrade report from a replaced connection was not applied", zap.String("machine", machineID),
			zap.String("event", st.Event), zap.String("run", st.RunID), zap.String("target", st.TargetVersion))
		return
	}
	var conn *wsConn
	var online bool
	if len(source) != 0 {
		conn, online = source[0], true
	} else {
		conn, online = a.hub.DaemonConn(machineID)
	}
	if online && !conn.upgradeHeartbeatCap && upgradeStatusEndsInstall(st.Event) {
		// Without heartbeat install state the hello marker is cleared by any terminal
		// report of the same run. An empty RunID only matches an install without one.
		if progress := conn.upgradeProgress.Load(); progress != nil && progress.RunID == st.RunID {
			conn.upgradeProgress.CompareAndSwap(progress, nil)
		}
	}
	target := a.manualTargetFor(machineID)
	if target != "" && st.TargetVersion == target {
		// Backoff counts the mapped result: a specific daemon failure such as
		// no-write-permission is a failed attempt like the generic event names.
		mapped, _ := upgradeStatusFromEvent(st)
		switch {
		case st.Event == "failed" || st.Event == "rolled-back" || st.Event == "download-retry-wait" || mapped == "failed":
			var daemonNext time.Time
			parts := strings.Fields(st.Detail)
			if st.Event == "download-retry-wait" && len(parts) > 0 {
				daemonNext, _ = time.Parse(time.RFC3339Nano, parts[len(parts)-1])
			}
			a.upgradeScheduler.noteFailure(machineID, target, now, daemonNext)
		case st.Event == wire.UpgradeEventHealthy || st.Event == "replaced":
			a.upgradeScheduler.clearFailureBackoff(machineID)
		}
	}

	if st.Event == wire.UpgradeEventHealthy {
		unlock()
		// 新版健康：按关停名单恢复 host/solo。不碰升级徽标、不清排空、不排重试。
		a.audit.Log(AuditEntry{Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "daemon", Detail: "healthy: " + st.TargetVersion})
		if current() {
			a.resumeShutdownListForReported(machineID, st.TargetVersion)
		}
		a.broadcastFleet()
		return
	}
	status, detail := upgradeStatusFromEvent(st)
	if st.Event == "download-retry-wait" && st.Level == wire.UpgradeLevelWaiting {
		a.registry.clearUpgradeStatus(machineID, detail)
	} else {
		a.registry.SetUpgradeStatus(machineID, status, detail)
	}
	endsAttempt := st.Event != "replaced" && !isUpgradeLifecycleEvent(st.Event) && !isUpgradeProgressEvent(st.Event)
	if endsAttempt {
		// Download/verification/configuration failures are terminal for this attempt.
		// Re-open admission instead of pinning a healthy old daemon behind a stale drain;
		// the next reconnect/lifecycle edge can retry after dispatch backoff.
		a.upgradeScheduler.clearDrain(machineID)
		a.upgradeScheduler.clearShutdownForced(machineID)
		if a.releaseHooks().RolloutOpen() && a.targetVersionFor(machineID) != "" {
			delay := a.upgradeBackoff.remaining(machineID, a.targetVersionFor(machineID), time.Now())
			a.upgradeScheduler.scheduleRetry(machineID, delay, func() {
				a.maybeDispatchDeferredUpgrade(machineID)
			})
		}
	} else if isUpgradeProgressEvent(st.Event) && a.releaseHooks().RolloutOpen() {
		if target := a.targetVersionFor(machineID); target != "" {
			// poll-ok: the daemon's fallback report schedules one retry at the backoff deadline.
			a.upgradeScheduler.scheduleRetry(machineID, a.upgradeBackoff.remaining(machineID, target, time.Now()), func() {
				a.maybeDispatchDeferredUpgrade(machineID)
			})
		}
	}
	unlock()
	if endsAttempt && current() {
		// 这次更新没换成（下载 / 校验 / 配置失败）：会话没被打断，也就没什么要恢复的。
		// 不清掉的话，之后哪次断线重连会把用户期间自己关掉的会话又恢复回来。
		a.resumeFromShutdownList(machineID, st.TargetVersion, upgradeOutcomeNotRun)
	}

	if st.Level == wire.UpgradeLevelAlert {
		// alert = 安全告警级（验签失败 / 降级请求 / sha256 不符 / 命中坏版本），落审计 + 计入 halt。
		a.audit.Log(AuditEntry{
			Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "daemon",
			Detail: fmt.Sprintf("alert %s: %s", st.Event, st.Detail),
		})
		if target := a.targetVersionFor(machineID); target != "" && st.TargetVersion == target {
			a.recordUpgradeHalt(machineID, st.TargetVersion)
		}
	} else if isUpgradeLifecycleEvent(st.Event) {
		// 升级避让 / 宽限 / 强制生命周期：落审计，可见性靠 relay 状态而非静默避让
		// （避让门只保护活跃会话，长命会话被强制落地必须留痕、可追责）。
		a.audit.Log(AuditEntry{
			Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "daemon",
			Detail: fmt.Sprintf("%s: %s", st.Event, st.Detail),
		})
	}
	//  数据上报：daemon 升级结果运营事件（按 level 聚合升级成功率——alert=失败信号、
	// 生命周期 event=避让/宽限/强制），供版本收敛 / 坏版本观测。
	a.sessionObserver().EmitOps(opsEventDaemonUpgradeResult, map[string]any{
		"machine_id": machineID,
		"level":      st.Level,
		"event":      st.Event,
	})
	a.broadcastFleet()
}

// isUpgradeLifecycleEvent 判是否为升级避让 / 宽限 / 强制生命周期事件（落审计留痕）。
func isUpgradeLifecycleEvent(event string) bool {
	switch event {
	case wire.UpgradeEventDeferredActiveSession, wire.UpgradeEventImminent, wire.UpgradeEventForced:
		return true
	}
	return false
}

// upgradeStatusEndsInstall reports whether the daemon is no longer installing
// after this report: every outcome except deferral/grace lifecycle and
// download fallback progress.
func upgradeStatusEndsInstall(event string) bool {
	return event != "" && !isUpgradeLifecycleEvent(event) && !isUpgradeProgressEvent(event)
}

func isUpgradeProgressEvent(event string) bool {
	return event == wire.UpgradeEventDeltaFallback || event == wire.UpgradeEventPackFallback
}

// recordUpgradeHalt 把某机对某版本的失败计入 rollout 聚合；触发 halt 时记安全告警审计（只告一次）。
func (a *App) recordUpgradeHalt(machineID, version string) {
	if a.rollout.recordAlert(machineID, version) {
		a.audit.Log(AuditEntry{
			Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: "relay",
			Detail: fmt.Sprintf("HALT rollout %s——%d 台机器报失败（疑坏版本 / /dl 被篡改），暂停下发",
				version, a.rollout.alerterCount(version)),
		})
		a.log.Warn("kite-relay: fleet 自更新已 halt（安全告警）", zap.String("version", version))
	}
}

// upgradeStatusFromEvent 把 daemon 升级器事件映射为机器升级状态徽标 + 简要原因（供 web 展示）。
func upgradeStatusFromEvent(st wire.DaemonUpgradeStatus) (status, detail string) {
	switch st.Event {
	case "download-retry-wait":
		// Compatibility: daemons that send download-retry-wait without the
		// waiting level keep the failed badge. Retirement (minimum compatible
		// version, removal version and removal criterion) is ledger row T-C3a in
		// scripts/guards/transitions.md.
		if st.Level != wire.UpgradeLevelWaiting {
			return "failed", st.Detail
		}
		return "", st.Detail
	case "replaced":
		return "ok", "已替换、重启中"
	case "known-bad-version-skip":
		return "blocked", "命中已知坏版本，拒装"
	case "signature-invalid", "artifact-mismatch", "version-mismatch", "downgrade-request", "no-write-permission":
		return "failed", st.Detail
	case wire.UpgradeEventForced:
		// 强制落地即将替换重启：复用既有「升级中」徽标——诚实（确在升级）且**零前端改动**
		// （决策 #10/#11：本里程碑不新增前端 label，upgrading 标签已存在）。
		return "upgrading", st.Detail
	case wire.UpgradeEventDeferredActiveSession, wire.UpgradeEventImminent:
		// 避让 / 宽限窗预告：不设错误徽标（机器健康、只是在等空闲）；可见性靠
		// detail + 审计（handleUpgradeStatus 落 daemon.upgrade 审计）。空状态 → web upgradeBadge default 不显徽标。
		return "", st.Detail
	default:
		// info / warn 类（如 skip-no-release-base / manifest-fetch-failed）：不覆盖徽标，仅记原因。
		return "", st.Detail
	}
}

// containsStr 判 slice 是否含某串（小工具，避免引入额外依赖）。
func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func recoveryFromHello(hello wire.Hello) *wire.LauncherRecovery {
	if hello.LauncherRecovery != nil {
		return hello.LauncherRecovery
	}
	for version, reason := range hello.FailedVersionReasons {
		if reason == selfupdate.ReasonSteadyPayloadVanished {
			if version == selfupdate.UnknownVanishedVersion {
				version = ""
			}
			return &wire.LauncherRecovery{Reason: reason, VanishedVersion: version, Evidence: hello.FailedVersionReasons[selfupdate.RecoveryEvidenceKey]}
		}
	}
	return nil
}
