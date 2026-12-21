package daemon

import (
	"slices"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// watch_upgrade.go —— 托管观察与自更新的接线。
//
// ① 还活着的观察和活跃会话一样拦住自更新（避让门）；
// ② 自更新决定落地、替换二进制之前关门：新的观察一律回 daemon_restarting（确未执行）；
// ③ 退出之前把还在跑的观察打断并写出「被打断」结局（落盘后才放行退出），下次启动补报；
// ④ 升级没有落地就开门，观察照常受理。

// watchUpgradeDrainWait 是自更新退出前，等在跑的观察写完「被打断」结局的上限。
const watchUpgradeDrainWait = 15 * time.Second

// withWatchBlockers 把还活着的观察并进拦住自更新的清单（按它所属的会话去重）。
func (l *RelayLink) withWatchBlockers(out []wire.UpgradeBlocker) []wire.UpgradeBlocker {
	m := l.watchMgr.Load()
	if m == nil {
		return out
	}
	for _, r := range m.liveRuns() {
		sid := r.start.SessionID
		if sid != "" && !slices.ContainsFunc(out, func(b wire.UpgradeBlocker) bool { return b.SessionID == sid }) {
			out = append(out, wire.UpgradeBlocker{SessionID: sid, Reason: wire.UpgradeBlockerActive})
		}
	}
	return out
}

// upgradeGateClose 在自更新替换二进制之前关门：与重启同一道门，关门后新的远程工作（含观察）回 daemon_restarting。
func (l *RelayLink) upgradeGateClose() {
	l.remoteWorkMu.Lock()
	l.remoteRestartGate = true
	l.remoteWorkMu.Unlock()
	if m := l.watchMgr.Load(); m != nil {
		m.gateClosed(time.Now())
	}
}

// upgradeGateOpen 在升级没有落地时开门。重启与升级互斥（重启在升级在途时被拒），所以这道门只会是升级自己关的。
func (l *RelayLink) upgradeGateOpen() {
	l.remoteWorkMu.Lock()
	l.remoteRestartGate = false
	l.remoteWorkMu.Unlock()
	if m := l.watchMgr.Load(); m != nil {
		m.gateOpened()
	}
}

// drainWatchesForUpgrade 在替换完成、退出之前调（门已由 commit 关上）：把还在跑的观察立即打断，
// 等它们的结局写进本机日志（publish 同步落盘），最多等 watchUpgradeDrainWait。
func (l *RelayLink) drainWatchesForUpgrade() {
	m := l.watchMgr.Load()
	if m == nil {
		return
	}
	for _, r := range m.liveRuns() {
		r.setDrain(time.Now())
	}
	limit := time.NewTimer(watchUpgradeDrainWait)
	defer limit.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var canceled <-chan struct{}
	if l.ctx != nil {
		canceled = l.ctx.Done()
	}
	for len(m.liveRuns()) > 0 {
		select {
		case <-tick.C:
		case <-limit.C:
			return
		case <-canceled:
			return
		}
	}
}
