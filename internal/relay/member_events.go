package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func isMemberEvent(kind string) bool {
	switch kind {
	case sessiontools.EventSessionIdle, sessiontools.EventSessionWaiting, sessiontools.EventSessionEnded, sessiontools.EventSessionStalled, sessiontools.EventSessionStalledByModel, sessiontools.EventSessionResumed,
		sessiontools.EventSessionStatus, sessiontools.EventSubmissionRequested, sessiontools.EventMemberWaitingHost, sessiontools.EventSessionBackground, sessiontools.EventSessionNotice, sessiontools.EventSessionTimerExhausted,
		sessiontools.EventLanePushed, sessiontools.EventLaneCI:
		return true
	}
	return false
}

// Event identity is stored in the same payload as the durable fact. No second event log.
func memberEventSource(kind, sessionID, dedupe string) string {
	if dedupe != "" {
		return dedupe
	}
	return kind + ":" + sessionID + ":" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// Current authorization is rechecked on every read, including historical events.
func (a *App) memberEventVisible(c agentCredential, ev AgentEvent) bool {
	if !isMemberEvent(ev.Kind) || ev.Owner != c.Owner {
		return false
	}
	s, ok := a.sessions.Get(ev.SessionID)
	if !ok {
		var detail struct {
			TaskID    string `json:"taskId"`
			MachineID string `json:"machineId"`
		}
		if json.Unmarshal(ev.Payload, &detail) != nil || detail.MachineID == "" || !a.ownsMachine(c.Owner, detail.MachineID) {
			return false
		}
		s = Session{ID: ev.SessionID, MachineID: detail.MachineID, TaskID: detail.TaskID, DispatchedBySession: ev.DispatcherSession, DispatchedByCredential: ev.DispatcherCredential}
	} else if !a.sessionAccessibleTo(c.Owner, s.ID) {
		return false
	}
	if !a.agentMachineAllowed(c, s.MachineID) {
		return false
	}
	if caller := callerSessionOf(c); caller != "" {
		return a.memberEventRecipient(s, ev) == caller
	}
	return c.ID != "" && s.DispatchedByCredential == c.ID
}

func (a *App) agentListMemberEvents(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		Cursor      string `json:"cursor"`
		WaitSeconds int    `json:"wait_seconds"`
		TaskID      string `json:"actionId"`
		SessionID   string `json:"sessionId"`
		Before      string `json:"before"`
		Limit       int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.Cursor) > 40 || len(p.Before) > 40 || len(p.SessionID) > 160 || len(p.TaskID) > 64 || p.WaitSeconds < 0 || p.Limit < 0 {
		return nil, errors.New("invalid_arguments")
	}
	if p.TaskID != "" {
		// 按行动查：与网页「成员动态」同一个查询，最新的在前翻页。
		return a.agentListTaskMemberEvents(ctx, c, p.TaskID, p.Before, p.Limit, memberEventFilter{SessionID: p.SessionID, Cursor: p.Cursor})
	}
	if p.Before != "" || p.Limit != 0 {
		return nil, errors.New("invalid_arguments")
	}
	oldest, head, err := a.agentEvents.AgentEventBounds(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	var cursor uint64
	if p.Cursor != "" {
		cursor, err = strconv.ParseUint(p.Cursor, 10, 64)
		if err != nil {
			return nil, errors.New("invalid_cursor")
		}
	}
	reset := false
	if cursor > head {
		cursor = head
		reset = true
	} else if oldest > 0 && cursor < oldest-1 {
		cursor = oldest - 1
		reset = p.Cursor != ""
	}
	// 等待已下线：wait_seconds 照收、不再阻塞，读到的就是此刻的；进展由云鸢推送进对话。
	matched := []AgentEvent{}
	for {
		page, err := a.agentEvents.ListAgentEvents(ctx, c.Owner, cursor, 200)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		for _, ev := range page {
			cursor = ev.Cursor
			if (p.SessionID == "" || ev.SessionID == p.SessionID) && a.memberEventVisible(c, ev) {
				matched = append(matched, ev)
			}
			if len(matched) == 50 {
				break
			}
		}
		if len(page) < 200 || len(matched) == 50 {
			break
		}
	}
	out, err := a.waitEventsResult(c, matched, cursor, len(matched) == 0, reset, nil, nil, true, callerSessionOf(c))
	if err == nil && p.WaitSeconds > 0 {
		out["wait"] = "retired"
		out["waitHint"] = sessiontools.WaitRetiredHint()
	}
	return out, err
}

// agentListTaskMemberEvents 是 list_member_events 带 task_id 的形态：一条行动的成员动态，
// 与网页行动记录里的「成员动态」走同一个查询（按行动的成员名单、最新的在前翻页），不扫整个账号的流水。
// 每条事件仍按调用方当前的授权过滤。
type memberEventFilter struct{ SessionID, Cursor string }

func (a *App) agentListTaskMemberEvents(ctx context.Context, c agentCredential, taskID, beforeText string, limit int, filters ...memberEventFilter) (any, error) {
	sessionID := ""
	cursorText := ""
	if len(filters) > 0 {
		sessionID = filters[0].SessionID
		cursorText = filters[0].Cursor
	}

	task, ok := a.taskOf(taskID)
	if !ok || task.Owner != c.Owner {
		return nil, errors.New("task_not_found")
	}
	var before uint64
	if beforeText != "" {
		v, err := strconv.ParseUint(beforeText, 10, 64)
		if err != nil || v == 0 {
			return nil, errors.New("invalid_cursor")
		}
		before = v
	}
	if limit > memberEventsPageMax {
		limit = memberEventsPageMax
	}
	if limit == 0 {
		limit = memberEventsPageDefault
	}
	src := a.memberEventsSourceFor(ctx, task)
	var events []AgentEvent
	var hasOlder bool
	var olderBefore, newest uint64
	visible := func(ev AgentEvent) bool {
		return (sessionID == "" || ev.SessionID == sessionID) && a.memberEventVisible(c, ev)
	}
	if cursorText != "" {
		if beforeText != "" {
			return nil, errors.New("invalid_arguments")
		}
		cursor, err := strconv.ParseUint(cursorText, 10, 64)
		if err != nil {
			return nil, errors.New("invalid_cursor")
		}
		events = []AgentEvent{}
		for {
			page, err := a.taskMemberEventsAfter(ctx, task, src, cursor, memberEventsTailPage)
			if err != nil {
				return nil, errors.New("request_unavailable")
			}
			for _, ev := range page {
				cursor = ev.Cursor
				if visible(ev) {
					events = append(events, ev)
				}
				if len(events) == limit {
					break
				}
			}
			if len(events) == limit || len(page) < memberEventsTailPage {
				break
			}
		}
		newest = cursor
	} else {
		var err error
		events, hasOlder, olderBefore, err = a.taskMemberEventsLatest(ctx, task, src, before, limit, visible)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if before == 0 && len(events) > 0 {
			newest = events[len(events)-1].Cursor
		}
	}
	out, err := a.waitEventsResult(c, events, newest, false, false, nil, nil, false, callerSessionOf(c))
	if err != nil {
		return nil, err
	}
	delete(out, "watching")
	delete(out, "timedOut")
	if before != 0 {
		delete(out, "cursor")
	}
	out["taskId"] = task.ID
	out["hasOlder"] = hasOlder
	// final：固化数据已是最终的；trimmed：确定丢了更早的；mayHaveExpired：行动开始得早，更早的可能已过留存期。
	out["final"] = src.final
	if src.trimmed {
		out["trimmed"] = true
	}
	if src.mayHaveExpired {
		out["mayHaveExpired"] = true
	}
	if hasOlder && olderBefore != 0 {
		out["olderCursor"] = strconv.FormatUint(olderBefore, 10)
	}
	return out, nil
}

// Only an actual observed transition confirms a menu answer, never the send receipt.
func (a *App) awaitMemberMenuChange(ctx context.Context, sessionID, menuID string) bool {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	changed := false
	_, _, _ = a.waitSessionSB(waitCtx, sessionID, func(s Session, found bool) bool {
		if !found || !s.Running {
			return true
		}
		if v, ok := a.sessionMenus.Load(sessionID); ok {
			changed = v.(wire.TermMenu).MenuID != menuID
		}
		return changed
	})
	return changed
}

func (a *App) memberControlAllowed(ctx context.Context, s Session) bool {
	c, agent := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !agent {
		return true
	}
	// A coordinator has authority only over currently assigned member lanes,
	// even when it dispatched the member before a host handover.
	if caller := callerSessionOf(c); caller != "" && caller != s.ID && s.TaskID != "" && s.TaskRole == taskRoleMember && a.dossier != nil {
		if current, ok := a.sessions.Get(caller); ok && current.TaskID == s.TaskID && current.TaskLane != "" {
			if task, found := a.taskOf(s.TaskID); found && task.Owner == c.Owner && task.MainSessionID != caller {
				lane, exists, err := a.dossier.GetLane(ctx, task.Owner, task.ID, current.TaskLane)
				if err != nil {
					return false
				}
				if exists && lane.Role == "coordinator" && lane.SessionID == caller {
					return a.coordinatorSessionOf(nil, s) == caller
				}
			}
		}
	}
	if s.DispatchedBySession == "" && s.DispatchedByCredential == "" {
		return true
	}
	if caller := callerSessionOf(c); caller != "" {
		return caller == s.DispatchedBySession || a.sessionLedBy(s.ID, caller) || a.coordinatorSessionOf(nil, s) == caller
	}
	return c.ID != "" && c.ID == s.DispatchedByCredential
}

func (a *App) noteMemberMenu(ev wire.TermMenu, previous wire.TermMenu) {
	s, ok := a.sessions.Get(ev.SessionID)
	if !ok || !s.Running {
		return
	}
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return
	}
	if ev.MenuID == "" {
		if previous.MenuID != "" {
			a.emitLoopEvent(owner, sessiontools.EventSessionResumed, &s, "", "", map[string]any{"reason": "menu_changed", "source": "screen"}, "")
		}
		return
	}
	if ev.MenuID == previous.MenuID {
		return
	}
	a.emitLoopEvent(owner, sessiontools.EventSessionWaiting, &s, "", "", map[string]any{"reason": "menu", "kind": "menu", "source": "screen", "prompt": textx.SanitizeForNotify(ev.Prompt, 500), "menuId": ev.MenuID, "options": ev.Options}, "")
}
