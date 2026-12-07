package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/schedule"
)

// agent_tasks_tidy.go —— 结束行动时收起成员会话。
//
// 结束行动选定的成员（taskRecordDoc.Tidy，随结束写进 record_json，持久）由后台逐个收起：
//   - 在跑的：先关闭，必须等到会话真正结束再移除；
//   - 已结束（已关闭 / 可恢复）的：直接移除；
//   - 机器上的进程是否确已结束，relay 不一定知道：挂起（机器离线）、在跑却连不上机器、或被 relay 单方面收尸
//     （挂起超时后判死、机器仍离线）的会话都不能删——删了机器上的进程就没人管了。它们记进「延后」名单：
//     机器重新上线、对账时 daemon 没报活（进程确已结束），或报活后补发了 kill 并收到结束回执，才移除；
//     报活且还在跑的，先关闭、确认结束再移除。
//   - 收起放弃（重试用尽）与用户接手（恢复、发送输入、改名等）都持久写进行动记录；之后的续做一律跳过它们，
//     不会再替用户做不可逆的事。
//
// 收起的状态由持久数据（Tidy / TidyGaveUp / TidyReleased）、会话此刻的样子、是否有协程在处理它（内存）推出
// 「正在收起 / 机器离线待上线收起 / 没收掉」。relay 重启丢了内存，启动后按持久名单续做（见 resumeTidyAfterRestart）。

// 成员收起状态（网页与 MCP 同一份）。
const (
	tidyStateTidying = "tidying" // 后台正在收起
	tidyStateOffline = "offline" // 机器离线（或进程是否结束还没确认），上线后自动收起
	tidyStateFailed  = "failed"  // 收起结束后仍留在会话列表里（没收掉 / 已放弃）
)

// taskTidyWaits 是一次结束里收起成员要用的等待参数；结束时一次读定，后台协程不再回头读全局。
type taskTidyWaits struct {
	closeDelay, stop, archive, retryEvery time.Duration
	// selfTurn：要关的会话正是发起结束 / 交接的那一个时，等它这一轮回复完的上限；poll 是等待中看它还在不在的间隔。
	selfTurn, poll time.Duration
	retries        int
}

func currentTaskTidyWaits() taskTidyWaits {
	return taskTidyWaits{closeDelay: taskEndCloseDelay, stop: taskEndStopWait, archive: taskEndArchiveWait, retryEvery: taskEndRemoveRetryEvery, selfTurn: taskEndSelfTurnWait, poll: taskEndSelfTurnPoll, retries: taskEndRemoveRetries}
}

// holdForOwnTurnEnd 给「要关的恰好是发起者自己」用：返回的函数阻塞到它这一轮回复完，再留一小会儿让最后一段话
// 流出去。关得太早，它还没说完的回复（结束后的总结、交接后的话）会被截断，也等不到用户看到。
// 必须在发起者还处在这一轮里时调用（等待者登记早于 turn.done）；返回的函数必须被调用一次。
//
// 等到的条件，任一：turn.done 落库（正常）／会话已不在跑或已删（没什么可等）／超过 selfTurn（这家 CLI 没有
// 结构化的完成信号，或这一轮卡住了——不能让会话永远收不起来，如实记一条日志后照常收）。
func (a *App) holdForOwnTurnEnd(sessionID string, waits taskTidyWaits) func() {
	done, cancel := a.sessions.WatchTurnDone(sessionID)
	return func() {
		defer cancel()
		ctx, stop := context.WithTimeout(context.Background(), waits.selfTurn)
		defer stop()
		finishedTurn, err := waitOwnTurnSA(ctx, sessionTidyKeySA{&a.sessions.turnWatch, sessionID}, done, func() bool {
			s, ok := a.sessions.Get(sessionID)
			return !ok || !s.Running || s.SuspendedAt != nil
		})
		if err != nil {
			a.log.Warn("relay: 等发起者这一轮回复完超时，照常收起", zap.String("session", sessionID), zap.Duration("waited", waits.selfTurn))
			return
		}
		if finishedTurn && waits.closeDelay > 0 {
			grace := time.NewTimer(waits.closeDelay)
			defer grace.Stop()
			select {
			case <-ctx.Done():
			case <-grace.C:
			}
		}
	}
}

// taskTidyState 是收起的内存部分：正在处理的会话、因机器离线而延后的会话（会话号 → 行动号）、
// 对账确认过进程已结束的会话、用户已接手的会话。
type taskTidyState struct {
	mu       sync.Mutex
	active   map[string]struct{}
	deferred map[string]string
	// confirmed：机器上线对账后确认进程已结束的会话；awaiting：已补发 kill、等结束回执的。每次对账重算。
	confirmed map[string]struct{}
	awaiting  map[string]struct{}
	// released：用户接手了的会话（内存里的快路径；持久的在行动记录 TidyReleased 里）。
	released map[string]struct{}
	// onlineWait：延后的会话从「机器已在线却仍没收起」起算的时刻；stuckWarned：已为它记过 warn 并补过一次对账。
	onlineWait  map[string]time.Time
	stuckWarned map[string]struct{}
	// lastLive：每台机器最近一次对账时 daemon 报活的会话集，供「在线很久仍没收起」时重新对账一次。
	lastLive map[string]map[string]struct{}
}

// tidyStuckAfter：机器已在线、延后的会话却仍没收起超过这么久，就记 warn 并重新对账一次（var：单测缩短）。
var tidyStuckAfter = 10 * time.Minute

// stuckStep 记一次「机器在线、会话仍要等机器」；返回 true 表示刚好越过 tidyStuckAfter、该报警并重新对账（每个会话只一次）。
func (t *taskTidyState) stuckStep(id string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.onlineWait == nil {
		t.onlineWait = map[string]time.Time{}
	}
	since, ok := t.onlineWait[id]
	if !ok {
		t.onlineWait[id] = now
		return false
	}
	if _, warned := t.stuckWarned[id]; warned || now.Sub(since) < tidyStuckAfter {
		return false
	}
	if t.stuckWarned == nil {
		t.stuckWarned = map[string]struct{}{}
	}
	t.stuckWarned[id] = struct{}{}
	return true
}

// stuckReset 机器又离线了、或会话不再等机器：重新计时。
func (t *taskTidyState) stuckReset(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.onlineWait, id)
	delete(t.stuckWarned, id)
}

func (t *taskTidyState) setLive(machineID string, live map[string]struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastLive == nil {
		t.lastLive = map[string]map[string]struct{}{}
	}
	t.lastLive[machineID] = live
}

func (t *taskTidyState) liveOf(machineID string) (map[string]struct{}, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	live, ok := t.lastLive[machineID]
	return live, ok
}

func (t *taskTidyState) begin(ids ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = map[string]struct{}{}
	}
	for _, id := range ids {
		t.active[id] = struct{}{}
	}
}

func (t *taskTidyState) end(ids ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range ids {
		delete(t.active, id)
	}
}

// tryBegin 只在没有协程正在处理它时登记，避免同一个会话被两路同时收起。
func (t *taskTidyState) tryBegin(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, busy := t.active[id]; busy {
		return false
	}
	if t.active == nil {
		t.active = map[string]struct{}{}
	}
	t.active[id] = struct{}{}
	return true
}

func (t *taskTidyState) isActive(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.active[id]
	return ok
}

func (t *taskTidyState) deferTo(id, taskID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.deferred == nil {
		t.deferred = map[string]string{}
	}
	t.deferred[id] = taskID
}

func (t *taskTidyState) deferredSnapshot() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]string, len(t.deferred))
	for k, v := range t.deferred {
		out[k] = v
	}
	return out
}

func (t *taskTidyState) isDeferred(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.deferred[id]
	return ok
}

func (t *taskTidyState) undefer(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.deferred, id)
	delete(t.onlineWait, id)
	delete(t.stuckWarned, id)
}

func (t *taskTidyState) isConfirmed(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.confirmed[id]
	return ok
}

func (t *taskTidyState) isReleased(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.released[id]
	return ok
}

func (t *taskTidyState) markReleased(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.released == nil {
		t.released = map[string]struct{}{}
	}
	t.released[id] = struct{}{}
	delete(t.deferred, id)
}

// forget 会话已被移除：清掉它的确认与等待。
func (t *taskTidyState) forget(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.confirmed, id)
	delete(t.awaiting, id)
	delete(t.onlineWait, id)
	delete(t.stuckWarned, id)
}

// settleAfterHello 按一次对账的结果重算这台机器上那些会话的确认状态。
func (t *taskTidyState) settleAfterHello(confirm, await []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.confirmed == nil {
		t.confirmed = map[string]struct{}{}
	}
	if t.awaiting == nil {
		t.awaiting = map[string]struct{}{}
	}
	for _, id := range confirm {
		t.confirmed[id] = struct{}{}
		delete(t.awaiting, id)
	}
	for _, id := range await {
		delete(t.confirmed, id)
		t.awaiting[id] = struct{}{}
	}
}

// takeAwaiting 结束回执到了：等回执的会话转为已确认。
func (t *taskTidyState) takeAwaiting(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.awaiting[id]; !ok {
		return false
	}
	delete(t.awaiting, id)
	if t.confirmed == nil {
		t.confirmed = map[string]struct{}{}
	}
	t.confirmed[id] = struct{}{}
	return true
}

// sessionSuspended：机器离线超过宽限期，会话挂起等重连，但尚未真正结束。
func sessionSuspended(s Session) bool { return s.EndedAt == nil && s.SuspendedAt != nil }

// relayJudgedEnd：这个会话的「结束」是 relay 单方面判的（机器离线被收尸、relay 重启、接入程序被顶替），
// 不是 daemon 说的——机器上的进程可能还活着。daemon_restart / ended_no_resume 是 daemon 对账时没报活或明说结束，算确认。
func relayJudgedEnd(code string) bool {
	switch code {
	case "machine_offline", "relay_restart", "daemon_replaced":
		return true
	}
	return false
}

// sessionNeedsMachine：这个会话此刻不能由 relay 单独处置，要等机器（再）上线并确认进程已结束——
// 挂起；在跑却连不上机器；relay 单方面判了结束、机器离线或还没对账确认。
// 延后判断、收起入口、预览与状态推导共用这一个函数。
func (a *App) sessionNeedsMachine(s Session) bool {
	switch {
	case sessionSuspended(s):
		return true
	case s.Running:
		return !a.hub.DaemonOnline(s.MachineID)
	case s.EndedAt != nil && relayJudgedEnd(s.Code):
		return !(a.hub.DaemonOnline(s.MachineID) && a.tidy.isConfirmed(s.ID))
	}
	return false
}

func containsID(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

// tidyStateOf 回答一个成员此刻的收起状态；空串 = 与收起无关（行动没结束 / 没选它 / 用户已接手 / 它已不在列表里）。
func (a *App) tidyStateOf(t AgentTask, doc taskRecordDoc, sid string) string {
	if t.EndedAt == nil || !containsID(doc.Tidy, sid) || containsID(doc.TidyReleased, sid) || a.tidy.isReleased(sid) {
		return ""
	}
	s, ok := a.sessions.Get(sid)
	if !ok {
		return ""
	}
	switch {
	case containsID(doc.TidyGaveUp, sid):
		return tidyStateFailed // 重试用尽、已放弃：留给用户手动处理
	case a.tidy.isActive(sid):
		return tidyStateTidying
	case a.tidy.isDeferred(sid):
		// 还在延后名单里：推进的协程没跑完或下一轮才推进，都不是「没收掉」。
		if a.sessionNeedsMachine(s) {
			return tidyStateOffline
		}
		return tidyStateTidying
	case a.tidyRestartPending.Load():
		return tidyStateTidying // relay 刚重启，续做还没跑完：不能把进行中的收起说成没收掉
	case a.sessionNeedsMachine(s):
		return tidyStateOffline
	}
	return tidyStateFailed
}

// tidyTaskMember 收起一个对话（协程入口）。登记（tidy.begin）由调用方在结束行动那一刻做完，
// 这里负责在结束时撤销；因机器离线延后的先记进延后名单再撤销登记，中间不会出现「没收掉」的空档。
// 重试用尽的持久写成「已放弃」，之后任何续做都不再碰它。
//
// late：这次收起发生在行动结束的稳定窗口之外（延后到机器上线、或 relay 重启后续做）。它完成时「已结束」等事件
// 晚于成员动态的定稿，要补并一次固化（resealTaskMemberEvents，只增不减，失败只记日志）。
func (a *App) tidyTaskMember(owner, caller, taskID, sid string, hold func(), waits taskTidyWaits, late bool) {
	defer a.tidy.end(sid)
	if hold != nil {
		hold()
	}
	switch a.tidyMemberOnce(owner, caller, taskID, sid, waits) {
	case tidyOffline:
		a.tidy.deferTo(sid, taskID)
	case tidyFailed:
		a.markTidyRecord(taskID, sid, tidyMarkGaveUp)
	case tidyDone:
		a.tidy.forget(sid)
		if late {
			a.resealTaskMemberEvents(taskID)
		}
	}
}

// tidyBeforeCloseHook 只给单测用：在「判断会话在跑」与「下发关闭」之间制造竞态。
var tidyBeforeCloseHook func(sid string)

type tidyOutcome int

const (
	tidyDone     tidyOutcome = iota // 已移除（或本来就不在了）
	tidyFailed                      // 没收掉：日志里有原因，持久标记放弃
	tidyOffline                     // 机器离线 / 进程是否结束还没确认：延后到它重新上线
	tidyReleased                    // 用户接手了：不再收起
)

func (a *App) tidyMemberOnce(owner, caller, taskID, sid string, waits taskTidyWaits) tidyOutcome {
	s, ok := a.sessions.Get(sid)
	if !ok {
		return tidyDone
	}
	if a.tidy.isReleased(sid) {
		return tidyReleased
	}
	if s.TaskID != taskID {
		return tidyReleased // 已经不归这条行动（延后期间被挂到别的行动）：不是我们的了
	}
	if a.sessionNeedsMachine(s) {
		a.log.Info("relay: 结束行动时对话所在机器离线或进程是否结束还没确认，等机器上线后再收起", zap.String("task", taskID), zap.String("session", sid))
		return tidyOffline
	}
	alreadyEnded := false
	if s.Running {
		if tidyBeforeCloseHook != nil {
			tidyBeforeCloseHook(sid)
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if caller != "" {
			// 主对话自己结束行动时勾选关掉的对话，算它自己关的（结束时不再提醒它，见 session_close_intent.go）。
			closeCtx = withSessionToolAgent(closeCtx, localSessionAgent(owner, caller))
		}
		_, _, closeErr := a.executeSessionControl(closeCtx, owner, sessiontools.Close, sessionToolArgs{SessionID: sid})
		cancel()
		if closeErr != nil {
			// 从判断到关闭之间会话可能自己结束了、或机器恰好掉线：重新判断，不能直接当成放弃。
			cur, still := a.sessions.Get(sid)
			switch {
			case !still:
				return tidyDone
			case a.sessionNeedsMachine(cur):
				a.log.Info("relay: 结束行动时关闭撞上机器离线，等它上线后再收起", zap.String("task", taskID), zap.String("session", sid), zap.Error(closeErr))
				return tidyOffline
			case cur.EndedAt != nil:
				alreadyEnded = true // 它自己结束了：直接移除
			default:
				a.log.Warn("relay: 结束行动时关闭对话失败", zap.String("task", taskID), zap.String("session", sid), zap.Error(closeErr))
				return tidyFailed
			}
		}
		if !alreadyEnded {
			switch a.waitSessionEnded(sid, waits.stop) {
			case sessEndYes:
			case sessEndSuspended:
				// 关闭途中机器掉线：进程是否真的退了不知道，不能移除；等它上线后再收起。
				a.log.Info("relay: 结束行动时关闭途中机器离线，等它上线后再收起", zap.String("task", taskID), zap.String("session", sid))
				return tidyOffline
			default:
				a.log.Warn("relay: 结束行动时对话迟迟没有结束，暂不收起", zap.String("task", taskID), zap.String("session", sid))
				return tidyFailed
			}
			a.waitSessionArchived(s, waits.archive)
		}
	}
	if a.tidy.isReleased(sid) { // 等待期间用户接手了
		return tidyReleased
	}
	extra := "source=task_end task=" + taskID
	code := ""
	outcome := tidyFailed
	_ = schedule.Retry(context.Background(), "task.tidy.remove", schedule.RetryPolicy{MaxAttempts: waits.retries, InitialInterval: waits.retryEvery}, func(ctx context.Context) (bool, error) {
		if a.tidy.isReleased(sid) {
			outcome = tidyReleased
			return false, nil
		}
		code = a.archiveSessionAs(ctx, owner, sid, extra)
		if code == "" {
			a.markTidyRecord(taskID, sid, tidyMarkReleased)
		}
		switch code {
		case "", "not_found":
			outcome = tidyDone
			return false, nil
		case "lifecycle_converging", "session_resuming", "session_running":
			return true, errTidyPendingSA
		default:
			return false, errTidyPendingSA
		}
	})
	if outcome != tidyFailed {
		return outcome
	}
	a.log.Warn("relay: 结束行动时移除对话失败", zap.String("task", taskID), zap.String("session", sid), zap.String("code", code))
	return tidyFailed
}

type sessionEndWait int

const (
	sessEndYes sessionEndWait = iota
	sessEndSuspended
	sessEndTimeout
)

// waitSessionEnded 等会话真正结束（或已不在）。「不在跑」不等于结束：关闭途中机器掉线，会话会转成挂起，
// 这时进程可能还活着，单独返回 sessEndSuspended 让调用方延后处理。
func (a *App) waitSessionEnded(sid string, wait time.Duration) sessionEndWait {
	result := sessEndTimeout
	if wait <= 0 {
		cur, ok := a.sessions.Get(sid)
		if !ok || cur.EndedAt != nil {
			return sessEndYes
		}
		if sessionSuspended(cur) {
			return sessEndSuspended
		}
		return result
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_ = sessionTidyNotifierSA.Wait(ctx, sessionTidyKeySA{&a.sessions.turnWatch, sid}, func(context.Context) (bool, error) {
		cur, ok := a.sessions.Get(sid)
		switch {
		case !ok || cur.EndedAt != nil:
			result = sessEndYes
			return true, nil
		case sessionSuspended(cur):
			result = sessEndSuspended
			return true, nil
		}
		return false, nil
	}, 0)
	return result
}

// waitSessionArchived 刚关闭的会话，等它的归档落下再移除：归档里的标题、目录取自会话，晚一步移除能保住这些。
// 归档不一定会有（没开归档、没有对话内容），所以只等有限时间，到点照常继续。
func (a *App) waitSessionArchived(s Session, wait time.Duration) {
	if wait <= 0 || a.archiveRepo == nil || !a.cfg.SessionArchiveEnable || s.MachineID == "" {
		return
	}
	_ = schedule.Retry(context.Background(), "task.tidy.archive", schedule.RetryPolicy{Budget: wait, InitialInterval: 300 * time.Millisecond}, func(ctx context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		rows, err := a.archiveRepo.ListByMachineIDs(ctx, []string{s.ArchiveMachineOf()}, 100)
		if err == nil {
			for _, row := range rows {
				if row.SessionID == s.ID {
					return false, nil
				}
			}
		}
		return true, errTidyPendingSA
	})
}

// ── 持久标记：已放弃 / 用户接手 ───────────────────────────────────────────────

const (
	tidyMarkGaveUp   = "gaveUp"
	tidyMarkReleased = "released"
)

// markTidyRecord 把「收起放弃」或「用户已接手」写进已结束行动的 record_json（读-改-写，进程内互斥）。
//
// 写库失败有界重试（共 tidyMarkAttempts 次，退避递增）并记日志；用尽仍失败时「接手」在内存里照常生效，
// 只是 relay 重启后这一条会丢——所以要重试。
func (a *App) markTidyRecord(taskID, sid, kind string) {
	if a.tasks == nil {
		return
	}
	attempt := 0
	err := schedule.Retry(context.Background(), "task.tidy.record", schedule.RetryPolicy{MaxAttempts: tidyMarkAttempts, InitialInterval: tidyMarkBackoff, Multiplier: 2}, func(context.Context) (bool, error) {
		attempt++
		done, err := a.markTidyRecordOnce(taskID, sid, kind)
		if done {
			return false, nil
		}
		a.log.Warn("relay: 写收起标记失败，稍后重试", zap.String("task", taskID), zap.String("session", sid), zap.String("kind", kind), zap.Int("attempt", attempt), zap.Error(err))
		return true, err
	})
	if err == nil {
		return
	}
	a.log.Error("relay: 写收起标记多次失败，放弃（relay 重启后这一条会丢）", zap.String("task", taskID), zap.String("session", sid), zap.String("kind", kind), zap.Error(err))
}

// 写收起标记的重试：次数与退避单位（var：单测缩短）。
var (
	tidyMarkAttempts = 3
	tidyMarkBackoff  = 300 * time.Millisecond
)

// markTidyRecordOnce 写一次；done=true 表示已写入或无需再写（行动不存在 / 没结束 / 已有这条标记）。
func (a *App) markTidyRecordOnce(taskID, sid, kind string) (done bool, err error) {
	a.tidyRecordMu.Lock()
	defer a.tidyRecordMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t, ok, err := a.TaskEntity().Get(ctx, taskID)
	if err != nil {
		return false, err
	}
	if !ok || t.EndedAt == nil {
		return true, nil
	}
	doc := decodeTaskRecordDoc(t.Record)
	list := &doc.TidyGaveUp
	if kind == tidyMarkReleased {
		list = &doc.TidyReleased
	}
	if containsID(*list, sid) {
		return true, nil
	}
	*list = append(*list, sid)
	raw, err := json.Marshal(doc)
	if err != nil {
		return true, nil
	}
	updated, err := a.tasks.UpdateEndedTaskRecord(ctx, t.Owner, t.ID, string(raw))
	if err != nil {
		return false, err
	}
	a.cacheTask(updated)
	return true, nil
}

// noteUserTouchedSession：用户对某个会话做了操作（恢复、发送输入、答菜单、改名等）。
// 行动结束之后、这个会话还在收起名单里的，就此退出名单并持久记下，之后任何续做都不再碰它。
// 在按键热路径上调用，所以前面全是内存判断。
func (a *App) noteUserTouchedSession(sid string) {
	if sid == "" || a.tasks == nil || a.tidy.isReleased(sid) {
		return
	}
	s, ok := a.sessions.Get(sid)
	if !ok || s.TaskID == "" {
		return
	}
	t, ok := a.taskOf(s.TaskID)
	if !ok || t.EndedAt == nil {
		return
	}
	doc := decodeTaskRecordDoc(t.Record)
	if !containsID(doc.Tidy, sid) || containsID(doc.TidyReleased, sid) {
		return
	}
	a.tidy.markReleased(sid)
	go a.markTidyRecord(s.TaskID, sid, tidyMarkReleased)
}

// noteUserInput：用户往终端里敲了字节。终端（xterm）根据输出自动发出的应答——光标位置报告、设备属性与状态应答、
// 焦点进出、鼠标上报——不是用户的键盘，整帧都由这些序列组成时不算接手（识别保守：只要夹了别的字节就算）。
func (a *App) noteUserInput(sid string, payload []byte) {
	if terminalAutoReplyOnly(payload) {
		return
	}
	a.noteModelStopKeyboard(sid)
	a.noteUserTouchedSession(sid)
}

// terminalAutoReplyOnly 判断整帧是否完全由终端自动应答序列组成：
//
//	CSI [?>=]… R（光标位置）/ c（设备属性）/ n（状态报告） · CSI I / CSI O（焦点进出）
//	CSI M + 3 字节（X10 鼠标）· CSI < …M/m（SGR 鼠标）
func terminalAutoReplyOnly(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	i := 0
	for i < len(b) {
		if b[i] != 0x1b || i+1 >= len(b) || b[i+1] != '[' {
			return false
		}
		j := i + 2
		if j >= len(b) {
			return false
		}
		switch {
		case b[j] == 'I' || b[j] == 'O':
			i = j + 1
		case b[j] == 'M':
			if j+4 > len(b) { // M 后面要有 3 个字节（按键、列、行）
				return false
			}
			i = j + 4
		case b[j] == '<':
			k := j + 1
			for k < len(b) && (b[k] == ';' || (b[k] >= '0' && b[k] <= '9')) {
				k++
			}
			if k == j+1 || k >= len(b) || (b[k] != 'M' && b[k] != 'm') {
				return false
			}
			i = k + 1
		default:
			k := j
			if b[k] == '?' || b[k] == '>' || b[k] == '=' {
				k++
			}
			digits := k
			for k < len(b) && (b[k] == ';' || (b[k] >= '0' && b[k] <= '9')) {
				k++
			}
			if k >= len(b) || (b[k] != 'R' && b[k] != 'c' && b[k] != 'n') || (b[k] == 'R' && k == digits) {
				return false
			}
			i = k + 1
		}
	}
	return true
}

// ── 对账确认 ───────────────────────────────────────────────────────────────

// tidyConfirmAfterHello 在机器上线对账之后，重算 relay 单方面判了结束的会话是否已确认进程结束：
// daemon 没报活 = 确已结束；报活的上面已补发 kill，等结束回执（tidyNoteDaemonDone）。
func (a *App) tidyConfirmAfterHello(machineID string, live map[string]struct{}) {
	a.tidy.setLive(machineID, live)
	var confirm, await []string
	for _, s := range a.sessions.ListByMachine(machineID) {
		if s.EndedAt == nil || !relayJudgedEnd(s.Code) {
			continue
		}
		if _, alive := live[s.ID]; alive {
			await = append(await, s.ID)
		} else {
			confirm = append(confirm, s.ID)
		}
	}
	a.tidy.settleAfterHello(confirm, await)
}

// tidyNoteDaemonDone：补发 kill 的结束回执到了，进程确已结束，推进它的收起。
func (a *App) tidyNoteDaemonDone(sid string) {
	if a.tidy.takeAwaiting(sid) {
		go a.advanceDeferredTidy(sid)
	}
}

// ── 延后与续做 ─────────────────────────────────────────────────────────────

type tidyChoice int

const (
	tidyChoiceNo      tidyChoice = iota // 行动没结束 / 没选它 / 已放弃 / 用户已接手
	tidyChoiceYes                       // 应该收起
	tidyChoiceUnknown                   // 查库出错：保留在名单里，下一轮再试
)

// tidyChoiceOf 核对：行动已结束，这个会话是结束时选定要收起的，没有放弃、用户也没接手。
func (a *App) tidyChoiceOf(ctx context.Context, taskID, sid string) (AgentTask, tidyChoice) {
	if a.tasks == nil || a.tidy.isReleased(sid) {
		return AgentTask{}, tidyChoiceNo
	}
	t, ok, err := a.TaskEntity().Get(ctx, taskID)
	if err != nil {
		return AgentTask{}, tidyChoiceUnknown
	}
	if !ok || t.EndedAt == nil {
		return AgentTask{}, tidyChoiceNo
	}
	doc := decodeTaskRecordDoc(t.Record)
	if !containsID(doc.Tidy, sid) || containsID(doc.TidyGaveUp, sid) || containsID(doc.TidyReleased, sid) {
		return AgentTask{}, tidyChoiceNo
	}
	return t, tidyChoiceYes
}

// advanceDeferredTidy 推进一个延后的会话：机器上线并确认进程已结束（或它又在跑了）就接着收起；
// 还要等机器就继续等；已经不在列表里或不再需要收起就从名单里去掉。查库出错不出名单。
func (a *App) advanceDeferredTidy(sid string) {
	taskID, ok := a.tidy.deferredSnapshot()[sid]
	if !ok {
		return
	}
	s, exists := a.sessions.Get(sid)
	if !exists {
		a.tidy.undefer(sid)
		a.tidy.forget(sid)
		return
	}
	if s.TaskID != taskID {
		a.tidy.undefer(sid) // 已经不归这条行动
		return
	}
	if a.sessionNeedsMachine(s) {
		if !a.noteTidyStuck(s) {
			return
		}
		// 刚为「机器在线却没收起」重新对账过：再看一眼，确认了就接着收起。
		if cur, ok := a.sessions.Get(sid); !ok || a.sessionNeedsMachine(cur) {
			return
		}
	} else {
		a.tidy.stuckReset(sid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t, choice := a.tidyChoiceOf(ctx, taskID, sid)
	cancel()
	switch choice {
	case tidyChoiceUnknown:
		return
	case tidyChoiceNo:
		a.tidy.undefer(sid)
		return
	}
	if !a.tidy.tryBegin(sid) {
		return
	}
	a.tidy.undefer(sid)
	go a.tidyTaskMember(t.Owner, "", taskID, sid, nil, currentTaskTidyWaits(), true)
}

// noteTidyStuck 在延后的会话仍要等机器时调用：机器离线就重新计时；机器已在线却超过 tidyStuckAfter 仍没收起，
// 记一条 warn 并按这台机器最近一次的报活集重新对账一次（每个会话只做一次）。返回 true = 做过重新对账。
func (a *App) noteTidyStuck(s Session) bool {
	if !a.hub.DaemonOnline(s.MachineID) {
		a.tidy.stuckReset(s.ID)
		return false
	}
	if !a.tidy.stuckStep(s.ID, time.Now()) {
		return false
	}
	live, known := a.tidy.liveOf(s.MachineID)
	a.log.Warn("relay: 结束行动的成员所在机器已在线超过十分钟仍没收起，重新对账一次",
		zap.String("session", s.ID), zap.String("machine", s.MachineID), zap.String("task", s.TaskID),
		zap.String("code", s.Code), zap.Bool("hadReconcile", known))
	if !known {
		return false
	}
	a.tidyConfirmAfterHello(s.MachineID, live)
	return true
}

// advanceDeferredTidies 推进所有延后的会话（周期扫描里调用）。
func (a *App) advanceDeferredTidies() {
	for sid := range a.tidy.deferredSnapshot() {
		a.advanceDeferredTidy(sid)
	}
}

// advanceDeferredTidiesOnMachine 一台机器对账完成后，推进它上面延后的会话。
func (a *App) advanceDeferredTidiesOnMachine(machineID string) {
	for sid := range a.tidy.deferredSnapshot() {
		if s, ok := a.sessions.Get(sid); ok && s.MachineID == machineID {
			a.advanceDeferredTidy(sid)
		}
	}
}

// resumeTidyAfterRestart 在 relay 启动后（会话库回填完成）续做：结束行动时选定、却还在列表里的会话，
// 按持久名单继续收起——需要等机器的进延后名单，其余接着收起；已放弃的与用户已接手的一律跳过。
// 放进协程跑，查库出错的下一轮扫描重试，全部看完才算完成。内存里「正在收起」的状态重启就丢了，
// 完成之前记录里的收起状态一律按「正在收起」显示（tidyRestartPending）。
func (a *App) resumeTidyAfterRestart() {
	if a.tasks == nil || a.sessions == nil || a.tidyRestartDone.Load() || !a.sessions.HydrationReady() {
		return
	}
	if !a.tidyRestartRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.tidyRestartRunning.Store(false)
		byTask := map[string][]Session{}
		for _, s := range a.sessions.List() {
			if s.TaskID != "" {
				byTask[s.TaskID] = append(byTask[s.TaskID], s)
			}
		}
		complete := true
		for taskID, list := range byTask {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			t, ok, err := a.TaskEntity().Get(ctx, taskID)
			cancel()
			if err != nil {
				complete = false
				continue
			}
			if !ok || t.EndedAt == nil {
				continue
			}
			doc := decodeTaskRecordDoc(t.Record)
			for _, s := range list {
				if !containsID(doc.Tidy, s.ID) || containsID(doc.TidyGaveUp, s.ID) || containsID(doc.TidyReleased, s.ID) || a.tidy.isReleased(s.ID) {
					continue
				}
				if a.sessionNeedsMachine(s) {
					a.tidy.deferTo(s.ID, taskID)
					continue
				}
				if a.tidy.tryBegin(s.ID) {
					go a.tidyTaskMember(t.Owner, "", taskID, s.ID, nil, currentTaskTidyWaits(), true)
				}
			}
		}
		if complete {
			a.tidyRestartDone.Store(true)
			a.tidyRestartPending.Store(false)
		}
	}()
}

// ── 现在移除（用户手动）─────────────────────────────────────────────────────

// memberRemovableNow：这个成员是「云鸢判为已结束、机器离线」的那种——机器上的进程可能还在跑，所以自动收起在等机器上线；
// 用户明白后可以不等，直接把它从会话列表移除（行动记录与归档照旧保留）。
func (a *App) memberRemovableNow(s Session) bool {
	return !s.Running && s.EndedAt != nil && relayJudgedEnd(s.Code) && !a.hub.DaemonOnline(s.MachineID)
}

// removeTidyMemberNow 网页「现在移除」与确认流共用的判定与执行；返回空串表示已移除，否则是稳定码：
// not_found 行动或成员不在 / not_removable 这个成员当前不是「等机器上线才收起」的那种。
func (a *App) removeTidyMemberNow(ctx context.Context, owner, taskID, sid string) string {
	if a.tasks == nil {
		return "not_found"
	}
	t, ok, err := a.TaskEntity().Get(ctx, taskID)
	if err != nil || !ok || t.Owner != owner || t.EndedAt == nil {
		return "not_found"
	}
	s, ok := a.sessions.Get(sid)
	if !ok || s.TaskID != taskID {
		return "not_found"
	}
	if a.tidyStateOf(t, decodeTaskRecordDoc(t.Record), sid) != tidyStateOffline || !a.memberRemovableNow(s) {
		return "not_removable"
	}
	code := a.archiveSessionAs(ctx, owner, sid, "source=task_remove_now task="+taskID)
	if code == "" {
		a.markTidyRecord(taskID, sid, tidyMarkReleased)
	}
	if code == "" || code == "not_found" {
		a.tidy.undefer(sid)
		a.tidy.forget(sid)
		return ""
	}
	return code
}

// postTaskMemberRemoveNow：POST /tasks/:id/members/:sid/remove-now。
func (a *App) postTaskMemberRemoveNow(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	switch code := a.removeTidyMemberNow(c.Request.Context(), actor, c.Param("id"), c.Param("sid")); code {
	case "":
		c.JSON(http.StatusOK, gin.H{"removed": true})
	case "not_found":
		c.JSON(http.StatusNotFound, gin.H{"error": code})
	case "not_removable":
		c.JSON(http.StatusConflict, gin.H{"error": code})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": code})
	}
}

// retirePreviousMain 交接 / 换主持成立后收起前任主会话：先关闭、停下之后从会话列表移除（与结束行动时收起成员同一套做法）。
// 它的名字和对话留在行动记录与会话归档里，不留一个无人认领的孤立会话。
//
// 发起交接的正是前任自己（智能体调用工具）时，等它这一轮回复完再关，原因同 holdForOwnTurnEnd；
// 网页上由用户发起的，前任没有在替这次调用写回复，立刻收。
// 没收掉（机器离线、关闭失败）只记日志，前任照旧留在列表里——和从前一样，由用户处理，不影响新主持。
func (a *App) retirePreviousMain(owner, taskID, prevID string, byAgent bool) {
	waits := currentTaskTidyWaits()
	var hold func()
	if byAgent {
		hold = a.holdForOwnTurnEnd(prevID, waits)
	}
	if !a.tidy.tryBegin(prevID) {
		if hold != nil {
			go hold() // 释放等待者登记
		}
		return
	}
	go func() {
		defer a.tidy.end(prevID)
		if hold != nil {
			hold()
		}
		if outcome := a.tidyMemberOnce(owner, "", taskID, prevID, waits); outcome == tidyFailed || outcome == tidyOffline {
			a.log.Warn("relay: 换主持后没能收起原主对话，留在会话列表里", zap.String("task", taskID), zap.String("session", prevID), zap.Int("outcome", int(outcome)))
		}
	}()
}
