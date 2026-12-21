package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// watch_dispatch.go —— 托管观察与定时器在「派发者」这一侧的两件事（设计 §7.2、§7.3）：
//
//   - 最后一个等待项被撤掉、成员又没有新一轮接手时，补一条 session.idle，派发者才知道它停着；
//   - 定时器次数用完并已停止，通知派发者（兜底：它可能还在等什么）。
//
// 「此刻有没有等待项」的判据（hasHolds）与并入后台项的清单（holdsSummary）在 watch_store.go。

// reportIdleAfterHoldsCleared 在提交之后调用：最后一个等待项被取消 / 暂停超时 / 定时器用完且最后一次叫醒已投递 /
// 叫醒因对话结束而跳过。四件事都成立才补报：仍是 ready、没开新一轮、没有声明或别的动静、对话没结束。
// 只读已落库的事件和会话阶段，不依赖内存里的跟踪表，relay 重启后照样成立。
func (a *App) reportIdleAfterHoldsCleared(ctx context.Context, owner, sid string) {
	if owner == "" || sid == "" || a.agentEvents == nil || a.hasHolds(sid) {
		return
	}
	sess, ok := a.sessions.Get(sid)
	if !ok || !sess.Running || sess.EndedAt != nil || sess.Phase != wire.PhaseReady || a.memberRecipient(sess) == "" {
		return
	}
	// 原轮次：最近一次一轮结束的事件必须是「后台仍在跑」那一种（等待项就是它没叫醒派发者的原因），
	// 且记着的那一轮就是会话此刻停着的这一轮。
	last, err := a.agentEvents.ListSessionEvents(ctx, AgentEventQuery{Owner: owner, SessionIDs: []string{sid}, Kinds: []string{sessiontools.EventSessionIdle, sessiontools.EventSessionBackground}, Newest: true, Limit: 1})
	if err != nil || len(last) == 0 || last[0].Kind != sessiontools.EventSessionBackground {
		return
	}
	detail := eventDetail(last[0])
	generation, _ := detail["generation"].(string)
	if generation != sess.PhaseGeneration {
		return
	}
	// 那之后成员没有声明过状态（kite_report_status）、没有等人、没有恢复、没有别的收尾。
	later, err := a.agentEvents.ListSessionEvents(ctx, AgentEventQuery{Owner: owner, SessionIDs: []string{sid}, Kinds: []string{
		sessiontools.EventSessionStatus, sessiontools.EventSessionWaiting, sessiontools.EventSessionResumed, sessiontools.EventSessionEnded,
		sessiontools.EventSessionStalled, sessiontools.EventSessionStalledByModel, sessiontools.EventSessionNotice,
	}, After: last[0].Cursor, Limit: 1})
	if err != nil || len(later) > 0 {
		return
	}
	key := generation
	if key == "" {
		key = strconv.FormatUint(last[0].Cursor, 10)
	}
	out := map[string]any{"reason": "holds_cleared"}
	if generation != "" {
		out["generation"] = generation
	}
	_ = a.storeLoopEventContext(ctx, owner, sessiontools.EventSessionIdle, &sess, "", "", out, "holds_cleared:"+sid+":"+key)
}

// emitTimerExhausted：定时器用完最后一次叫醒并已停止，通知派发者（session.timer_exhausted，dispatcher 层）。
// 去重键由会话、说明和次数决定：同一次用完重复调用只记一条。
func (a *App) emitTimerExhausted(ctx context.Context, owner, sid, note string, fired int) {
	if owner == "" || sid == "" {
		return
	}
	sess, ok := a.sessions.Get(sid)
	if !ok {
		return
	}
	sum := sha256.Sum256([]byte(note))
	dedupe := "timer_exhausted:" + sid + ":" + hex.EncodeToString(sum[:6]) + ":" + strconv.Itoa(fired)
	detail := map[string]any{"note": textx.SanitizeForNotify(note, 120), "fired": fired}
	_ = a.storeLoopEventContext(ctx, owner, sessiontools.EventSessionTimerExhausted, &sess, "", "", detail, dedupe)
}

// nativeTimersFor：这台电脑的 daemon 声明了托管观察时，对有派发者的对话关掉 Claude 自带的定时工具
// （ScheduleWakeup、CronCreate），等待改走云鸢的观察与有限次定时器。没声明（旧 daemon）或连接不在时返回空，
// 即「不动」。具体关不关由 daemon 按智能体种类和 MCP 注入是否成功决定。
func (a *App) nativeTimersFor(machineID string) string {
	if a.hub == nil {
		return ""
	}
	if conn, ok := a.hub.DaemonConn(machineID); ok && conn.watchCap {
		return wire.NativeTimersOff
	}
	return ""
}

// pendingDispatchOf 读 relay 自己派发、还没等到 session.started 的那条登记（只读，不取走）。
func (s *SessionStore) pendingDispatchOf(sessionID string) (sessionDispatch, bool) {
	if sessionID == "" {
		return sessionDispatch{}, false
	}
	value, ok := s.pendingDispatch.Load(sessionID)
	if !ok {
		return sessionDispatch{}, false
	}
	d, ok := value.(sessionDispatch)
	return d, ok
}
