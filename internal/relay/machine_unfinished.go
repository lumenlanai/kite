package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 一台电脑上「还没结束的会话」。设备卡上的个数、点开的弹框、智能体读到的清单都出自这里，
// 和 daemon 判断「更新要等谁」用的是同一份清单（daemon 随心跳上报的 upgradeBlockers）：
//   - sessions：这台电脑上所有没结束的会话（含不拦更新的），每个带「是否拦着更新」和原因；
//   - updateBlockers：拦着更新的事项，就是 daemon 上报的那份清单，逐项补上会话信息；个数等于机器快照里的 upgradeWaitingSessions。
//
// 结束一个会话走已有的会话关闭（先预览后确认，重复结束不报错），这里不另开一条。
const wbListMachineUnfinished = "kite_list_machine_unfinished_sessions"

// unfinishedSessionRow 是一个没结束的会话。
type unfinishedSessionRow struct {
	SessionID     string               `json:"sessionId"`
	Title         string               `json:"title,omitempty"`
	Agent         string               `json:"agent"`
	Model         string               `json:"model,omitempty"`
	Effort        string               `json:"effort,omitempty"`
	StartedAt     time.Time            `json:"startedAt"`
	Action        *unfinishedActionRef `json:"action,omitempty"`
	Running       bool                 `json:"running"`
	Navigable     bool                 `json:"navigable"`
	BlocksUpdate  bool                 `json:"blocksUpdate"`
	BlockReason   string               `json:"blockReason,omitempty"`
	Activity      string               `json:"activity,omitempty"`
	WorkingReason string               `json:"workingReason,omitempty"`
}

type unfinishedActionRef struct {
	ID       string `json:"id"`
	Codename string `json:"codename,omitempty"`
}

// updateBlockerRow 是 daemon 上报的一项拦更新事项，会话类的补上会话信息。
type updateBlockerRow struct {
	Reason  string                `json:"reason"`
	JobID   string                `json:"jobId,omitempty"`
	Session *unfinishedSessionRow `json:"session,omitempty"`
	// SessionID 总是原样带上：relay 不认识这个会话（刚起、已清理）时 Session 为空，清单个数依然是 daemon 报的个数。
	SessionID string `json:"sessionId,omitempty"`
}

type machineUnfinishedView struct {
	MachineID string `json:"machineId"`
	Online    bool   `json:"online"`
	// BlockersKnown=false：daemon 还没报（旧版本或刚接入）。这时 updateBlockers 为空数组但不代表没有事项在拦，调用方别显示 0。
	BlockersKnown  bool                   `json:"blockersKnown"`
	UpdateBlockers []updateBlockerRow     `json:"updateBlockers"`
	Sessions       []unfinishedSessionRow `json:"sessions"`
}

// sessionUnfinished：没结束 = 没有结束时间，且还在跑或挂起等重连（挂起的会话可恢复，不算结束）。
func sessionUnfinished(s Session) bool {
	return s.EndedAt == nil && (s.Running || s.SuspendedAt != nil)
}

func (a *App) unfinishedRow(s Session, blocks map[string]string) unfinishedSessionRow {
	s = a.decorateSessionView(nil, s)
	row := unfinishedSessionRow{
		SessionID: s.ID, Title: s.Title, Agent: s.Agent, Model: s.Model, Effort: s.Effort, StartedAt: s.StartedAt,
		Running: s.Running, Navigable: true, // relay 认得、账号又可访问的会话，控制台里都有页面可跳
	}
	if s.Action != nil {
		row.Action = &unfinishedActionRef{ID: s.Action.ID, Codename: s.Action.Codename}
	}
	if reason, ok := blocks[s.ID]; ok {
		row.BlocksUpdate, row.BlockReason = true, reason
	}
	if m, ok := a.registry.Get(s.MachineID); ok && m.UpgradeBlockersKnown {
		if reason, working, known := a.sessionUpdateActivity(s, m.UpgradeBlockers, a.sessions.now()); known {
			row.Activity, row.BlocksUpdate = "idle", working
			if !working {
				row.BlockReason = ""
			}
			if working {
				row.Activity, row.WorkingReason, row.BlocksUpdate = "working", reason, true
				if row.BlockReason == "" {
					row.BlockReason = "active"
				}
			}
		}
	}
	return row
}

func (a *App) machineUnfinished(owner, machineID string) (machineUnfinishedView, error) {
	m, err := a.ownedMachine(owner, machineID)
	if err != nil {
		switch err.Error() {
		case "not_found":
			err = errMachineNotFound
		case "not_owner":
			err = errMachineNotOwned
		default:
			err = errInvalidArguments
		}
		return machineUnfinishedView{}, err
	}
	blocks := map[string]string{}
	for _, b := range m.UpgradeBlockers {
		if b.SessionID != "" {
			blocks[b.SessionID] = b.Reason
		}
	}
	view := machineUnfinishedView{
		MachineID: m.ID, Online: m.Online, BlockersKnown: m.UpgradeBlockersKnown,
		UpdateBlockers: []updateBlockerRow{}, Sessions: []unfinishedSessionRow{},
	}
	byID := map[string]unfinishedSessionRow{}
	for _, s := range a.sessions.ListByMachine(m.ID) {
		if !sessionUnfinished(s) || !a.sessionAccessibleTo(owner, s.ID) {
			continue
		}
		row := a.unfinishedRow(s, blocks)
		byID[s.ID] = row
		view.Sessions = append(view.Sessions, row)
	}
	sort.Slice(view.Sessions, func(i, j int) bool {
		if !view.Sessions[i].StartedAt.Equal(view.Sessions[j].StartedAt) {
			return view.Sessions[i].StartedAt.After(view.Sessions[j].StartedAt)
		}
		return view.Sessions[i].SessionID < view.Sessions[j].SessionID
	})
	for _, b := range m.UpgradeBlockers {
		row := updateBlockerRow{Reason: b.Reason, JobID: b.JobID, SessionID: b.SessionID}
		if s, ok := byID[b.SessionID]; ok && b.SessionID != "" {
			s := s
			row.Session = &s
		}
		view.UpdateBlockers = append(view.UpdateBlockers, row)
	}
	return view, nil
}

// upgradeWaitingCount 是「更新在等几个事项结束」的唯一读法：个数只在 daemon 报了清单（known）时才有意义，
// known=false 是「不知道」而不是 0——旧版本 daemon 从不上报，刚接入的也要等到第一次心跳。
// B 是 relay 的运行中活动会话与在途启动的并集；daemon blocker 列表仍单独提供。
func upgradeWaitingCount(m Machine) (n int, known bool) {
	if !m.UpgradeBlockersKnown || m.UpdateUnavailable == "activity_unknown" {
		return 0, false
	}
	return m.UpgradeWaitingSessions, true
}

func (a *App) getMachineUnfinished(c *gin.Context) {
	actor := webActor(c)
	view, err := a.machineUnfinished(actor, c.Param("id"))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func machineUnfinishedTool() sessiontools.Tool {
	return sessiontools.Tool{
		Annotations: &sessiontools.ToolAnnotations{ReadOnlyHint: true}, Name: wbListMachineUnfinished,
		Description: "对话（工具里叫 session）：List the conversations that have not ended on one computer (machineId): title, agent, start time, the session each belongs to, whether the console can open it (navigable) and whether it is holding back the computer's update (blocksUpdate with blockReason: shell / active / awaiting_input). " +
			"updateBlockers is the daemon-reported list (a running release job appears there with jobId and no conversation); the working conversation count also includes relay turn and question state and pending starts. blockersKnown=false means the computer has not reported activity yet, do not read the empty list as zero. " +
			"To end a conversation use close_session (preview first, then confirm; ending an already ended conversation is not an error). Read only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"machineId": map[string]any{"type": "string", "maxLength": 160}}, "required": []string{"machineId"}, "additionalProperties": false},
	}
}

func (a *App) machineUnfinishedToolCall(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args struct {
		MachineID string `json:"machineId"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil || args.MachineID == "" || len(args.MachineID) > 160 {
		return nil, errInvalidArguments
	}
	if !machineInCredentialScope(ctx, args.MachineID) {
		return nil, errors.New("machine_scope_denied")
	}
	view, err := a.machineUnfinished(owner, args.MachineID)
	if err != nil {
		return nil, purposeToolError(err)
	}
	return view, nil
}
