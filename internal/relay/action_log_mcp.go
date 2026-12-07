package relay

import (
	"context"
	"encoding/json"

	"github.com/lumenlanai/kite/kit/jsonx"
)

// action_log_mcp.go —— list_action_log：按游标分页读行动的运行记录。
//
// 续接包在 24 KB 里只带最近几条紧凑的运行记录；更早的、完整正文的，智能体凭它补读。
// 身份与续接包同源：resolveDossierTask 按账号找行动，别人的行动一律当不存在（action_not_found）。

const (
	actionLogPageDefault = 30
	actionLogPageMax     = 100
)

// actionLogPage 是一页运行记录，旧的在前、新的在后。
// NextAfter 只在这一页之后还有更新的记录时给出（编号恒大于 0），拿它当下一页的 after；
// Earlier 只在不带 after 取最新一页时有意义：前面还有更早的记录。
type actionLogPage struct {
	Items     []ActionLogEntry `json:"items"`
	NextAfter int64            `json:"nextAfter,omitempty"`
	Earlier   bool             `json:"earlier,omitempty"`
}

func (a *App) listActionLogTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		After *int64 `json:"after"`
		Limit int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.Limit < 0 || p.Limit > actionLogPageMax || (p.After != nil && *p.After < 0) {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	return pageActionLog(ctx, a.dossier, c.Owner, t.ID, p.After, p.Limit)
}

// pageActionLog：after 为空取最新的一页（仓储的 ListLogTail），否则取编号大于 after 的下一页（ListLogAfter）。
// 多读一条只为判断后面 / 前面还有没有，不会多返回。内存与 MySQL 两种仓储共用这一段，测试两边各跑一遍。
func pageActionLog(ctx context.Context, store ActionDossierStore, owner, taskID string, after *int64, limit int) (actionLogPage, error) {
	if limit == 0 {
		limit = actionLogPageDefault
	}
	out := actionLogPage{Items: []ActionLogEntry{}}
	if after == nil {
		list, err := store.ListLogTail(ctx, owner, taskID, limit+1)
		if err != nil {
			return actionLogPage{}, err
		}
		if len(list) > limit {
			out.Earlier, list = true, list[len(list)-limit:]
		}
		out.Items = append(out.Items, list...)
		return out, nil
	}
	list, err := store.ListLogAfter(ctx, owner, taskID, *after, limit+1)
	if err != nil {
		return actionLogPage{}, err
	}
	if len(list) > limit {
		list = list[:limit]
		out.NextAfter = list[len(list)-1].ID
	}
	out.Items = append(out.Items, list...)
	return out, nil
}
