package daemon

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// upgradeHealthWindow 是自更新后「新版必须稳定存活」的健康窗口：连接熬过它（≥1 次
// 心跳往返）才算「真的活了」。配 launcher MaxLaunchAttempts×RestartSec 的回滚兜底——新版若在窗口内
// 崩溃，标记不被清，launcher 累计崩溃次数到上限即回滚。60s 给足一次心跳周期（默认 45s）+ 余量。
// var（非 const）便于测试调小窗口。
var upgradeHealthWindow = 60 * time.Second

// exeDir 解析 daemon payload 所在目录（launcher exec 本二进制 → os.Executable() 落 payload 目录）。
// 包级变量便于测试替身（指向临时目录），生产即 os.Executable 派生。
var exeDir = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}

// confirmHealthAfterWindow 在连接存活过健康窗口后清自更新标记。
//
// done 在连接 teardown 时关闭。两种结局：
//   - 窗口内 done 关闭（连接挂了）：不清标记、直接返回，下次重连的新 goroutine 再试；
//   - 熬过窗口（连接稳）：CAS 抢「首个确认者」，成功则清 update-pending 标记 + launcher 崩溃计数，
//     等于告诉 launcher「新版健康、别回滚」。稳态（无标记）下 ClearPending 是幂等空操作。
func (l *RelayLink) confirmHealthAfterWindow(done <-chan struct{}) {
	if l.healthConfirmed.Load() {
		return // 本进程已确认过，无需再起计时
	}
	t := time.NewTimer(upgradeHealthWindow)
	defer t.Stop()
	select {
	case <-done:
		return // 连接没熬过窗口：不确认健康，留给下次重连
	case <-t.C:
	}
	if !l.healthConfirmed.CompareAndSwap(false, true) {
		return // 已有连接抢先确认
	}
	if l.clearUpdatePending() {
		// 新版健康：只在这一刻回报一次。帧丢了由 relay 的兜底扫描接住，daemon 不重发、不落标记。
		if f, err := wire.NewFrame(wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{
			Event:         wire.UpgradeEventHealthy,
			TargetVersion: currentReleaseID(),
		}); err == nil {
			l.emit(f)
		}
	}
	ctx := l.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	runtimeConfirmedHealthy(ctx)
}

// localFailedVersions 读本机持久化的已知坏版本名单：hello 上报给 relay，
// 让 relay 据此 halt rollout + 标该机升级状态。取不到 payload 目录则回空（不阻断接入）。
func localFailedVersions() []string {
	dir, err := exeDir()
	if err != nil {
		return nil
	}
	return selfupdate.ReadFailedVersions(dir)
}

// localRollbackReasons 读「坏版本 → 回滚原因」：与名单一起上报，
// 让 relay 能把「已回滚」说成人话。取不到一律回空——原因是诊断信息，缺了不该阻断接入。
func localRollbackReasons() map[string]string {
	dir, err := exeDir()
	if err != nil {
		return nil
	}
	return selfupdate.ReadRollbackReasons(dir)
}

// clearUpdatePending 清 daemon 二进制同目录的 update-pending 标记 + launcher 崩溃计数。
// 同目录即 payload 目录（launcher exec 本二进制，os.Executable() 落 payload 目录）。
// 返回是否走到了「确认健康」这一步（成功清标记，或稳态本来就没有标记）；取路径失败 / 清标记失败返回 false。
func (l *RelayLink) clearUpdatePending() bool {
	dir, err := exeDir()
	if err != nil {
		l.log.Warn("自更新健康确认：取自身路径失败，跳过清标记", zap.Error(err))
		return false
	}
	// 仅在确有标记时才记日志（区分「刚自更新确认成功」与「稳态空操作」）。
	if pending, present, _ := selfupdate.ReadPending(dir); present {
		status, _ := selfupdate.ReadLauncherStatus(dir)
		if err := selfupdate.ClearLegacyRecoveryReason(dir); err != nil {
			l.log.Warn("清理旧恢复原因失败", zap.Error(err))
		}
		status.Reason = ""
		status.VanishedVersion = ""
		status.Evidence = ""
		status.CurrentVersion = pending.ToVersion
		status.OldVersion = pending.FromVersion
		status.OldSHA256 = ""
		if sum, err := selfupdate.FileSHA256(selfupdate.OldPath(dir)); err == nil {
			status.OldSHA256 = sum
		} else {
			l.log.Warn("自更新健康确认：无法计算备份摘要", zap.Error(err))
		}
		if err := selfupdate.WriteLauncherStatus(dir, status); err != nil {
			l.log.Warn("自更新健康确认：无法记录 launcher 状态", zap.Error(err))
		}
		if err := selfupdate.ClearPending(dir); err != nil {
			l.log.Warn("自更新健康确认：清 update-pending 标记失败", zap.Error(err))
			return false
		}
		if err := selfupdate.RemoveFailedVersion(dir, pending.ToVersion); err != nil {
			l.log.Warn("自更新健康确认：清已知坏版本记录失败", zap.Error(err))
		}
		l.log.Info("自更新健康确认：新版稳定存活，已清 update-pending 标记（launcher 不再回滚）",
			zap.String("version", buildOptions.Version))
	} else {
		// 稳态：无标记，确保崩溃计数也清零（防遗留计数影响日后升级判断）。
		_ = selfupdate.ResetAttempts(dir)
	}
	return true
}

func localLauncherRecovery() *wire.LauncherRecovery {
	dir, err := exeDir()
	if err != nil {
		return nil
	}
	s, err := selfupdate.ReadLauncherStatus(dir)
	if err != nil || s.Reason == "" {
		return nil
	}
	return &wire.LauncherRecovery{Reason: s.Reason, VanishedVersion: s.VanishedVersion, Evidence: s.Evidence}
}
