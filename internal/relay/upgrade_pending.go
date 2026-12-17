package relay

import "github.com/lumenlanai/kite/lib/release"

// upgradePendingTargetFor 算「这台机器该升而未升」时的目标版本，空串 = 没有待落地的升级。
//
// 自更新对有活跃会话的机器一直避让，这是对的——不强退用户会话是红线。错的是**避让全程不可见**：
// daemon 上报的 deferred 事件被映射成空徽标，机群里只剩一个旧版本号，用户看不出「有更新正在等这台
// 机器空下来」。于是主力开发机连续三轮开窗全被跳过、落后五个版本，而修好的东西到不了那台机器，
// 用户在旧版上反复复现已修的毛病，还以为是修法无效。
//
// 判据与 maybeDispatchUpgradeLocked 的下发守门保持同口径，只是不带 hello（快照没有它）：
//   - 自更新总开关关着 / 目标未配 → 空（relay 本来就不会推，说「有更新在等」就是骗人）；
//   - 目标版本被 halt（多机报失败已暂停下发）→ 空（同上，它现在不会推给任何机器）；
//   - 正式版比基线，RC 比完整构建标识（buildRef，没有时用上报版本，与下发路径同口径）；
//     内含防降级，版本串比不出来（dev 构建、非法 tag）
//     一律返回空——保守不显，绝不对着一台其实不会被推的机器喊「有更新」。
//
// 少一道守门（daemon 是否声明 autoupdate 能力）：那要 hello，而快照拿不到。后果是极旧的 daemon
// 会被显示「有更新在等」，而它其实只能手动装——这条路径下用户看到的提示仍然成立（确实该升级），
// 点「现在升级」时 relay 侧会照常拒绝并给出原因，不会静默假装成功。
func (a *App) upgradePendingTargetFor(m *Machine) string {
	if m == nil || !a.releaseHooks().RolloutOpen() {
		return ""
	}
	target := a.targetVersionFor(m.ID)
	if target == "" || a.rollout.isHalted(target) {
		return ""
	}
	need, err := a.daemonNeedsUpgrade(m, target)
	if err != nil || !need {
		return ""
	}
	return target
}

func (a *App) manualPendingTargetFor(m *Machine) string {
	if m == nil {
		return ""
	}
	target := a.manualTargetFor(m.ID)
	if target == "" || a.rollout.isHalted(target) {
		return ""
	}
	need, err := a.daemonNeedsUpgrade(m, target)
	if err != nil || !need {
		return ""
	}
	return target
}

// daemonNeedsUpgrade is the single "below target" check for every reader. The current
// connection's own reported version wins: the registry may still hold the version a
// replaced connection wrote late.
func (a *App) daemonNeedsUpgrade(m *Machine, target string) (bool, error) {
	if a.hub != nil {
		if conn, online := a.hub.DaemonConn(m.ID); online && conn.upgradeVersion != "" {
			return release.NeedsUpgrade(release.Baseline(conn.upgradeVersion), conn.upgradeBuildID, target)
		}
	}
	return machineNeedsUpgrade(m, target)
}

func machineNeedsUpgrade(m *Machine, target string) (bool, error) {
	return release.NeedsUpgrade(release.Baseline(m.DaemonVersion), buildIDOf(m.DaemonVersion, m.DaemonBuildRef), target)
}
