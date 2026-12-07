package relay

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

// TrafficMeter 累计每会话经 relay 中转的 PTY 字节（会员计价底座）：上下行分开，按 session 维度内存实时累计，
// 并记录 session→machine 归属以便 roll-up 成机器 / 账号级（owner 在 flush / 查询时低频解析——热路径不查
// authn.OwnerOf，它是 O(n) 遍历，每个 PTY 帧都查会拖垮转发）。
//
// 计价口径（与 #12 测算口径一致）：**会话逻辑流量**——
//   - 下行 = daemon 上来的 PTY 输出字节（该会话产生、必然要镜像给 web 的数据量）。**不乘 web 订阅者数**：
//     用户不该因自己多开浏览器看同一会话而被重复计费；逻辑数据量比 relay 物理出网更公平。
//   - 上行 = web 输入字节（转发给 daemon）。一般远小于下行。
//
// 本体只管内存累计 + 快照导出；周期 flush 落 MySQL（PR-B）、三级展示（PR-C）在其上接线。
// 并发安全（多 daemonReadLoop / web 读 goroutine 并发写）。
type sessionTraffic struct {
	machineID string
	down      int64
	up        int64
}

type TrafficMeter struct {
	ledgerCA2      atomic.Pointer[cache.Ledger]
	pendingViewCA2 func() []TrafficRow
	mu             sync.Mutex
	bySession      map[string]*sessionTraffic
}

func NewTrafficMeter() *TrafficMeter {
	return &TrafficMeter{bySession: make(map[string]*sessionTraffic)}
}

// entry 取 / 建会话累加器（须持锁调用）；补全可能后到的 machine 归属。
func (t *TrafficMeter) entry(sessionID, machineID string) *sessionTraffic {
	st := t.bySession[sessionID]
	if st == nil {
		st = &sessionTraffic{machineID: machineID}
		t.bySession[sessionID] = st
	} else if st.machineID == "" {
		st.machineID = machineID
	}
	return st
}

// AddDown 记会话下行字节（relay→web PTY 输出镜像）。sessionID 空 / n<=0 忽略（热路径，廉价守门）。
func (t *TrafficMeter) AddDown(sessionID, machineID string, n int) {
	if sessionID == "" || n <= 0 {
		return
	}
	if ledger := t.ledgerCA2.Load(); ledger != nil {
		_, _ = ledger.Apply(context.Background(), cache.Delta{Key: cache.LedgerKey{Scope: "hot:" + machineID, ID: sessionID}, Add: map[string]int64{"down": int64(n)}})
		return
	}
	t.mu.Lock()
	t.entry(sessionID, machineID).down += int64(n)
	t.mu.Unlock()
}

// AddUp 记会话上行字节（web→relay→daemon 用户输入）。
func (t *TrafficMeter) AddUp(sessionID, machineID string, n int) {
	if sessionID == "" || n <= 0 {
		return
	}
	if ledger := t.ledgerCA2.Load(); ledger != nil {
		_, _ = ledger.Apply(context.Background(), cache.Delta{Key: cache.LedgerKey{Scope: "hot:" + machineID, ID: sessionID}, Add: map[string]int64{"up": int64(n)}})
		return
	}
	t.mu.Lock()
	t.entry(sessionID, machineID).up += int64(n)
	t.mu.Unlock()
}

// Forget 丢弃某会话的内存累计（会话结束后调，防内存随会话数无限增长）。
// 注：PR-B 会在 Forget 前插一步「先 flush 落库」——本期（PR-A）无持久化，直接丢即可。
func (t *TrafficMeter) Forget(sessionID string) {
	t.mu.Lock()
	delete(t.bySession, sessionID)
	t.mu.Unlock()
}

// TrafficRow 一条会话流量快照（带 machine 归属；owner 由调用方低频 roll-up，不在热路径解析）。
type TrafficRow = ext.TrafficRow

// Snapshot 返回当前所有会话流量副本（不清零；查询 / 展示用）。
func (t *TrafficMeter) Snapshot() []TrafficRow {
	t.mu.Lock()
	out := make([]TrafficRow, 0, len(t.bySession))
	for sid, st := range t.bySession {
		out = append(out, TrafficRow{SessionID: sid, MachineID: st.machineID, Down: st.down, Up: st.up})
	}
	view := t.pendingViewCA2
	t.mu.Unlock()
	if view != nil {
		out = append(out, view()...)
	}
	return out
}

// Peek returns one session's current unflushed delta without consuming it.  Reliable
// session finalization persists this snapshot to its outbox first and only then calls
// Forget, so an outbox write failure cannot silently discard the final metered bytes.
func (t *TrafficMeter) Peek(sessionID string) (TrafficRow, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.bySession[sessionID]
	if st == nil || (st.down == 0 && st.up == 0) {
		return TrafficRow{}, false
	}
	return TrafficRow{SessionID: sessionID, MachineID: st.machineID, Down: st.down, Up: st.up}, true
}

// DrainDelta 取所有有流量的会话「自上次以来的增量」并清零（**保留条目**，下周期继续累加）。周期 flush 用：
// 把增量 UPSERT 累加进 MySQL 月表。清零而非删条目——活跃会话还在跑。
// 权衡：DrainDelta 后若 UPSERT 失败，这批增量丢（计价容许分钟级误差，换实现简单）；若需强一致可改「成功才扣减」。
func (t *TrafficMeter) DrainDelta() []TrafficRow {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]TrafficRow, 0, len(t.bySession))
	for sid, st := range t.bySession {
		if st.down == 0 && st.up == 0 {
			continue
		}
		out = append(out, TrafficRow{SessionID: sid, MachineID: st.machineID, Down: st.down, Up: st.up})
		st.down, st.up = 0, 0
	}
	return out
}

// TakeForget 取某会话「自上次 flush 以来的增量」并**删除**条目（会话结束时落最后一笔账用）。
// 无该会话 / 增量全 0 → 返回 false（仍删条目，防泄漏）。
func (t *TrafficMeter) TakeForget(sessionID string) (TrafficRow, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.bySession[sessionID]
	if !ok {
		return TrafficRow{}, false
	}
	delete(t.bySession, sessionID)
	if st.down == 0 && st.up == 0 {
		return TrafficRow{}, false
	}
	return TrafficRow{SessionID: sessionID, MachineID: st.machineID, Down: st.down, Up: st.up}, true
}

// Restore puts a previously TakeForget-ed delta back after the durable handoff failed.
// Concurrent late bytes are added rather than overwritten.
func (t *TrafficMeter) Restore(row TrafficRow) {
	if row.SessionID == "" || (row.Down == 0 && row.Up == 0) {
		return
	}
	t.mu.Lock()
	st := t.entry(row.SessionID, row.MachineID)
	st.down += row.Down
	st.up += row.Up
	t.mu.Unlock()
}

func (t *TrafficMeter) addRawTrafficCA2(sessionID, machineID string, down, up int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	row := t.entry(sessionID, machineID)
	row.down += down
	row.up += up
}
