package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// 本文件是 daemon 自更新的**升级避让 + 防饿死**编排：把「有活跃会话则避让、
// 空闲才落地」（设计 A）+「时间 cap 逃生 / 用户 Force / 安全强制」（设计 C）收敛在一处，驱动 upgrade.go 的
// executor。设计 B（同步强制清理闭合孤儿窗口）已在增量 1 落地，本编排只决定「何时让 executor 真落地替换」。
//
// 单一在途闩（[A.3]）：dispatch 每帧 `go l.handleUpgrade`，两帧几 ms 内到达且机器空闲时两个 goroutine 都建
// executor、都下载、都替换 = 撕裂 .new / 双 .old / 两次 os.Exit。upgradeInFlight 闩把立即路径与轮询 / 会话
// 关闭复检统一序列化，同一时刻只一个 executor。

// 升级生命周期上报阶段：单调推进，每阶段每 target 只报一次（reportUpgradePhase）。
const (
	deferPhaseDeferred = 1 // deferred-active-session：有活跃会话，避让（未替换）
	deferPhaseImminent = 2 // upgrade-imminent：距 cap 剩 UpgradeGrace，进入宽限窗预告
	deferPhaseForced   = 3 // upgrade-forced：强制落地（Force / MaxDeferSeconds=0 / cap 耗尽）
)

// handleUpgrade 是 daemon 的自更新入口，由 dispatch 异步调用。
// 单一在途闩：已有 executor 在跑则仅记最新 pending（最新 target 覆盖旧）、丢本帧，轮询 / 会话关闭会接手。
type upgradeProgress struct {
	InProgress      bool
	RunID, Target   string
	DownloadRetryAt time.Time `json:"downloadRetryAt,omitzero"`
}

// publishUpgradeProgressLocked captures the active command before a deferred command.
func (l *RelayLink) publishUpgradeProgressLocked() {
	command := l.activeUpgrade
	var retryAt time.Time
	if command == nil {
		command, retryAt = l.pendingUpgrade, l.downloadRetryAt
	}
	if command == nil {
		l.upgradeProgressSnap.Store(nil)
		return
	}
	// Waiting for the next download attempt is not installing: the relay shows the wait and its
	// time (the download-retry-wait status carries it) and still accepts an immediate update.
	l.upgradeProgressSnap.Store(&upgradeProgress{InProgress: retryAt.IsZero(), RunID: command.RunID, Target: command.TargetVersion, DownloadRetryAt: retryAt})
}

func (l *RelayLink) setPendingUpgradeLocked(cmd *wire.DaemonUpgrade, retryAt time.Time) {
	l.pendingUpgrade, l.downloadRetryAt = cmd, retryAt
	l.publishUpgradeProgressLocked()
}

func (l *RelayLink) handleUpgrade(cmd wire.DaemonUpgrade) {
	l.handleUpgradeCommand(cmd, false)
}

func (l *RelayLink) handleUpgradeCommand(cmd wire.DaemonUpgrade, retry bool) {
	// 取消帧（[C.2]）：relay 回滚 campaign 后清 pending + marker，防陈旧计时误强杀无关升级。
	if cmd.Cancel {
		l.cancelDeferredUpgrade(cmd)
		return
	}
	if cmd.RunID != "" && !retry {
		l.upgradeMu.Lock()
		if err := l.loadUpgradeRunsLocked(); err != nil {
			l.upgradeMu.Unlock()
			l.emitUpgradeStatus(wire.DaemonUpgradeStatus{RunID: cmd.RunID, TargetVersion: cmd.TargetVersion, Level: wire.UpgradeLevelWarn, Event: "no-write-permission"})
			return
		}
		if old, ok := l.upgradeRuns[cmd.RunID]; ok {
			l.upgradeMu.Unlock()
			l.emitUpgradeStatus(old)
			return
		}
		previousRunID := l.upgradeRunID
		l.upgradeRunID = cmd.RunID
		l.upgradeRuns[cmd.RunID] = wire.DaemonUpgradeStatus{RunID: cmd.RunID, TargetVersion: cmd.TargetVersion, Event: "received", Level: wire.UpgradeLevelInfo}
		if err := l.saveUpgradeRunsLocked(); err != nil {
			delete(l.upgradeRuns, cmd.RunID)
			l.upgradeRunID = previousRunID
			l.upgradeMu.Unlock()
			l.emitUpgradeStatus(wire.DaemonUpgradeStatus{RunID: cmd.RunID, TargetVersion: cmd.TargetVersion, Level: wire.UpgradeLevelWarn, Event: "no-write-permission"})
			return
		}
		l.upgradeMu.Unlock()
	}
	if upgradeExpired(cmd, time.Now()) {
		l.expireUpgrade(cmd)
		return
	}
	l.restartMu.Lock()
	if l.restartAttempt != nil {
		if l.restartAttempt.phase == "draining" && (cmd.Force || cmd.MaxDeferSeconds != nil && *cmd.MaxDeferSeconds == 0) {
			l.restartAttempt.cancel = true
			l.restartAttempt.cancelReason = "upgrade_preempted"
			l.signalRestartRecheck()
		}
		l.upgradeMu.Lock()
		c := cmd
		l.setPendingUpgradeLocked(&c, time.Time{})
		l.upgradeMu.Unlock()
		l.restartMu.Unlock()
		l.armUpgradeDeadline(cmd)
		return
	}
	l.upgradeMu.Lock()
	l.restartMu.Unlock()
	if l.upgradeInFlight {
		c := cmd
		l.setPendingUpgradeLocked(&c, time.Time{}) // 最新 target 覆盖旧 pending（run 的幂等 / 防降级守卫兜底 stale target）
		l.upgradeMu.Unlock()
		l.armUpgradeDeadline(cmd)
		return
	}
	l.upgradeInFlight = true
	l.activeUpgrade = &cmd
	l.publishUpgradeProgressLocked()
	l.upgradeMu.Unlock()
	defer l.finishUpgradeAttempt()
	l.runUpgradeAttempt(cmd)
}

// finishUpgradeAttempt 释放在途闩（handleUpgrade 收尾）。清 inFlight 后，最新 pending 由轮询 / 会话关闭接手重试。
func (l *RelayLink) finishUpgradeAttempt() {
	l.upgradeMu.Lock()
	l.upgradeInFlight = false
	l.activeUpgrade = nil
	l.publishUpgradeProgressLocked()
	l.upgradeMu.Unlock()
}

// runUpgradeAttempt 跑一次升级尝试：前置门（忙则不下载）→ 强制路径短宽限 →  executor（含替换前确认门）。
func (l *RelayLink) runUpgradeAttempt(cmd wire.DaemonUpgrade) {
	if upgradeExpired(cmd, time.Now()) {
		l.expireUpgrade(cmd)
		return
	}
	executable := os.Executable
	if l.upgradeExe != nil {
		executable = l.upgradeExe
	}
	exe, err := executable()
	if err != nil {
		l.log.Error("自更新：取自身可执行路径失败，跳过", zap.Error(err))
		return
	}
	dir := filepath.Dir(exe)

	// 发布任务在跑 → 本机忙碌，避让；任务结束后由轮询接手落地。例外：relay 强制的安全更新
	// （MaxDeferSeconds==0）不避让——发布单元在独立的 systemd cgroup 里，daemon 替换重启不会打断脚本。
	securityUpgrade := cmd.MaxDeferSeconds != nil && *cmd.MaxDeferSeconds == 0
	if running := l.runningReleaseJobs(); len(running) > 0 && !securityUpgrade {
		l.armDefer(cmd, dir, running)
		return
	}

	forced, reason := l.decideForced(cmd, dir)

	// 前置门（[A.2]）：忙 + 非强制 + 避让开 → **不下载**（下载数十 MB / 5min），记 pending + 持久化 marker +
	// 报 deferred，等空闲 / 轮询 / 会话关闭复检。诚实边界：避让门只保护「字节活跃 / await-input / shell」会话；
	// 空闲但存活（隔夜挂着）的会话仍会在真落地时被设计 B 强杀 + D.3 诚实收口，避让门单独不修复全部形态。
	if !forced && l.cfg.UpgradeDeferWhileActive {
		if busy, active := l.upgradeBusy(); busy {
			l.armDefer(cmd, dir, active)
			return
		}
	}

	// 强制路径短宽限预告（[C.5]）：Force 按钮 / MaxDeferSeconds=0 / cap 逃生——无长时避让预告，给 UpgradeForcedGrace
	// 短窗让用户尽快保存（emit upgrade-forced）再落地。诚实红线：claude 不可 resume，预告**不承诺**「稍后恢复」。
	if forced {
		l.reportForced(cmd, reason)
		if !l.upgradeGraceSleep(cmd, l.forcedGrace()) {
			if upgradeExpired(cmd, time.Now()) {
				l.expireUpgrade(cmd)
				return
			}
			l.log.Info("自更新：强制宽限期间 ctx 取消（daemon 正退出），放弃本次强制升级",
				zap.String("target", cmd.TargetVersion))
			return
		}
	}

	ex := l.newUpgradeExecutor(exe)
	ex.audit = func(level, event, detail string) { l.upgradeStatus(cmd, level, event, detail) }
	if l.upgradeExecHook != nil {
		l.upgradeExecHook(ex)
	}
	// 非强制路径注入替换前确认门（下载窗口内可能开了新 turn）；强制路径 deferCheck=nil → 不避让、直落地 +
	// 设计 B 同步强制清理。
	if !forced && l.cfg.UpgradeDeferWhileActive {
		ex.deferCheck = l.upgradeBusy
	} else if !securityUpgrade {
		// 下载窗口内才开始的发布任务同样要拦住替换。
		ex.deferCheck = func() (bool, []string) {
			r := l.runningReleaseJobs()
			return len(r) > 0, r
		}
	}

	committed := false
	ex.commit = func() { // 确认门放行、即将替换：关门，新的观察回 daemon_restarting
		committed = true
		l.upgradeGateClose()
	}
	outcome := ex.run(cmd)
	if committed && outcome != outcomeApplied {
		l.upgradeGateOpen() // 没有落地（过期 / 替换失败）：开门
	}
	if ex.downloadRebuilt {
		l.upgradeDownloadRebuilt.Store(true)
	}
	switch outcome {
	case outcomeExpired:
		l.expireUpgrade(cmd)
	case outcomeDownloadRetry:
		l.holdForDownloadRetry(cmd, dir, ex.downloadRetryAt)
	case outcomeDeferred:
		// 确认门检出忙（下载窗口内开了新 turn）→ 保持避让重试。
		l.armDefer(cmd, dir, nil)
	default:
		// applied（生产走 os.Exit 不到这）/ skipped / failed：本 target 到此为止 → 清 pending + marker，别让轮询
		// 无限重试一个永不落地的目标（relay 若仍要，会在下次(重)连重新下发；陈旧 marker 亦会自愈清理）。
		l.clearDeferState(dir)
	}
}

// holdForDownloadRetry 在下载名额让人等的期间（退避最长 80 分钟、次数用完最长 24 小时）保留 pending，交原轮询复检。
// 这不是「有活跃会话」的避让：不写首次避让锚点、不报 deferred、不进防饿死升级。但此前**已经开始**的避让
// 不能因为等下载而作废——marker 超 deferMarkerMaxAge（max(3×轮询, 1h)）没刷新就被判陈旧，cap 逃生计时会
// 清零重来，而下载等待恒长于它。所以只在同族且未陈旧的 marker 上刷新 WrittenAt，首次避让时刻、target 之外
// 的字段原样保留；没有 marker 就什么都不写。
func (l *RelayLink) holdForDownloadRetry(cmd wire.DaemonUpgrade, dir string, retryAt time.Time) {
	now := time.Now()
	if m, ok, _ := selfupdate.ReadDeferMarker(dir); ok && l.sameFamily(m, cmd) && !l.markerStaleAt(m, now) {
		m.Target = cmd.TargetVersion
		m.WrittenAtUnix = now.Unix()
		if e := selfupdate.WriteDeferMarker(dir, m); e != nil {
			l.log.Warn("自更新：下载等待期间刷新避让 marker 失败（cap 计时可能被判陈旧）", zap.Error(e))
		}
	}
	l.upgradeMu.Lock()
	c := cmd
	l.setPendingUpgradeLocked(&c, retryAt)
	l.upgradeMu.Unlock()
	l.armUpgradeDeadline(cmd)
}

// decideForced 判本次是否**强制落地**（跳过避让门）：
//   - cmd.Force：relay 要求立刻落地；只有带 UpgradeReasonUserForced 的那一帧是用户按的「立即升级」
//     （决策 #5：relay 侧 owner-scoped + 一次确认 + 审计），自动更新同样带 Force，不能记成用户强制；
//   - MaxDeferSeconds==0：安全 / 强制关键更新（决策 #4/#7：安全版 relay 必设 0）；
//   - cap 逃生：读 marker，同族且未陈旧，首次避让起累计 >= 有效 cap → 强制（长命会话不把机器永久钉在旧版）。
func (l *RelayLink) decideForced(cmd wire.DaemonUpgrade, dir string) (forced bool, reason string) {
	if cmd.Force && cmd.Reason == wire.UpgradeReasonUserForced {
		return true, wire.UpgradeReasonUserForced
	}
	if cmd.Force || cmd.MaxDeferSeconds != nil && *cmd.MaxDeferSeconds == 0 {
		return true, "relay-forced"
	}
	if m, ok, _ := selfupdate.ReadDeferMarker(dir); ok && l.sameFamily(m, cmd) && !l.markerStaleAt(m, time.Now()) {
		if l.elapsedSinceFirstDefer(m) >= l.capDuration(cmd, m.MaxDeferSeconds) {
			return true, "cap-exceeded"
		}
	}
	return false, ""
}

// upgradeBlockers 是此刻拦住自更新的全部事项：在跑的发布作业 + 活跃会话（shell / 字节活跃 / 等输入）。
// 这是「更新要等谁」的唯一来源：避让门实时读取，心跳由独立协程刷新快照。
func (l *RelayLink) upgradeBlockers() []wire.UpgradeBlocker {
	var out []wire.UpgradeBlocker
	for _, id := range l.runningReleaseJobs() {
		out = append(out, wire.UpgradeBlocker{JobID: id, Reason: wire.UpgradeBlockerReleaseJob})
	}
	if l.sup != nil {
		out = append(out, l.sup.ActiveBlockers(l.cfg.UpgradeIdleGrace)...)
	}
	return l.withWatchBlockers(out)
}

type blockerSnap struct {
	at   time.Time
	list []wire.UpgradeBlocker
}

func (l *RelayLink) heartbeatBlockers() ([]wire.UpgradeBlocker, bool) {
	state := l.diagLink.Load()
	if state != nil {
		if snap := state.blockers.Load(); snap != nil && time.Since(snap.at) <= 2*l.cfg.Heartbeat {
			return snap.list, true
		}
	}
	return nil, false
}

func (l *RelayLink) runBlockersRefresher(ctx context.Context, done <-chan struct{}) {
	state := l.diagLink.Load()
	if state == nil {
		return
	}
	ticker := time.NewTicker(max(time.Nanosecond, l.cfg.Heartbeat/2))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		default:
		}
		if l.blockersRefreshing.CompareAndSwap(false, true) {
			at := time.Now()
			list := l.upgradeBlockers()
			state.blockers.Store(&blockerSnap{at: at, list: list})
			l.blockersRefreshing.Store(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

// upgradeBusy 报告本机此刻是否有事项拦着自更新（升级避让门判据）。active 是 upgradeBlockers 的编号形态。
func (l *RelayLink) upgradeBusy() (busy bool, active []string) {
	for _, b := range l.upgradeBlockers() {
		if b.JobID != "" {
			active = append(active, b.JobID)
		} else {
			active = append(active, b.SessionID)
		}
	}
	return len(active) > 0, active
}

// armDefer 落地一次避让：持久化 marker（cap 计时锚点）+ 记 pending + 上报 deferred
// / imminent。active 为空（确认门路径未带）时现查一次补全，让 relay 状态如实。
func (l *RelayLink) armDefer(cmd wire.DaemonUpgrade, dir string, active []string) {
	now := time.Now()
	family := release.Baseline(cmd.TargetVersion)

	// 计时锚点：同族 + 未陈旧 → 保留首次避让时刻（cap 计时延续，systemd 重启不重置）；换族 / 陈旧 → 新锚点
	// （[C.2]：不继承无关 / 久悬 marker 已耗的 cap，防瞬时无宽限强杀）。
	first := now.Unix()
	if m, ok, _ := selfupdate.ReadDeferMarker(dir); ok && m.Family == family && !l.markerStaleAt(m, now) {
		first = m.FirstDeferredAtUnix
	}
	eff := effMaxDeferSeconds(cmd) // 持久化有效 cap 秒数（重启 re-arm 沿用；0=用 daemon 默认）
	if e := selfupdate.WriteDeferMarker(dir, selfupdate.DeferMarker{
		RunID: cmd.RunID, ExpiresAt: cmd.ExpiresAt,
		Target:              cmd.TargetVersion,
		Family:              family,
		MaxDeferSeconds:     eff,
		FirstDeferredAtUnix: first,
		WrittenAtUnix:       now.Unix(),
	}); e != nil {
		l.log.Warn("自更新：写避让 marker 失败（cap 计时可能因重启重置）", zap.Error(e))
	}

	l.upgradeMu.Lock()
	c := cmd
	l.setPendingUpgradeLocked(&c, time.Time{})
	l.upgradeMu.Unlock()
	l.armUpgradeDeadline(cmd)

	if active == nil {
		_, active = l.upgradeBusy()
	}
	l.reportUpgradePhase(cmd, deferPhaseDeferred, wire.UpgradeLevelInfo, wire.UpgradeEventDeferredActiveSession,
		fmt.Sprintf("target=%s active=%v", cmd.TargetVersion, active))

	// 进入宽限窗即报 imminent（[C.5]）：距 cap 剩 UpgradeGrace 时预告，用户可主动提前结束会话让升级落地。
	capDur := l.capDuration(cmd, eff)
	if remaining := capDur - now.Sub(time.Unix(first, 0)); remaining <= l.cfg.UpgradeGrace && remaining > 0 {
		l.reportUpgradePhase(cmd, deferPhaseImminent, wire.UpgradeLevelInfo, wire.UpgradeEventImminent,
			fmt.Sprintf("target=%s remainingSec=%d", cmd.TargetVersion, int(remaining.Seconds())))
	}
}

// reportForced 上报 upgrade-forced（每 target 一次）。
func (l *RelayLink) reportForced(cmd wire.DaemonUpgrade, reason string) {
	l.reportUpgradePhase(cmd, deferPhaseForced, wire.UpgradeLevelInfo, wire.UpgradeEventForced,
		fmt.Sprintf("target=%s reason=%s graceSec=%d", cmd.TargetVersion, reason, int(l.forcedGrace().Seconds())))
}

// reportUpgradePhase 上报一次升级生命周期事件（单调阶段去重：每 target 每阶段只报一次）。
// 走既有 upgradeAudit（本地 log + 上行 relay），可见性靠 relay 状态而非静默避让。
func (l *RelayLink) reportUpgradePhase(cmd wire.DaemonUpgrade, phase int, level, event, detail string) {
	target := cmd.TargetVersion
	l.upgradeMu.Lock()
	if l.deferPhase == nil {
		l.deferPhase = make(map[string]int)
	}
	if l.deferPhase[target] >= phase {
		l.upgradeMu.Unlock()
		return
	}
	l.deferPhase[target] = phase
	l.upgradeMu.Unlock()
	l.upgradeStatus(cmd, level, event, detail)
}

// clearDeferState 清避让态（升级落地 / 目标终态 / 取消时调）：清 marker + pending + 上报去重表。
func (l *RelayLink) clearDeferState(dir string) {
	if e := selfupdate.ClearDeferMarker(dir); e != nil {
		l.log.Warn("自更新：清避让 marker 失败", zap.Error(e))
	}
	l.upgradeMu.Lock()
	l.setPendingUpgradeLocked(nil, time.Time{})
	l.deferPhase = nil
	l.upgradeMu.Unlock()
}

// cancelDeferredUpgrade 处理 relay 取消帧（[C.2]）：清 marker + pending + 上报去重表，停避让重试。
func (l *RelayLink) cancelDeferredUpgrade(cmd wire.DaemonUpgrade) {
	if exe, err := os.Executable(); err == nil {
		_ = selfupdate.ClearDeferMarker(filepath.Dir(exe))
	}
	l.upgradeMu.Lock()
	l.setPendingUpgradeLocked(nil, time.Time{})
	l.deferPhase = nil
	l.upgradeMu.Unlock()
	l.log.Info("自更新：收到取消帧，清避让 pending + marker（防陈旧计时误强杀无关升级）",
		zap.String("target", cmd.TargetVersion))
}

// retryPendingUpgrade 复检并重试当前 pending 避让升级（轮询 tick / 会话关闭回调调）。
// 无 pending 直接返回；有则经 handleUpgrade（过在途闩）重跑一次尝试——已空闲则落地，仍忙则续避让 + 计时延续。
func (l *RelayLink) retryPendingUpgrade() {
	l.upgradeMu.Lock()
	var cmd *wire.DaemonUpgrade
	if l.pendingUpgrade != nil {
		c := *l.pendingUpgrade
		cmd = &c
	}
	l.upgradeMu.Unlock()
	if cmd != nil {
		l.handleUpgradeCommand(*cmd, true)
	}
}

// deferPollLoop 定时复检 pending 避让升级（daemon 生命周期常驻）。无 pending 时空转
// （negligible）；有则重试。relay 通常只在(重)连时下发、不轮询——稳定长连的忙机靠本轮询自己等到空闲落地。
func (l *RelayLink) deferPollLoop(ctx context.Context) {
	poll := l.cfg.UpgradeDeferPoll
	if poll <= 0 {
		poll = 5 * time.Minute
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.retryPendingUpgrade()
		}
	}
}

// ArmDeferredUpgradeFromMarker 在 daemon 启动时据持久化 marker 重新武装避让：systemd 可能
// 在避让途中重启（RestartSec=5），只靠内存计时会被重置、cap 永不触发。陈旧 marker（daemon 长离线 / 目标已换）
// 直接清掉、重新开始计时（[C.2]：不据陈旧计时瞬时强杀）；否则设为 pending，reconnect 下发 / 轮询会据 marker 的
// FirstDeferredAt 判 cap（计时延续）。main 在 RestoreSessions 之后、Run 之前调。
func (l *RelayLink) ArmDeferredUpgradeFromMarker() {
	executable := os.Executable
	if l.upgradeExe != nil {
		executable = l.upgradeExe
	}
	exe, err := executable()
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	m, ok, _ := selfupdate.ReadDeferMarker(dir)
	if !ok {
		return
	}
	if l.markerStaleAt(m, time.Now()) {
		_ = selfupdate.ClearDeferMarker(dir)
		l.log.Info("自更新：启动发现陈旧避让 marker，已清（防陈旧计时误强杀无关升级）", zap.String("target", m.Target))
		return
	}
	c := wire.DaemonUpgrade{TargetVersion: m.Target, RunID: m.RunID, ExpiresAt: m.ExpiresAt}
	if m.MaxDeferSeconds > 0 {
		v := m.MaxDeferSeconds
		c.MaxDeferSeconds = &v
	}
	l.upgradeMu.Lock()
	if c.RunID != "" {
		if err := l.loadUpgradeRunsLocked(); err != nil {
			l.upgradeMu.Unlock()
			l.log.Warn("无法读取更新记录，不恢复等待", zap.Error(err))
			return
		}
		if last, ok := l.upgradeRuns[c.RunID]; ok {
			switch last.Event {
			case "received", wire.UpgradeEventDeferredActiveSession, wire.UpgradeEventImminent, wire.UpgradeEventForced, "download-retry-wait":
			default:
				l.upgradeMu.Unlock()
				_ = selfupdate.ClearDeferMarker(dir)
				return
			}
		}
	}
	l.setPendingUpgradeLocked(&c, time.Time{})
	l.upgradeRunID = c.RunID
	if c.RunID != "" {
		if l.upgradeRuns == nil {
			l.upgradeRuns = make(map[string]wire.DaemonUpgradeStatus)
		}
		if _, ok := l.upgradeRuns[c.RunID]; !ok {
			l.upgradeRuns[c.RunID] = wire.DaemonUpgradeStatus{RunID: c.RunID, TargetVersion: c.TargetVersion, Event: wire.UpgradeEventDeferredActiveSession, Level: wire.UpgradeLevelInfo}
		}
	}
	l.upgradeMu.Unlock()
	l.armUpgradeDeadline(c)
	l.log.Info("自更新：启动据持久化 marker 重新武装避让（cap 计时延续，systemd 重启不重置）",
		zap.String("target", m.Target), zap.Int64("firstDeferredAtUnix", m.FirstDeferredAtUnix))
}

// ── 计时 / 陈旧 helper ─────────────────────────────────────────────────────────

// graceSleep 睡 d，尊重 ctx 取消（返回 false = ctx 取消，别在退出路径上继续强杀会话）。d<=0 立即返回 true。
func (l *RelayLink) graceSleep(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	if l.ctx == nil { // 单测可不带 ctx
		time.Sleep(d)
		return true
	}
	select {
	case <-l.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// forcedGrace 返回强制路径短宽限（cfg 未设时回落 60s，决策 #4）。
func (l *RelayLink) forcedGrace() time.Duration {
	if l.cfg.UpgradeForcedGrace > 0 {
		return l.cfg.UpgradeForcedGrace
	}
	return 60 * time.Second
}

// capDuration 算本次避让的有效上限时长：cmd 显式 MaxDeferSeconds>0 优先；否则 marker 持久化的（重启 re-arm）；
// 都没有 → cfg.UpgradeMaxDefer 默认。
func (l *RelayLink) capDuration(cmd wire.DaemonUpgrade, markerMaxDeferSec int) time.Duration {
	if cmd.MaxDeferSeconds != nil && *cmd.MaxDeferSeconds > 0 {
		return time.Duration(*cmd.MaxDeferSeconds) * time.Second
	}
	if markerMaxDeferSec > 0 {
		return time.Duration(markerMaxDeferSec) * time.Second
	}
	return l.cfg.UpgradeMaxDefer
}

// elapsedSinceFirstDefer 首次避让至今的时长（cap 判据）。
func (l *RelayLink) elapsedSinceFirstDefer(m selfupdate.DeferMarker) time.Duration {
	return time.Since(time.Unix(m.FirstDeferredAtUnix, 0))
}

// sameFamily 判 marker 与 cmd 是否同一目标族（基线 SemVer）——换族 = 无关新升级，不继承旧计时（[C.2]）。
func (l *RelayLink) sameFamily(m selfupdate.DeferMarker, cmd wire.DaemonUpgrade) bool {
	return m.Family != "" && m.Family == release.Baseline(cmd.TargetVersion)
}

// deferMarkerMaxAge 是 marker「多久没刷新即视作陈旧」的上限（[C.2]）。活跃避让每轮询刷新 WrittenAt → 永不陈旧；
// 避让停了（daemon 长离线 / relay 停发 / 目标换）超此即过期，防陈旧计时误强杀。取 max(3×轮询, 1h)。
func (l *RelayLink) deferMarkerMaxAge() time.Duration {
	d := 3 * l.cfg.UpgradeDeferPoll
	if d < time.Hour {
		d = time.Hour
	}
	return d
}

// markerStaleAt 判 marker 是否陈旧（最近一次写距 now 超 deferMarkerMaxAge）。
func (l *RelayLink) markerStaleAt(m selfupdate.DeferMarker, now time.Time) bool {
	return now.Sub(time.Unix(m.WrittenAtUnix, 0)) > l.deferMarkerMaxAge()
}

// effMaxDeferSeconds 取本次避让要持久化的有效 cap 秒数：cmd 显式 MaxDeferSeconds>0 用之，否则 0（= daemon 默认）。
// MaxDeferSeconds==0 是「不避让」（走 forced，永不到 armDefer），故这里只会持久化 >0 或 0（默认）。
func effMaxDeferSeconds(cmd wire.DaemonUpgrade) int {
	if cmd.MaxDeferSeconds != nil && *cmd.MaxDeferSeconds > 0 {
		return *cmd.MaxDeferSeconds
	}
	return 0
}

// Invalid nonempty deadlines fail closed; legacy commands may omit the field.
func upgradeExpired(cmd wire.DaemonUpgrade, now time.Time) bool {
	if cmd.ExpiresAt == "" {
		return false
	}
	deadline, err := time.Parse(time.RFC3339Nano, cmd.ExpiresAt)
	return err != nil || !now.Before(deadline)
}

func (l *RelayLink) emitUpgradeStatus(st wire.DaemonUpgradeStatus) {
	if f, err := wire.NewFrame(wire.TypeDaemonUpgradeStatus, st); err == nil {
		l.emit(f)
	}
}
func (l *RelayLink) upgradeStatus(cmd wire.DaemonUpgrade, level, event, detail string) {
	st := wire.DaemonUpgradeStatus{RunID: cmd.RunID, TargetVersion: cmd.TargetVersion, Level: level, Event: event, Detail: detail}
	if cmd.RunID != "" {
		l.upgradeMu.Lock()
		if l.upgradeRuns == nil {
			l.upgradeRuns = make(map[string]wire.DaemonUpgradeStatus)
		}
		l.upgradeRuns[cmd.RunID] = st
		if err := l.saveUpgradeRunsLocked(); err != nil && l.log != nil {
			l.log.Warn("保存更新结果失败", zap.Error(err))
		}
		l.upgradeMu.Unlock()
	}
	l.emitUpgradeStatus(st)
}
func (l *RelayLink) expireUpgrade(cmd wire.DaemonUpgrade) {
	l.upgradeMu.Lock()
	if l.pendingUpgrade != nil && l.pendingUpgrade.RunID == cmd.RunID && l.pendingUpgrade.TargetVersion == cmd.TargetVersion {
		l.setPendingUpgradeLocked(nil, time.Time{})
	}
	l.upgradeMu.Unlock()
	l.upgradeStatus(cmd, wire.UpgradeLevelWarn, "expired", "")
}
func (l *RelayLink) armUpgradeDeadline(cmd wire.DaemonUpgrade) {
	if cmd.ExpiresAt == "" {
		return
	}
	deadline, err := time.Parse(time.RFC3339Nano, cmd.ExpiresAt)
	if err != nil {
		l.expireUpgrade(cmd)
		return
	}
	go func() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		var done <-chan struct{}
		if l.ctx != nil {
			done = l.ctx.Done()
		}
		select {
		case <-done:
			return
		case <-timer.C:
		}
		l.upgradeMu.Lock()
		pending := l.pendingUpgrade != nil && l.pendingUpgrade.RunID == cmd.RunID && l.pendingUpgrade.TargetVersion == cmd.TargetVersion && l.pendingUpgrade.ExpiresAt == cmd.ExpiresAt
		l.upgradeMu.Unlock()
		if pending {
			l.retryPendingUpgrade()
		}
	}()
}
func (l *RelayLink) upgradeGraceSleep(cmd wire.DaemonUpgrade, d time.Duration) bool {
	if cmd.ExpiresAt != "" {
		deadline, err := time.Parse(time.RFC3339Nano, cmd.ExpiresAt)
		if err != nil {
			return false
		}
		if remain := time.Until(deadline); remain < d {
			d = remain
		}
	}
	if d <= 0 {
		return !upgradeExpired(cmd, time.Now())
	}
	// poll-ok: 这是强制升级前给用户保存的固定宽限窗口（上限为命令过期时刻），到点语义不是轮询；主信号是 ctx 取消与命令过期。
	return l.graceSleep(d) && !upgradeExpired(cmd, time.Now())
}

type upgradeRunLedger struct {
	LastRunID string                              `json:"lastRunId"`
	Results   map[string]wire.DaemonUpgradeStatus `json:"results"`
}

func (l *RelayLink) upgradeLedgerPath() (string, error) {
	executable := os.Executable
	if l.upgradeExe != nil {
		executable = l.upgradeExe
	}
	exe, err := executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "kite-update-runs.json"), nil
}

// Calls hold upgradeMu. Interrupted runs retain their identity for subsequent requests.
func (l *RelayLink) loadUpgradeRunsLocked() error {
	if l.upgradeRunsLoaded {
		return nil
	}
	path, err := l.upgradeLedgerPath()
	if err != nil {
		return err
	}
	raw, readErr := os.ReadFile(path)
	ledger := upgradeRunLedger{Results: make(map[string]wire.DaemonUpgradeStatus)}
	if !os.IsNotExist(readErr) {
		err := readErr
		if err == nil {
			err = json.Unmarshal(raw, &ledger)
			if err == nil && ledger.Results == nil {
				err = fmt.Errorf("invalid update run ledger")
			}
		}
		if err != nil {
			info, statErr := os.Lstat(path)
			if statErr != nil {
				return statErr
			}
			if !info.Mode().IsRegular() {
				return err
			}
			backup := path + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
			if renameErr := os.Rename(path, backup); renameErr != nil {
				return renameErr
			}
			l.log.Warn("更新运行记录已重建", zap.String("backup", backup), zap.Error(err))
			ledger = upgradeRunLedger{Results: make(map[string]wire.DaemonUpgradeStatus)}
		}
	}
	l.upgradeRuns = ledger.Results
	l.upgradeRunID = ledger.LastRunID
	// This first load is the process start. Runs that no installation of this process
	// carries become lost; an imminent or forced run whose defer marker is still current is
	// re-armed by ArmDeferredUpgradeFromMarker instead, keeping its run and its cap timer.
	rearmed := l.currentDeferMarkerRunID(filepath.Dir(path))
	changed := false
	for id, status := range l.upgradeRuns {
		switch status.Event {
		case "received", wire.UpgradeEventImminent, wire.UpgradeEventForced:
			if id == rearmed && status.Event != "received" {
				continue
			}
			status.Event = "lost"
			status.Level = wire.UpgradeLevelWarn
			status.Detail = ""
			l.upgradeRuns[id] = status
			changed = true
		}
	}
	if changed {
		if err := l.saveUpgradeRunsLocked(); err != nil {
			return err
		}
	}
	l.upgradeRunsLoaded = true
	return nil
}
func (l *RelayLink) currentDeferMarkerRunID(dir string) string {
	m, ok, _ := selfupdate.ReadDeferMarker(dir)
	if !ok || l.markerStaleAt(m, time.Now()) {
		return ""
	}
	return m.RunID
}

func (l *RelayLink) saveUpgradeRunsLocked() error {
	path, err := l.upgradeLedgerPath()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(upgradeRunLedger{LastRunID: l.upgradeRunID, Results: l.upgradeRuns})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".kite-update-runs-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
