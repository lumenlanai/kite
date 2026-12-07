package relay

import (
	"context"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

// 行动结束时把它的成员动态固化下来：agent_events 只留 7 天，行动记录是历史，要一直能看。
//
// 固化只增不减（并入已固化的内容），所以结束时的那一次、稳定窗口过后的补一次、重启后的补一次、
// 以及读历史行动时发现没固化过的当场补一次，互相之间不会写重，也不会因为事件日志已过期而把已固化的内容洗掉。
const (
	// taskEventsSealCap 是一条行动固化的条数上限；超出的保留最新的，并记下被丢掉的条数。
	taskEventsSealCap = 2000
	// 固化时从事件日志里分页取的页大小。
	taskEventsSealPage = 500
)

// taskEventsSettleDefault：行动结束后，被关掉的成员还会陆续落下「已结束」等事件。窗口内读事件日志，
// 窗口过后固化的才是最终的（App.eventSettle 非 0 时用它，测试里调短）。
const taskEventsSettleDefault = 2 * time.Minute

func (a *App) taskEventsSettle() time.Duration {
	if d := time.Duration(a.eventSettle.Load()); d > 0 {
		return d
	}
	return taskEventsSettleDefault
}

// 同一条行动同一时刻只固化一次：多个标签页 / 智能体同时打开一条没固化过的行动时，其余的排队后看到的已是最终结果。
// 锁带引用计数，没人用了就从表里删掉，不随读过的行动越积越多。
type sealLockTable struct {
	mu sync.Mutex
	m  map[string]*sealLockRef
}

type sealLockRef struct {
	mu   sync.Mutex
	refs int
}

var sealLocks = sealLockTable{m: map[string]*sealLockRef{}}

func (t *sealLockTable) lock(key string) func() {
	t.mu.Lock()
	ref := t.m[key]
	if ref == nil {
		ref = &sealLockRef{}
		t.m[key] = ref
	}
	ref.refs++
	t.mu.Unlock()
	ref.mu.Lock()
	return func() {
		ref.mu.Unlock()
		t.mu.Lock()
		if ref.refs--; ref.refs == 0 {
			delete(t.m, key)
		}
		t.mu.Unlock()
	}
}

func lockSeal(owner, taskID string) func() { return sealLocks.lock(sealKey(owner, taskID)) }

// sealTaskMemberEvents 固化一条已结束行动的成员动态。
func (a *App) sealTaskMemberEvents(ctx context.Context, t AgentTask) error {
	unlock := lockSeal(t.Owner, t.ID)
	defer unlock()
	return a.sealLocked(ctx, t)
}

// ensureTaskEventsFinal：读历史行动时，没固化过或只固化过窗口内那一次的，当场补成最终的。
func (a *App) ensureTaskEventsFinal(ctx context.Context, t AgentTask) error {
	// 已定稿的直接过，不进锁。
	if seal, found, err := a.agentEvents.TaskEventSealOf(ctx, t.Owner, t.ID); err != nil {
		return err
	} else if found && seal.Final {
		return nil
	}
	unlock := lockSeal(t.Owner, t.ID)
	defer unlock()
	if seal, found, err := a.agentEvents.TaskEventSealOf(ctx, t.Owner, t.ID); err != nil {
		return err
	} else if found && seal.Final {
		return nil
	}
	return a.sealLocked(ctx, t)
}

func (a *App) sealLocked(ctx context.Context, t AgentTask) error {
	if a.agentEvents == nil || a.tasks == nil {
		return nil
	}
	// 行动已被注销账号清掉、或不再是已结束：什么都不写（延迟固化的定时器会晚于注销触发）。
	cur, found, err := a.tasks.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	if !found || cur.Owner != t.Owner || cur.EndedAt == nil {
		return nil
	}
	t = cur
	now := time.Now().UTC()
	ids, err := a.taskEventSessionIDs(ctx, t)
	if err != nil {
		return err
	}
	byCursor := map[uint64]AgentEvent{}
	// 事件日志里属于本行动的，最新的在前翻到头。
	var before uint64
	for {
		batch, err := a.agentEvents.ListSessionEvents(ctx, a.taskEventQuery(t, ids, AgentEventQuery{Before: before, Newest: true, Limit: taskEventsSealPage}))
		if err != nil {
			return err
		}
		for _, ev := range batch {
			byCursor[ev.Cursor] = ev
		}
		if len(batch) < taskEventsSealPage {
			break
		}
		before = batch[len(batch)-1].Cursor
	}
	events := make([]AgentEvent, 0, len(byCursor))
	for _, ev := range byCursor {
		events = append(events, ev)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Cursor < events[j].Cursor })
	seal := TaskEventSeal{
		Owner: t.Owner, TaskID: t.ID, SealedAt: now, Final: !now.Before(t.EndedAt.Add(a.taskEventsSettle())),
		// 只在第一次固化时有意义（已有标记则沿用）：行动开始得早于留存期，更早的动态「可能」已被裁掉。
		Lost: t.CreatedAt.Before(now.Add(-agentEventRetention)),
		Cap:  taskEventsSealCap, CheckTask: true,
	}
	_, err = a.agentEvents.SealTaskEvents(ctx, seal, events)
	return err
}

// sealTaskMemberEventsAfterEnd 在行动结束时调用：马上固化一次（保住 7 天内的内容），
// 稳定窗口过后再固化一次（带上迟到的事件）。失败只记日志，读历史时与重启后都会补。
func (a *App) sealTaskMemberEventsAfterEnd(t AgentTask) {
	if a.agentEvents == nil {
		return
	}
	run := func(what string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.sealTaskMemberEvents(ctx, t); err != nil {
			a.log.Warn("relay: 固化行动成员动态失败", zap.String("task", t.ID), zap.String("when", what), zap.Error(err))
		}
	}
	go func() {
		run("end")
		a.armSADelayed("member.events.seal", "seal:"+t.Owner+"/"+t.ID, time.Now().Add(a.taskEventsSettle()+time.Second), func(context.Context) { run("settled") })
	}()
}

// resealUnsettledSeals 在启动时把「只固化过窗口内那一次」的行动补成最终的：
// 窗口内 relay 重启会丢掉第二次固化的定时器，不补的话迟到的事件会随事件日志被裁掉。
// 已过窗口的按固化先后串行补，没到窗口的各挂一个定时器；定时器触发时最多同时 2 个在固化，不和正常请求抢连接。
func (a *App) resealUnsettledSeals(ctx context.Context) {
	if a.agentEvents == nil || a.tasks == nil {
		return
	}
	pending, err := a.agentEvents.ListUnsettledSeals(ctx, 500)
	if err != nil {
		a.log.Warn("relay: 读取未稳定的成员动态固化失败", zap.Error(err))
		return
	}
	run := func(task AgentTask) {
		resealSem <- struct{}{}
		defer func() { <-resealSem }()
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.sealTaskMemberEvents(cctx, task); err != nil {
			a.log.Warn("relay: 补固化行动成员动态失败", zap.String("task", task.ID), zap.Error(err))
		}
	}
	for _, seal := range pending {
		if ctx.Err() != nil {
			return
		}
		t, found, err := a.tasks.GetTask(ctx, seal.TaskID)
		if err != nil || !found || t.Owner != seal.Owner || t.EndedAt == nil {
			continue
		}
		if wait := time.Until(t.EndedAt.Add(a.taskEventsSettle())) + time.Second; wait > 0 {
			task := t
			a.armSADelayed("member.events.seal", "seal:"+task.Owner+"/"+task.ID, time.Now().Add(wait), func(context.Context) { run(task) })
			continue
		}
		run(t)
	}
}

var resealSem = make(chan struct{}, 2)

// resealTaskMemberEvents 供「延后收起」使用：行动结束后，挂起的成员可能几小时后机器上线才被关闭、移除，
// 它们那时落下的「已结束」等事件晚于稳定窗口，已定稿的固化里没有。延后收起完成后调用一次，把它们并入
// （并入式写入、只增不减、定稿标记不回退，随时重复调用都安全）。行动不存在或没结束就什么都不做；失败只记日志。
func (a *App) resealTaskMemberEvents(taskID string) {
	if a.agentEvents == nil || a.tasks == nil || taskID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil || !found || t.EndedAt == nil {
		return
	}
	if err := a.sealTaskMemberEvents(ctx, t); err != nil {
		a.log.Warn("relay: 延后收起后补固化行动成员动态失败", zap.String("task", taskID), zap.Error(err))
	}
}
