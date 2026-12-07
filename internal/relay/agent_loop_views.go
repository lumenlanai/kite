package relay

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// agent_loop_views.go —— MCP 的 get / list / withdraw_decision 对待看记录（vw_，kind=view）的形状与规则
// 。工具与别名按 G 路迁移设计统一执行，这里只让 view 支持落在当时生效的名字上。
//
// 读工具只读、不产生副作用；撤回是参与者级：某一方撤回只退出自己，最后一个未撤回的参与者撤回时整条才变 withdrawn。

// viewVisibleTo：发问方（参与者）总能看到自己问过的；其余按机器范围（与提问同一规则）。
func (a *App) viewVisibleTo(c agentCredential, v AgentView) bool {
	if viewParticipantOf(c, v) {
		return true
	}
	return a.agentMachineAllowed(c, v.MachineID)
}

// viewCallerIdentity 是调用方在参与者表里的身份：会话内智能体 = 会话 ID；远程凭据 = 凭据 ID。
func viewCallerIdentity(c agentCredential) ViewParticipant {
	if sid := callerSessionOf(c); sid != "" {
		return ViewParticipant{SessionID: sid}
	}
	return ViewParticipant{Credential: c.ID}
}

func viewParticipantOf(c agentCredential, v AgentView) bool {
	k := viewCallerIdentity(c).key()
	if k == "" {
		return false
	}
	for _, p := range v.Participants {
		if p.key() == k {
			return true
		}
	}
	return false
}

// viewToolView 是 MCP 侧的待看记录形状：与网页同源，另给一句「这意味着什么」。
func (a *App) viewToolView(v AgentView) map[string]any {
	status := v.EffectiveStatus()
	out := map[string]any{
		"decisionId": v.ID, "kind": decisionKindView, "status": status,
		"view": map[string]any{
			"port": v.Port, "path": v.Path, "title": v.Title, "note": v.Note,
			"machine": a.machineLabelFor(v.MachineID), "agent": v.Agent, "revision": v.Revision,
		},
		"createdAt": v.CreatedAt, "expiresAt": v.ExpiresAt, "participants": v.ActiveParticipants(),
	}
	if v.ReviewFocus != nil {
		// 评审重点原样读回：智能体凭它核对用户卡上现在写的是什么。
		out["view"].(map[string]any)["reviewFocus"] = v.ReviewFocus
	}
	if v.SurfacedAt != nil {
		out["shownAt"] = v.SurfacedAt
	}
	switch status {
	case decisionPending:
		out["meaning"] = "仍在等用户；他还没点开这一页。这不是拒绝。"
		if v.SurfacedAt != nil {
			out["meaning"] = "仍在等用户；提醒已出现在他的屏幕上，不代表他看过这一页。这不是拒绝。"
		}
	case decisionAnswered:
		out["openedAt"] = v.ResolvedAt
		out["meaning"] = "用户已从云鸢点开这一页（云鸢已为他签发进入票）；不保证页面渲染了、他看完了。"
	case decisionExpired:
		out["meaning"] = "过期了，用户没处理（这不是拒绝）。"
	case decisionWithdrawn:
		if v.ResolvedBy == decisionByUser {
			out["meaning"] = "用户说不用看了。"
		} else {
			out["meaning"] = "已撤回。"
		}
	}

	if a.viewReviews != nil {
		if r, ok, e := a.viewReviews.store.get(context.Background(), v.Owner, v.ID); e == nil && ok {
			doc, _ := a.viewReviews.doc(context.Background(), v, r, false)
			doc.Draft = nil
			out["view"].(map[string]any)["review"] = doc
			if r.State == "submitted" {
				out["status"] = decisionAnswered
				out["answer"] = "reviewed"
				out["meaning"] = agenttext.T(agenttext.ZH, "review.agent_loop_views.1", nil)
			} else if status == decisionPending {
				switch r.State {
				case "waiting":
					out["meaning"] = agenttext.T(agenttext.ZH, "review.agent_loop_views.2", nil)
				case "capturing":
					out["meaning"] = agenttext.T(agenttext.ZH, "review.agent_loop_views.3", nil)
				case "ready", "partial":
					out["meaning"] = agenttext.T(agenttext.ZH, "review.agent_loop_views.4", nil)
				case "failed":
					out["meaning"] = agenttext.T(agenttext.ZH, "review.agent_loop_views.5", nil)
				}
			}
		}
	}
	return out
}

func (a *App) viewToolGet(ctx context.Context, c agentCredential, id string) (any, error) {
	v, found, err := a.views.Get(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || !a.viewVisibleTo(c, v) {
		return nil, errors.New("not_found")
	}
	return a.viewToolView(v), nil
}

func (a *App) viewToolList(ctx context.Context, c agentCredential, pendingOnly bool, limit int) ([]map[string]any, error) {
	filter := viewFilterAll
	if pendingOnly {
		filter = viewFilterPending
	}
	list, err := a.views.List(ctx, c.Owner, filter, limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	out := []map[string]any{}
	for _, v := range list {
		if a.viewVisibleTo(c, v) {
			item := a.viewToolView(v)
			if a.viewReviews != nil {
				if r, ok, e := a.viewReviews.store.get(ctx, c.Owner, v.ID); e == nil && ok {
					item["view"].(map[string]any)["review"] = r.summary(v, a.viewReviews.now())
				}
			}
			out = append(out, item)
		}
	}
	return out, nil
}

// viewToolWithdraw 是参与者级撤回：
//
//	{result:"withdrawn_participant", status:"pending", remaining:n} —— 只退出了自己，还有别的发问方在要
//	{result:"withdrawn", status:"withdrawn"}                       —— 最后一个发问方撤回，整条撤下
//
// 没有会话的本机调用、凭据轮换后的新凭据不是参与者，返回 not_asker；用户本人「不用看了」不受影响。
func (a *App) viewToolWithdraw(ctx context.Context, c agentCredential, id string) (any, error) {
	v, found, err := a.views.Get(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || !a.viewVisibleTo(c, v) {
		return nil, errors.New("not_found")
	}
	res, err := a.views.Withdraw(ctx, c.Owner, id, viewCallerIdentity(c))
	if err != nil {
		a.log.Warn("relay: 撤回待看记录失败", zap.String("view", id), zap.Error(err))
		return nil, errors.New("request_unavailable")
	}
	switch res.Kind {
	case viewOpNotFound:
		return nil, errors.New("not_found")
	case viewOpNotAsker:
		return nil, errors.New("not_asker")
	case viewOpBusyOpening:
		// 用户正在打开这一页：不能在这一刻撤回，几秒后再试。
		return nil, errors.New("view.busy_opening")
	case viewOpFinal:
		return a.viewToolView(res.View), nil
	}
	out := a.viewToolView(res.View)
	if res.Kind == viewOpWithdrawn {
		out["result"] = "withdrawn"
		a.broadcastView(c.Owner, res.View)
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelAsk, MachineID: res.View.MachineID, Actor: c.Owner,
			Target: fmt.Sprintf("port=%d", res.View.Port), Result: "ok", Detail: "withdrawn view=" + id + " by=asker",
		})
		out["meaning"] = "已撤回，用户的「等你决定」里不再有这一页。"
		return out, nil
	}
	out["result"] = "withdrawn_participant"
	out["remaining"] = res.Remaining
	out["meaning"] = fmt.Sprintf("你已退出这一页的请求；还有 %d 个发问方在要它，所以它仍留在用户那里。", res.Remaining)
	return out, nil
}
