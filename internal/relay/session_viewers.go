package relay

import (
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 会话观众态下发────────────────────────────────
//
// 告诉 daemon「这个会话现在有没有人在看」，无人看时它停 term.output 上推（仍喂模拟器、agent 照跑），
// 观众回来时补一屏。relay 侧 L1（无观众不计费）已止住用户账单；本层再省掉 daemon→relay 那一腿的
// 带宽（我们的成本）。
//
// **边沿触发**：只在会话观众态真跳变时发帧——否则每帧都通告，自己就成了新的帧洪流。
//
// 🔴 失效方向一律朝「多发」：少发 = 用户黑屏/花屏（致命），多发 = 浪费流量（可容忍）。故：
//   - daemon 侧默认有观众（未收到过本帧即照常上推）；
//   - daemon 重连后 relay 补发全量态（refreshAllViewerStates）——防「断连时错过 false→true」导致永久静默；
//   - 判据用 hub.SessionHasViewer（与投递门同源）。
type viewerNotifier struct {
	app *App

	mu        sync.Mutex
	state     map[string]bool // sessionID → 上次通告给 daemon 的观众态（用于边沿判定）
	convState map[string]bool
	syncTimer *time.Timer
	syncDirty bool
}

func newViewerNotifier(app *App) *viewerNotifier {
	return &viewerNotifier{app: app, state: map[string]bool{}, convState: map[string]bool{}}
}

// Coalesce viewer changes into one scan, including changes arriving while
// a scan is running. At most one scan/timer is owned by this notifier.
func (n *viewerNotifier) scheduleSyncAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.syncDirty = true
	if n.syncTimer == nil {
		n.syncTimer = time.AfterFunc(250*time.Millisecond, n.flushSyncAll) // poll-ok: viewer-change deadline
	}
}
func (n *viewerNotifier) flushSyncAll() {
	n.mu.Lock()
	n.syncDirty = false
	n.mu.Unlock()
	n.syncAll()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.syncDirty {
		n.syncTimer = time.AfterFunc(250*time.Millisecond, n.flushSyncAll) // poll-ok: change arrived during scan
	} else {
		n.syncTimer = nil
	}
}

// syncSession 重算某会话观众态，跳变才下发。web 连接增删 / term.watch 变更后调。
func (n *viewerNotifier) syncSession(sessionID string) {
	if sessionID == "" {
		return
	}
	has := n.app.hub.SessionHasViewer(sessionID, func(actor string) bool {
		return n.app.sessionAccessibleTo(actor, sessionID)
	})
	n.mu.Lock()
	prev, seen := n.state[sessionID]
	conv := n.app.hub.ConversationHasViewer(sessionID, func(actor string) bool { return n.app.sessionAccessibleTo(actor, sessionID) })
	if seen && prev == has && n.convState[sessionID] == conv {
		n.mu.Unlock()
		return // 无跳变：不发（边沿触发的落点）
	}
	n.state[sessionID] = has
	n.convState[sessionID] = conv
	n.mu.Unlock()
	n.send(sessionID, has)
}

// send 把观众态发给该会话所属机器的 daemon。机器离线 → SendToDaemon 返回 false，不补投：
// daemon 重连时走 refreshAllViewerStates 补发全量态（且它重启后会话本就重置为默认有观众）。
func (n *viewerNotifier) send(sessionID string, has bool) {
	machineID, ok := n.app.sessions.MachineOf(sessionID)
	if !ok {
		return
	}
	conv := n.app.hub.ConversationHasViewer(sessionID, func(actor string) bool { return n.app.sessionAccessibleTo(actor, sessionID) })
	f, err := wire.NewFrame(wire.TypeSessionViewers, wire.SessionViewers{SessionID: sessionID, HasViewer: has, HasConversationViewer: conv})
	if err != nil {
		return
	}
	if n.app.hub.SendToDaemon(machineID, f) {
		n.app.log.Debug("下发会话观众态", zap.String("session", sessionID), zap.Bool("hasViewer", has))
	}
}

// syncAll 重算全部在跑会话（web 连接增删时一次性刷——一条连接可能同时影响多个会话）。
func (n *viewerNotifier) syncAll() {
	for _, s := range n.app.sessions.List() {
		if s.Running {
			n.syncSession(s.ID)
		}
	}
}

// refreshSession 按真实观众态重算某会话并**无条件**下发（不做边沿比较），同时覆盖边沿记忆。
//
// 用于「relay 以为已通告、daemon 实际没收到」的时刻：daemon 重连后（refreshAllViewerStates 逐会话调它），
// 以及会话就绪那一刻（session.ready 是 daemon 登记会话之后才发的，此前网页订阅对话时 daemon 还没有这个
// 会话，观众态那一帧被丢，边沿记忆却已记成「通告过」）。daemon 对重复观众态幂等。
func (n *viewerNotifier) refreshSession(sessionID string) {
	if sessionID == "" {
		return
	}
	has := n.app.hub.SessionHasViewer(sessionID, func(actor string) bool {
		return n.app.sessionAccessibleTo(actor, sessionID)
	})
	conv := n.app.hub.ConversationHasViewer(sessionID, func(actor string) bool { return n.app.sessionAccessibleTo(actor, sessionID) })
	n.mu.Lock()
	n.state[sessionID] = has
	n.convState[sessionID] = conv
	n.mu.Unlock()
	n.send(sessionID, has)
}

// refreshAllViewerStates 在 daemon 重连后补发它名下在跑会话的**全量**观众态（无视边沿）。
//
// 🔴 这是防「永久静默」致命态的关键：daemon 重启/重连后会话默认有观众（newPTYSession），若此时 relay
// 记的边沿态恰好是 false 且不再跳变，就永远不会下发 false —— 反过来若 daemon 侧残留 false 而 relay
// 认为「已通告过 false、无需再发」，用户点开会话就永远黑屏。故重连一律清边沿记忆 + 按真实态全量补发。
func (n *viewerNotifier) refreshAllViewerStates(machineID string) {
	for _, s := range n.app.sessions.List() {
		if s.MachineID != machineID || !s.Running {
			continue
		}
		n.refreshSession(s.ID)
	}
}

// forget 清某会话的边沿记忆（会话结束时调，防 map 无界增长）。
func (n *viewerNotifier) forget(sessionID string) {
	n.mu.Lock()
	delete(n.state, sessionID)
	delete(n.convState, sessionID)
	n.mu.Unlock()
}
