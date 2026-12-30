package relay

import (
	"context"

	"github.com/lumenlanai/kite/wire"
)

// 行动进展推送。
//
// 🔴 此前行动中心只有两条得知进展的路：等满 30 秒的整页刷新，或者人自己去点刷新。
// 于是一个节点五秒钟就跑完了，界面上还要再躺半分钟——用户看到的是「卡住了」，
// 实际是没人告诉它。
//
// 推送**只说「这个行动动了」**，不带业务正文：正文以读接口为准。这样推送丢了也只是慢一点
// （低频兜底刷新仍在），不会出现界面据一条过期推送渲染出错误状态。

// pushActionProgress 把「这场行动动了」推给它的 owner。
//
// 只推给 owner 自己：行动里有目标、机器名与过程摘要，不该定向错人。
func (a *App) pushActionProgress(ctx context.Context, owner string, project ActionProject) {
	if a.hub == nil || owner == "" || project.ID == "" {
		return
	}
	payload := wire.ActionProgress{
		ProjectID: project.ID, Revision: project.Revision, State: project.State,
	}
	if a.actionRuntime != nil {
		if _, nodes, found, err := a.actionRuntime.GetActionPlan(
			ctx, owner, project.ID, 0,
		); err == nil && found {
			payload.Done, payload.Total = actionPlanProgress(nodes)
		}
	}
	frame, err := wire.NewFrame(wire.TypeActionProgress, payload)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(frame, func(actor string) bool { return actor == owner })
	a.announceAppEvent(owner, "action", project.ID)
}

// actionAttentionSnapshot 算出这个账号此刻「有几场行动在等你拍板」（的口径）。
//
// 读接口与推送共用同一个算法：推出去的数字与用户主动回源拿到的必须是同一个数。
func (a *App) actionAttentionSnapshot(ctx context.Context, actor string) (wire.ActionAttention, error) {
	out := wire.ActionAttention{ProjectIDs: []string{}}
	var counts []PendingActionDecisionCount
	if a.actionRuntime != nil {
		rows, err := a.actionRuntime.CountPendingActionDecisions(ctx, actor, 200)
		if err != nil {
			return out, err
		}
		counts = rows
	}
	for _, row := range counts {
		project, found, projectErr := a.actionRuntime.GetProject(ctx, actor, row.ProjectID)
		if projectErr != nil {
			return out, projectErr
		}
		if !found || !actionProjectVisibleInCenter(project) {
			continue
		}
		if actionProjectTerminal(row.State) || row.State == ActionProjectPaused {
			continue
		}
		if row.Pending <= 0 {
			continue
		}
		out.Waiting += row.Pending
		out.ProjectIDs = append(out.ProjectIDs, row.ProjectID)
	}
	// 受控工作流行动：停下来等人的每一场算一件。
	if a.workflows != nil {
		runs, err := a.waitingWorkflowRuns(ctx, actor)
		if err != nil {
			return out, err
		}
		for _, run := range runs {
			if workflowStatusWaiting(run.Status) {
				out.Waiting++
				out.ProjectIDs = append(out.ProjectIDs, run.ID)
			}
		}
	}
	return out, nil
}

// pushActionAttention 把权威的「在等你拍板」数字推给这个账号在线的每一个网页。
//
// 🔴 三个时刻都要推：提问出现、提问被答复、提问被作废。少推「答复」那一刻，就是 2026-09-05
// 那颗灭不掉的红点——答复来自手机或另一个标签页时，这边只会一直亮着。
func (a *App) pushActionAttention(ctx context.Context, owner string) {
	if a.hub == nil || owner == "" {
		return
	}
	snapshot, err := a.actionAttentionSnapshot(ctx, owner)
	if err != nil {
		return
	}
	frame, err := wire.NewFrame(wire.TypeActionAttention, snapshot)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(frame, func(actor string) bool { return actor == owner })
	a.announceAppEvent(owner, "action", "")
}
