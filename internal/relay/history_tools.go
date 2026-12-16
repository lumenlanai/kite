package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 历史检索的三个 MCP 工具：list_history / search_history / read_conversation。
// 与网页接口同一份数据与同一套权限；界面与智能体看到的是同一状态。

// historyToolList 与左栏历史分组同序（history_at 倒序）。
func (a *App) historyToolList(ctx context.Context, owner string, p sessionToolArgs) (any, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	q := AgentTaskPageQuery{Kind: "all", Ended: true, Limit: limit}
	// after is the last action ID returned by this tool. Resolve it into the
	// same history-time cursor as Web before limiting the next page.
	if p.After != "" {
		previous, found, err := a.tasks.GetTask(ctx, p.After)
		if err != nil {
			return nil, fmt.Errorf("%s", wire.HistoryErrUnavailable)
		}
		if found && previous.Owner == owner && previous.DeletedAt == nil && previous.EndedAt != nil {
			q.After = &cursorPos{Key: agentTaskEndedKey(previous), ID: previous.ID}
		}
	}
	tasks, err := a.tasks.ListTasksPage(ctx, owner, q)
	if err != nil {
		return nil, fmt.Errorf("%s", wire.HistoryErrUnavailable)
	}
	hasMore := len(tasks) > limit
	if hasMore {
		tasks = tasks[:limit]
	}
	members := map[string][]AgentTaskMember{}
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	if len(ids) > 0 {
		members, err = a.tasks.ListMembersForTasks(ctx, owner, ids)
		if err != nil {
			return nil, fmt.Errorf("%s", wire.HistoryErrUnavailable)
		}
	}
	items := make([]wire.HistorySessionItem, 0, len(tasks))
	next := ""
	for _, t := range tasks {
		if p.MachineID != "" || (p.Agent != "") {
			if !taskHasMachineAgent(members[t.ID], p.MachineID, p.Agent) {
				continue
			}
		}
		item := wire.HistorySessionItem{
			ActionID:  t.ID,
			Title:     t.Title,
			Outcome:   t.EndNote,
			EndedAt:   unixMilli(t.EndedAt),
			HistoryAt: historyAtOf(t),
		}
		for _, m := range members[t.ID] {
			state := ""
			if _, st, found := a.currentRecord(ctx, owner, m.SessionID); found {
				state = st.State
			}
			if state == "" {
				state = wire.ConvRecordStateNone
			}
			item.Conversations = append(item.Conversations, wire.HistoryConversation{
				SessionID: m.SessionID, Role: m.Role, MachineID: m.MachineID, Agent: m.Agent,
				StartedAt: unixMilli(&m.StartedAt), EndedAt: unixMilli(m.EndedAt), Record: state,
			})
		}
		items = append(items, item)
		next = t.ID
	}
	if !hasMore {
		next = ""
	}
	page := wire.HistorySessionPage{Items: items, Next: next}
	if db := a.sqlDB(); db != nil {
		progress, err := legacyRecordProgress(ctx, db, &owner)
		if err != nil {
			return nil, fmt.Errorf("%s", wire.HistoryErrUnavailable)
		}
		page.LegacyRecords = &progress
	}
	return page, nil
}

func taskHasMachineAgent(members []AgentTaskMember, machineID, agent string) bool {
	for _, m := range members {
		if (machineID == "" || m.MachineID == machineID) && (agent == "" || m.Agent == agent) {
			return true
		}
	}
	return false
}

func unixMilli(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

// historyToolSearch 与网页 /v1/history/search 同一份实现。
func (a *App) historyToolSearch(ctx context.Context, owner string, p sessionToolArgs) (any, error) {
	page, err := a.searchHistory(ctx, owner, p.Query, p.Limit, p.After)
	if err != nil {
		if err.Error() == wire.HistoryErrInvalidQuery {
			return nil, fmt.Errorf("%s", wire.HistoryErrInvalidQuery)
		}
		return nil, fmt.Errorf("%s", wire.HistoryErrUnavailable)
	}
	return page, nil
}
