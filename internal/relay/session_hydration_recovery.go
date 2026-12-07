package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// sessionHydrationRetryInterval 是启动回填失败后重试补齐的间隔。测试里会调小。
var sessionHydrationRetryInterval = 30 * time.Second

// runSessionHydrationRecovery 在启动回填失败后定时重试补齐会话清点（REVIEW-KITE-1345 -2）。
//
// 清点不完整时，行动领队结算扫描与空行动收尾都不会把"会话库里没有"当成"已结束"，只是暂停修复；
// 这里保证它们不会因为一次回填失败就永久失去修复能力：库恢复后补齐，下一轮扫描自动接上。
// 回填本来就成功（或没有持久层）时立即返回。
func (a *App) runSessionHydrationRecovery(ctx context.Context) {
	if a.sessions == nil || a.sessions.HydrationReady() {
		return
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go a.startSBJob(work, "sb.session.hydration", nil)
	select {
	case <-ctx.Done():
	case <-a.hydrationDoneSB:
	}

}

// convergeRecoveredDaemonEnds 给补回填时按 daemon 报告落了终态的会话补上与 hello 对账相同的终态收敛
// （历史终态行、通知；REVIEW-KITE-1345 -2）。终态本身已在 RecoverHydration 里写穿，这里失败只记日志，
// 由终态收敛的定期对账重试。
func (a *App) convergeRecoveredDaemonEnds() {
	for _, sid := range a.sessions.TakeRecoveredDaemonEnds() {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, "ended_no_resume",
			"会话已结束（接入端无法续接上下文）", notifySessionOwner)
		cancel()
		unlockLifecycle()
		if err != nil {
			a.log.Error("relay: 补回填落下的 ended_no_resume 终态收敛失败，等待对账重试",
				zap.String("session", sid), zap.Error(err))
			continue
		}
		a.log.Info("kite-relay: 补回填保留了 daemon 在清点不完整期间报告的结束事实", zap.String("session", sid))
	}
}
