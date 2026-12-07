package relay

import (
	"sync"
	"time"
)

// ── 疑似双实例探测（同机双 daemon 连接会反复互相替换）──────────
//
// 信号 = **活连接被替换**的频率：hub.addDaemon 返回 prev != nil 才计数（正常断线重连 prev 已被
// 断开清理、不计）。健康机器不会 90s 内 3 次顶掉一条活连接——达到阈值即「疑似双实例」：
// 审计告警（hold 窗口内去重，不刷屏）+ 机群视图琥珀徽标提示。此前互踢上下线被审计守门「静音」
// （ws_daemon 防刷屏），反而掩盖了双实例信号——本探测把它转成显式告警。

const (
	dualWindow    = 90 * time.Second // 替换计数窗口
	dualThreshold = 3                // 窗口内活连接被替换次数阈值
	dualHold      = 10 * time.Minute // 疑似标记保持 + 审计去重窗口
)

type dualTracker struct {
	mu        sync.Mutex
	repl      map[string][]time.Time // machineID → 近窗替换时刻
	flaggedAt map[string]time.Time   // machineID → 最近一次判定「疑似」时刻
}

func newDualTracker() *dualTracker {
	return &dualTracker{repl: make(map[string][]time.Time), flaggedAt: make(map[string]time.Time)}
}

// noteReplace 记录一次「活连接被替换」。返回：
//   - suspect：当前是否处于疑似双实例状态（含刚触发）；
//   - alert：本次是否应落审计告警（阈值达成且距上次告警超 dualHold —— 去重防刷屏）。
func (t *dualTracker) noteReplace(machineID string, now time.Time) (suspect, alert bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.repl[machineID][:0]
	for _, ts := range t.repl[machineID] {
		if now.Sub(ts) <= dualWindow {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	t.repl[machineID] = kept
	if len(kept) < dualThreshold {
		return t.suspectLocked(machineID, now), false
	}
	last, had := t.flaggedAt[machineID]
	t.flaggedAt[machineID] = now
	return true, !had || now.Sub(last) > dualHold
}

// suspect 报告某机当前是否仍处于疑似双实例状态（最近 dualHold 内判定过）。
func (t *dualTracker) suspect(machineID string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.suspectLocked(machineID, now)
}

func (t *dualTracker) suspectLocked(machineID string, now time.Time) bool {
	last, ok := t.flaggedAt[machineID]
	return ok && now.Sub(last) <= dualHold
}

// ── 升级下发的单机退避──────────────────────────────────────────
//
// 现状：maybeDispatchUpgrade 每次 hello 都跑——双实例每 ~30s 互顶重连 = 每 ~30s 重发升级 + 重记
// AuditDaemonUpgrade（hot-kind 告警无限流）→ 刷屏。同 (machine,target) 近窗内已下发过 → 静默跳过。

const upgradeDispatchBackoff = 10 * time.Minute

type dispatchBackoff struct {
	mu   sync.Mutex
	last map[string]time.Time // machineID+"\x00"+target → 上次下发时刻
}

func newDispatchBackoff() *dispatchBackoff {
	return &dispatchBackoff{last: make(map[string]time.Time)}
}

// ready only checks the recent-send window. sendUpgradeForceLocked records the
// send after enqueue succeeds, so a disconnect cannot consume the retry budget.
func (b *dispatchBackoff) ready(machineID, target string, now time.Time) bool {
	key := machineID + "\x00" + target
	b.mu.Lock()
	defer b.mu.Unlock()
	if ts, ok := b.last[key]; ok && now.Sub(ts) < upgradeDispatchBackoff {
		return false
	}
	return true
}

func (b *dispatchBackoff) mark(machineID, target string, now time.Time) {
	key := machineID + "\x00" + target
	b.mu.Lock()
	b.last[key] = now
	b.mu.Unlock()
}

func (b *dispatchBackoff) remaining(machineID, target string, now time.Time) time.Duration {
	key := machineID + "\x00" + target
	b.mu.Lock()
	defer b.mu.Unlock()
	last, ok := b.last[key]
	if !ok || now.Sub(last) >= upgradeDispatchBackoff {
		return 0
	}
	return upgradeDispatchBackoff - now.Sub(last)
}
