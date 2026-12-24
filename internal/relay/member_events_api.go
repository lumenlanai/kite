package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func (a *App) memberTaskForWeb(c *gin.Context) (AgentTask, bool) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return AgentTask{}, false
	}
	task, found, err := a.tasks.GetTask(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return AgentTask{}, false
	}
	if !found || task.Owner != owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return AgentTask{}, false
	}
	return task, true
}

// 成员动态的页大小。网页首屏、「看更早」每次取 memberEventsPageDefault 条；
// 续读新增的尾巴每次最多 memberEventsTailPage 条。
const (
	memberEventsPageDefault = 50
	memberEventsPageMax     = 100
	memberEventsTailPage    = 200
)

// memberEventKinds 是成员动态包含的事件种类（与 isMemberEvent 同一份）。
var memberEventKinds = []string{
	sessiontools.EventSessionIdle, sessiontools.EventSessionWaiting, sessiontools.EventSessionEnded, sessiontools.EventSessionStalled, sessiontools.EventSessionStalledByModel,
	sessiontools.EventSessionResumed, sessiontools.EventSessionStatus, sessiontools.EventSubmissionRequested, sessiontools.EventMemberWaitingHost, sessiontools.EventSessionBackground, sessiontools.EventSessionNotice, sessiontools.EventSessionTimerExhausted,
}

// taskEventSessionIDs 是「这条行动出现过的全部会话」：结束或移除时写下的成员快照（含已移除、结束时被保留的）、
// 此刻还挂在行动下的会话、历任主对话。归属只看行动自己的名单，不看会话现在挂在哪条行动下。
func (a *App) taskEventSessionIDs(ctx context.Context, t AgentTask) ([]string, error) {
	seen := map[string]bool{}
	ids := []string{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	snaps, err := a.tasks.ListMembers(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	for _, m := range snaps {
		add(m.SessionID)
	}
	add(t.MainSessionID)
	for _, s := range a.taskSessions(t.ID) {
		add(s.ID)
	}
	handoffs, err := a.tasks.ListHandoffs(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	for _, h := range handoffs {
		add(h.FromSessionID)
		add(h.ToSessionID)
	}
	return ids, nil
}

// taskEventQuery 把「这条行动的成员动态」的固定条件补进查询：成员名单、种类、落库时的 taskId，
// 以及没有 taskId 键的老事件只在行动起止（结束后含稳定窗口）之内才算。
func (a *App) taskEventQuery(t AgentTask, ids []string, q AgentEventQuery) AgentEventQuery {
	q.Owner, q.SessionIDs, q.Kinds, q.TaskID = t.Owner, ids, memberEventKinds, t.ID
	q.LegacySince = t.CreatedAt
	if t.EndedAt != nil {
		q.LegacyUntil = t.EndedAt.Add(a.taskEventsSettle())
	}
	return q
}

// memberEventsSource 说明一条行动的成员动态此刻该从哪里读。
//   - 进行中、或刚结束还在稳定窗口内（迟到的「已结束」等事件还会落进来）：读事件日志；
//   - 结束且过了窗口：读结束时固化下来的，不受 7 天留存影响。
type memberEventsSource struct {
	sealed bool
	// final：读的是最终的固化数据，之后不会再变；网页据此决定缓存能否不再补拉尾巴。
	final bool
	// trimmed：确定丢了——超出固化上限，更早的动态被丢掉了（Truncated > 0）。
	trimmed bool
	// mayHaveExpired：拿不准——行动开始得早于事件留存期，更早的动态可能已经过期；不代表真的丢了。
	mayHaveExpired bool
}

func (a *App) memberEventsSourceFor(ctx context.Context, t AgentTask) memberEventsSource {
	if t.EndedAt == nil || time.Now().Before(t.EndedAt.Add(a.taskEventsSettle())) {
		return memberEventsSource{}
	}
	// 没固化过（旧数据）或只固化过窗口内那一次：当场补成最终的。补不成（死锁、超时……）就退回读事件日志，
	// 7 天内的仍然看得到，不让整个请求失败。
	if err := a.ensureTaskEventsFinal(ctx, t); err != nil {
		a.log.Warn("relay: 读历史行动时补固化成员动态失败，退回读事件日志", zap.String("task", t.ID), zap.Error(err))
		return memberEventsSource{}
	}
	seal, found, err := a.agentEvents.TaskEventSealOf(ctx, t.Owner, t.ID)
	if err != nil || !found {
		return memberEventsSource{}
	}
	return memberEventsSource{sealed: true, final: seal.Final, trimmed: seal.Truncated > 0, mayHaveExpired: seal.Lost}
}

// taskMemberEventsLatest 取一条行动的成员动态里最新的 limit 条（before 非 0 时是比它更早的 limit 条），
// 返回游标升序；hasOlder 表示还有更早的，olderBefore 是取更早一页时该带的 before。
// visible 非 nil 时按它过滤（智能体入口用来套当前授权）：过滤后凑不满一页就接着往前翻，
// 翻了 10 轮仍没翻到头时如实报告「还有更早的」，由调用方带 olderBefore 接着翻。
func (a *App) taskMemberEventsLatest(ctx context.Context, t AgentTask, src memberEventsSource, before uint64, limit int, visible func(AgentEvent) bool) (events []AgentEvent, hasOlder bool, olderBefore uint64, err error) {
	var ids []string
	if !src.sealed {
		if ids, err = a.taskEventSessionIDs(ctx, t); err != nil {
			return nil, false, 0, err
		}
	}
	picked := []AgentEvent{}
	exhausted := false
	for round := 0; round < 10; round++ {
		var batch []AgentEvent
		if src.sealed {
			batch, err = a.agentEvents.ListSealedTaskEvents(ctx, SealedEventQuery{Owner: t.Owner, TaskID: t.ID, Before: before, Newest: true, Limit: limit + 1})
		} else {
			batch, err = a.agentEvents.ListSessionEvents(ctx, a.taskEventQuery(t, ids, AgentEventQuery{Before: before, Newest: true, Limit: limit + 1}))
		}
		if err != nil {
			return nil, false, 0, err
		}
		for _, ev := range batch {
			if visible == nil || visible(ev) {
				picked = append(picked, ev)
			}
			if len(picked) > limit {
				break
			}
		}
		if len(picked) > limit || len(batch) < limit+1 {
			break
		}
		before = batch[len(batch)-1].Cursor
		if round == 9 {
			exhausted = true
		}
	}
	if len(picked) > limit {
		hasOlder = true
		picked = picked[:limit]
	}
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	if hasOlder && len(picked) > 0 {
		olderBefore = picked[0].Cursor
	} else if exhausted {
		hasOlder, olderBefore = true, before
	}
	return picked, hasOlder, olderBefore, nil
}

// taskMemberEventsAfter 取游标之后新增的成员动态（升序），进行中的行动只拉这条尾巴。
func (a *App) taskMemberEventsAfter(ctx context.Context, t AgentTask, src memberEventsSource, after uint64, limit int) ([]AgentEvent, error) {
	if src.sealed {
		return a.agentEvents.ListSealedTaskEvents(ctx, SealedEventQuery{Owner: t.Owner, TaskID: t.ID, After: after, Limit: limit})
	}
	ids, err := a.taskEventSessionIDs(ctx, t)
	if err != nil {
		return nil, err
	}
	return a.agentEvents.ListSessionEvents(ctx, a.taskEventQuery(t, ids, AgentEventQuery{After: after, Limit: limit}))
}

// getMemberEvents：成员动态。
//
//	?limit=N         最新的 N 条（默认 50），带 hasOlder
//	?before=C&limit=N 比游标 C 更早的 N 条
//	?cursor=C        游标 C 之后新增的（旧网页逐页追尾巴用的就是这个，响应保持原样）
//
// events 一律游标升序。
func (a *App) getMemberEvents(c *gin.Context) {
	task, ok := a.memberTaskForWeb(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	cursor := uint64(0)
	var err error
	if value := c.Query("cursor"); value != "" {
		cursor, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			c.JSON(400, gin.H{"error": "invalid_cursor"})
			return
		}
	}
	before := uint64(0)
	if value := c.Query("before"); value != "" {
		before, err = strconv.ParseUint(value, 10, 64)
		if err != nil || before == 0 {
			c.JSON(400, gin.H{"error": "invalid_cursor"})
			return
		}
	}
	limit := memberEventsPageDefault
	paged := c.Query("limit") != "" || before != 0
	if value := c.Query("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 {
			c.JSON(400, gin.H{"error": "invalid_arguments"})
			return
		}
		if limit > memberEventsPageMax {
			limit = memberEventsPageMax
		}
	}
	_, head, err := a.agentEvents.AgentEventBounds(ctx, task.Owner)
	if err != nil {
		c.JSON(503, gin.H{"error": "request_unavailable"})
		return
	}
	reset := false
	if !paged && cursor > head {
		cursor = head
		reset = true
	}
	prefs, err := a.memberPrefs.get(ctx, task.Owner, task.ID)
	if err != nil {
		c.JSON(503, gin.H{"error": "request_unavailable"})
		return
	}
	src := a.memberEventsSourceFor(ctx, task)
	events := []AgentEvent{}
	hasMore, hasOlder := false, false
	if paged {
		events, hasOlder, _, err = a.taskMemberEventsLatest(ctx, task, src, before, limit, nil)
		if err == nil {
			cursor = 0
			if before == 0 && len(events) > 0 {
				cursor = events[len(events)-1].Cursor
			}
		}
	} else if !reset {
		var page []AgentEvent
		if page, err = a.taskMemberEventsAfter(ctx, task, src, cursor, memberEventsTailPage); err == nil {
			events = page
			if len(page) > 0 {
				cursor = page[len(page)-1].Cursor
			}
			hasMore = len(page) == memberEventsTailPage
		}
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "request_unavailable"})
		return
	}
	pending, err := a.pendingMemberNotices(ctx)
	if err != nil {
		c.JSON(503, gin.H{"error": "request_unavailable"})
		return
	}
	statuses := []map[string]any{}
	for _, row := range pending {
		if row.Owner != task.Owner {
			continue
		}
		s, found := a.sessions.Get(row.Member)
		if found && s.TaskID == task.ID {
			statuses = append(statuses, map[string]any{"sessionId": row.Member, "status": row.Status})
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"prefs": prefs, "events": events, "cursor": strconv.FormatUint(cursor, 10), "hasMore": hasMore, "hasOlder": hasOlder, "final": src.final, "trimmed": src.trimmed, "mayHaveExpired": src.mayHaveExpired, "cursorReset": reset, "pending": statuses})
}
func (a *App) putMemberEvents(c *gin.Context) {
	task, ok := a.memberTaskForWeb(c)
	if !ok {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 65537))
	if err != nil || len(raw) > 65536 {
		c.JSON(400, gin.H{"error": "invalid_arguments"})
		return
	}
	var p memberEventPrefs
	if jsonx.DecodeStrict(raw, &p) != nil || p.TaskID != task.ID {
		c.JSON(400, gin.H{"error": "invalid_arguments"})
		return
	}
	// Owner UI and task host MCP go through exactly the same policy validation/store.
	raw, err = json.Marshal(map[string]any{"actionId": p.TaskID, "events": p.Events, "intervalSeconds": p.IntervalSeconds, "stalledSeconds": p.StalledSeconds})
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid_arguments"})
		return
	}
	out, err := a.agentSetMemberEvents(c.Request.Context(), localSessionAgent(task.Owner, task.MainSessionID), raw)
	if err != nil {
		status := 400
		if err.Error() == "request_unavailable" {
			status = 503
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, out)
}
