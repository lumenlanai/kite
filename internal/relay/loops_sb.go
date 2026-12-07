package relay

import (
	"context"
)

func init() {
	registerLoop("sb", "runJourneyRetention", loopPhase("main.runJourneyRetention"), func(ctx context.Context, a *App) { a.runJourneyRetention(ctx) })
	registerLoop("sb", "runStorageProducer", loopPhase("main.runStorageProducer"), func(ctx context.Context, a *App) {
		if a.storage == nil {
			return
		}
		if a.storage.startExtraJobs != nil {
			go a.storage.startExtraJobs(ctx)
		}
		go a.startSBJob(ctx, "sb.storage.refs", nil)
		a.startSBJob(ctx, "sb.storage.files", nil)
	})
	registerLoop("sb", "runReleaseGate", loopPhase("main.runReleaseGate"), func(ctx context.Context, a *App) { a.runReleaseGate(ctx) })
	registerLoop("sb", "runUpgradeShutdownSweeper", loopPhase("main.runUpgradeShutdownSweeper"), func(ctx context.Context, a *App) { a.startSBJob(ctx, "sb.machine.upgrade_shutdown", nil) })
	registerLoop("sb", "runSessionHydrationRecovery", loopPhase("main.runSessionHydrationRecovery"), func(ctx context.Context, a *App) { a.runSessionHydrationRecovery(ctx) })
	registerLoop("sb", "runMemberFollowups", loopPhase("main.runMemberFollowups"), func(ctx context.Context, a *App) { a.runMemberFollowups(ctx) })
	registerLoop("sb", "runUpgradeWaiting", loopPhase("main.runUpgradeWaiting"), func(ctx context.Context, a *App) { a.runUpgradeWaiting(ctx) })
	registerLoop("sb", "runMachineOfflineRecoveries", loopPhase("main.runMachineOfflineRecoveries"), func(ctx context.Context, a *App) { a.runMachineOfflineRecoveries(ctx) })
	registerLoop("sb", "runStaleSweeper", loopPhase("main.runStaleSweeper"), func(ctx context.Context, a *App) { a.runStaleSweeper(ctx) })
	registerLoop("sb", "runActionClaimCoordinator", loopPhase("main.runActionClaimCoordinator"), func(ctx context.Context, a *App) { a.runActionClaimCoordinator(ctx) })
	registerLoop("sb", "runActionQuotaPauseCoordinator", loopPhase("main.runActionQuotaPauseCoordinator"), func(ctx context.Context, a *App) { a.runActionQuotaPauseCoordinator(ctx) })
	registerLoop("sb", "runActionQuotaPoolRefresher", loopPhase("main.runActionQuotaPoolRefresher"), func(ctx context.Context, a *App) { a.runActionQuotaPoolRefresher(ctx) })
	registerLoop("sb", "runRetentionSweeper", loopPhase("main.runRetentionSweeper"), func(ctx context.Context, a *App) { a.runRetentionSweeper(ctx, a.retentionAudit, a.retentionEvents) })
	registerLoop("sb", "runFileXferSweeper", loopPhase("main.runFileXferSweeper"), func(ctx context.Context, a *App) { a.runFileXferSweeper(ctx) })
	registerLoop("sb", "runMemoryCadenceWorker", loopPhase("main.runMemoryCadenceWorker"), func(ctx context.Context, a *App) { a.runMemoryCadenceWorker(ctx) })
	registerLoop("sb", "runShareExpirySweeper", loopPhase("main.runShareExpirySweeper"), func(ctx context.Context, a *App) { a.runShareExpirySweeper(ctx) })
	registerLoop("sb", "runNotifyRetentionSweeper", loopPhase("main.runNotifyRetentionSweeper"), func(ctx context.Context, a *App) { a.runNotifyRetentionSweeper(ctx) })
	registerLoop("sb", "runAgentSayHiScheduler", loopPhase("main.runAgentSayHiScheduler"), func(ctx context.Context, a *App) { a.runAgentSayHiScheduler(ctx) })
	registerLoop("sb", "opsReporter.Start", loopPhase("main.opsReporter.Start"), func(ctx context.Context, a *App) { a.startReport(ctx, "ops") })
	registerLoop("sb", "usageReporter.Start", loopPhase("main.usageReporter.Start"), func(ctx context.Context, a *App) { a.startReport(ctx, "usage") })
	registerLoop("sb", "auditReporter.Start", loopPhase("main.auditReporter.Start"), func(ctx context.Context, a *App) { a.startReport(ctx, "audit") })
	registerLoop("sb", "excReporter.Start", loopPhase("main.excReporter.Start"), func(ctx context.Context, a *App) { a.startReport(ctx, "exception") })
	registerLoop("sb", "runTunnelSweeper", loopPhase("main.runTunnelSweeper"), func(ctx context.Context, a *App) { a.runTunnelSweeper(ctx) })
}
func (a *App) runStaleSweeper(ctx context.Context) {
	go a.startSBJob(ctx, "sb.machine.zombie_tokens", nil)
	a.startSBJob(ctx, "sb.machine.stale", nil)
}

// sweepStaleAndReap 跑一轮：① SweepStale 把超心跳超时的在线机标离线；② grace 后把离线机在跑会话标
// 「挂起·可重连」（[修 #13]，非立刻 Done，web 显「离线·重连中」）；③ 挂起超 SuspendTTL 仍不回才真
// Done(machine_offline) 收尸。daemon 在 grace/TTL 窗口内回来即经 reconcile / 重挂 session.started 复活。
//
// 统一处理两类离线机：心跳超时（machine 不可达）与干净断开（daemon 进程退出 / 网关重置）。判据是**陈旧度**
// （!Online && LastSeen 超 timeout），不看 hub 是否还挂着连接：连接期 daemon 每个心跳帧都刷新 LastSeen
// （≤Heartbeat 间隔，远小于 timeout），故活跃机永不陈旧；daemon 重连必跑 registry.Connect 置 Online=true
// 并刷新 LastSeen → 自动被排除（grace = timeout，留出网络抖动续接窗口）。
// 这是「僵死会话删不掉」的根因修复——干净断开后会话不会再被 daemon 复位 Running，过去无人收尸
// （SweepStale 只扫在线机、断开机已 Online=false 永不命中）→ 永久 Running=true → DELETE 命中 409 删不掉。
func (a *App) runRetentionSweeper(ctx context.Context, ap pruner, ep eventPruner) {
	if a.cfg.RetentionSweepInterval <= 0 {
		return
	}
	a.retentionAudit, a.retentionEvents = ap, ep
	for _, name := range []string{"sb.retention.derived", "sb.retention.commands", "sb.retention.audit", "sb.retention.events"} {
		go a.startSBJob(ctx, name, nil)
	}
	<-ctx.Done()
}

// newLogger 据环境构建 zap logger。
