package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
)

const (
	actionInsightsDefaultLimit          = 20
	actionInsightsMaxLimit              = 50
	actionInsightsRestrictedScanBatches = 5
)

type actionInsightCursor struct {
	State string `json:"s"`
	At    int64  `json:"t"`
	ID    string `json:"i"`
}

type actionInsightItem struct {
	ActionID    string     `json:"actionId"`
	Codename    string     `json:"codename"`
	Title       string     `json:"title"`
	State       string     `json:"state"`
	Kind        string     `json:"kind"`
	CreatedAt   time.Time  `json:"createdAt"`
	EndedAt     *time.Time `json:"endedAt,omitempty"`
	HasRetroDoc bool       `json:"hasRetroDoc"`
	MemberCount int        `json:"memberCount"`
	ReworkCount int        `json:"reworkCount"`
}

type actionInsightPage struct {
	Actions   []actionInsightItem `json:"actions"`
	NextAfter string              `json:"nextAfter,omitempty"`
}

func encodeActionInsightCursor(state string, at int64, id string) string {
	raw, _ := json.Marshal(actionInsightCursor{State: state, At: at, ID: id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeActionInsightCursor(after, state string) (*cursorPos, error) {
	raw, err := base64.RawURLEncoding.DecodeString(after)
	if err != nil {
		return nil, err
	}
	var c actionInsightCursor
	if json.Unmarshal(raw, &c) != nil || c.State != state || c.At <= 0 || !strings.HasPrefix(c.ID, "tk_") || !ids.ValidOpaqueID(c.ID, 64) {
		return nil, errors.New("invalid cursor")
	}
	return &cursorPos{Key: c.At, ID: c.ID}, nil
}

func actionInsightTaskKey(t AgentTask, state string) int64 {
	if state == "ended" {
		return agentTaskEndedKey(t)
	}
	return t.CreatedAt.UnixMicro()
}

// listActionInsights 是 kite_list_action_insights 的只读实现：固定 kind=codename，
// 按 ended=(history_at,id) / open=(created_at,id) 双游标分页；衍生字段走批量查询，不逐条读。
// 不限机器时每页最多 4 条查询（ListTasksPage、档案、分路、成员）；受限凭据按机器过滤，
// 最多扫 5 批（每批列表 + 成员）再加档案、分路、成员，上限 13 条。
func (a *App) listActionInsights(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		State *string `json:"state"`
		Kind  *string `json:"kind"`
		After string  `json:"after"`
		Limit *int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	state := "ended"
	if p.State != nil {
		switch *p.State {
		case "ended", "open":
			state = *p.State
		default:
			return nil, mcpFailure("mcp_input_invalid", "state")
		}
	}
	if p.Kind != nil && *p.Kind != "codename" {
		return nil, mcpFailure("mcp_input_invalid", "kind")
	}
	if len(p.After) > 1024 {
		return nil, mcpFailure("mcp_input_invalid", "after")
	}
	limit := actionInsightsDefaultLimit
	if p.Limit != nil {
		if *p.Limit < 1 || *p.Limit > actionInsightsMaxLimit {
			return nil, mcpFailure("mcp_input_invalid", "limit")
		}
		limit = *p.Limit
	}
	var after *cursorPos
	if p.After != "" {
		var err error
		after, err = decodeActionInsightCursor(p.After, state)
		if err != nil {
			return nil, mcpFailure("mcp_input_invalid", "after")
		}
	}
	if c.MachineMode == machineModeExhausted {
		return actionInsightPage{Actions: []actionInsightItem{}}, nil
	}
	if a.tasks == nil || a.dossier == nil {
		return nil, mcpFailure("request_unavailable", "")
	}
	restricted := len(c.Machines) > 0
	ended := state == "ended"
	page := []AgentTask{}
	hasMore := false
	nextAfter := ""
	if !restricted {
		list, err := a.tasks.ListTasksPage(ctx, c.Owner, AgentTaskPageQuery{Kind: "codename", Ended: ended, After: after, Limit: limit})
		if err != nil {
			return nil, mcpFailure("request_unavailable", "")
		}
		if len(list) > limit {
			hasMore, list = true, list[:limit]
		}
		page = list
	} else {
		cursor := after
		rawExhausted := false
		var lastScanned AgentTask
		for batches := 0; len(page) <= limit && batches < actionInsightsRestrictedScanBatches; batches++ {
			list, err := a.tasks.ListTasksPage(ctx, c.Owner, AgentTaskPageQuery{Kind: "codename", Ended: ended, After: cursor, Limit: limit})
			if err != nil {
				return nil, mcpFailure("request_unavailable", "")
			}
			if len(list) == 0 {
				rawExhausted = true
				break
			}
			moreRaw := len(list) > limit
			if moreRaw {
				list = list[:limit]
			}
			visible, err := a.filterActionInsightsScope(ctx, c, list)
			if err != nil {
				return nil, mcpFailure("request_unavailable", "")
			}
			page = append(page, visible...)
			lastScanned = list[len(list)-1]
			if !moreRaw {
				rawExhausted = true
				break
			}
			cursor = &cursorPos{Key: actionInsightTaskKey(lastScanned, state), ID: lastScanned.ID}
		}
		if len(page) > limit {
			hasMore, page = true, page[:limit]
		} else if !rawExhausted && lastScanned.ID != "" {
			hasMore = true
			nextAfter = encodeActionInsightCursor(state, actionInsightTaskKey(lastScanned, state), lastScanned.ID)
		}
	}
	ids := make([]string, len(page))
	for i, t := range page {
		ids[i] = t.ID
	}
	facts, err := a.tasks.ActionInsightFacts(ctx, c.Owner, ids)
	if err != nil {
		return nil, mcpFailure("request_unavailable", "")
	}
	members, err := a.tasks.ListMembersForTasks(ctx, c.Owner, ids)
	if err != nil {
		return nil, mcpFailure("request_unavailable", "")
	}
	out := actionInsightPage{Actions: make([]actionInsightItem, 0, len(page))}
	for _, t := range page {
		f := facts[t.ID]
		title := t.Title
		if title == "" {
			title = t.Codename
		}
		// 与复盘事实（详情页）同一套成员视图、同一口径：只数成员对话，不数主持与分路。
		memberCount := 0
		for _, m := range a.taskMemberViewsFrom(t, members[t.ID], a.taskSessions(t.ID)) {
			if m.Role == "member" {
				memberCount++
			}
		}
		out.Actions = append(out.Actions, actionInsightItem{
			ActionID: t.ID, Codename: t.Codename, Title: title, State: t.codenameState(), Kind: "codename",
			CreatedAt: t.CreatedAt, EndedAt: t.EndedAt,
			HasRetroDoc: f.HasRetroDoc, MemberCount: memberCount, ReworkCount: f.ReworkCount,
		})
	}
	if nextAfter == "" && hasMore && len(page) > 0 {
		last := page[len(page)-1]
		nextAfter = encodeActionInsightCursor(state, actionInsightTaskKey(last, state), last.ID)
	}
	out.NextAfter = nextAfter
	return out, nil
}

func (a *App) filterActionInsightsScope(ctx context.Context, c agentCredential, tasks []AgentTask) ([]AgentTask, error) {
	if c.MachineMode == machineModeExhausted {
		return []AgentTask{}, nil
	}
	if len(c.Machines) == 0 {
		return tasks, nil
	}
	if len(tasks) == 0 {
		return tasks, nil
	}
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	members, err := a.tasks.ListMembersForTasks(ctx, c.Owner, ids)
	if err != nil {
		return nil, err
	}
	out := make([]AgentTask, 0, len(tasks))
	for _, t := range tasks {
		known, allowed := false, true
		check := func(machineID string) {
			if machineID == "" {
				return
			}
			known = true
			if !a.agentMachineAllowed(c, machineID) {
				allowed = false
			}
		}
		if main, ok := a.sessions.Get(t.MainSessionID); ok {
			check(main.MachineID)
		}
		for _, m := range members[t.ID] {
			check(m.MachineID)
		}
		if known && allowed {
			out = append(out, t)
		}
	}
	return out, nil
}
