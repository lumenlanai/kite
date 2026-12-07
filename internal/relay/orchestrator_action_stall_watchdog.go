package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
)

// ── 卡死行动的收敛────────────────────────────────────────────
//
// 🔴 一场没有人会再推它一下的行动，必须自己走到终态。
//
// 2026-09-02 在生产上查到：一场 2026-08-19 建的委托行动到那天仍是 `running`——它的领队调用
// 6 次全部 failed（最后一次在 08-19 08:17），唯一的工单停在 `needs_review` 从此没动过，
// 而它的名额预留**每 2 分钟续租一次、续了 14 天**，占着账号级并发的 4/16。
//
// 两侧代码当时都在「正确工作」：
//   - 预留对账（reconcileActionSlotReservations）的回收判据是「行动进终态或被暂停」，
//     这场行动两条都不占，于是每一轮都判定「它还活着」，照常续租；
//   - 的领队调用 watchdog 收敛的是「开始了却没回来」的调用，
//     而这场的调用全都已经是 failed 终态——它们不悬挂，**悬挂的是行动本身**。
//
// 谁都看不见它，因为谁都只看自己那一半。这里补的是那个没人负责的判断：
// **既没有在途的领队调用，也没有任何还能往前走的工单，而且已经这样待了够久 → 它不会自己动了。**

const (
	// actionStallGrace 是「多久没有任何动静就算卡死」。
	//
	// 取值要比一次领队调用的整个生命周期更长：领队调用的 deadline 是 1 小时，加上失败退避与
	// 下一轮巡检，90 分钟是「正常推进绝不会撞到、真卡死又不会拖太久」的位置。
	// 宁可晚一点收敛，也不能把一场正在慢慢跑的行动判死。
	actionStallGrace = 90 * time.Minute
	// leadCallDeadlineGrace 与 的调用 watchdog 同口径：deadline 再宽限一点，
	// 免得把刚好在收尾的那一次调用当成不存在。
	leadCallDeadlineGrace = 30 * time.Second
)

// reconcileStalledActionProjects 把「不会再自己动」的行动收敛掉，并归还它占着的名额。
//
// 它与预留对账挂在同一条巡检循环上：对账式收敛比在每条路径上都记得处理一次可靠得多——
// 漏掉任何一条，行动就会一直挂着，而它占的名额会把同账号的其它行动一起饿死。
func (a *App) reconcileStalledActionProjects(ctx context.Context, owner string) {
	if a.actionRuntime == nil {
		return
	}
	projects, err := a.actionRuntime.ListLiveProjects(ctx, owner)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, project := range projects {
		if !actionProjectStallCandidate(project, now) {
			continue
		}
		if a.actionProjectHasLiveLeadCall(ctx, owner, project.ID, now) {
			continue
		}
		if a.actionProjectHasAdvanceableOrder(ctx, owner, project.ID) {
			continue
		}
		a.settleStalledActionProject(ctx, owner, project)
	}
}

// actionProjectStallCandidate 先按状态与静默时长粗筛。
//
// 🔴 只看 running。等人拍板（waiting_decision）、等名额（waiting_resource）、被暂停（paused）
// 都有各自明确的出口与提醒，把它们一并收敛等于替用户做决定——那比卡着更糟。
func actionProjectStallCandidate(project ActionProject, now time.Time) bool {
	if project.State != ActionProjectRunning {
		return false
	}
	if project.UpdatedAt.IsZero() {
		return false
	}
	return now.Sub(project.UpdatedAt.UTC()) >= actionStallGrace
}

// actionProjectHasLiveLeadCall 说明还有一次领队调用真的在途。
//
// 只认「还没到 deadline」的 running：一条永远停在 running 的记录说明那个进程早就没了，
// 那正是要收敛的情形，不能让它反过来给行动续命。
func (a *App) actionProjectHasLiveLeadCall(
	ctx context.Context, owner, projectID string, now time.Time,
) bool {
	invocations, err := a.actionRuntime.ListLeadInvocations(ctx, owner, projectID, 50)
	if err != nil {
		// 读不到就当它还活着：宁可晚一轮收敛，也不能凭一次读失败把行动判死。
		return true
	}
	for _, invocation := range invocations {
		if leadCallStillLive(invocation, now) {
			return true
		}
	}
	return false
}

// leadCallStillLive 判断单条领队调用记录此刻是否真的在途。
func leadCallStillLive(invocation LeadInvocation, now time.Time) bool {
	if invocation.Outcome != LeadInvocationOutcomeRunning {
		return false
	}
	if invocation.Deadline.IsZero() {
		return false
	}
	return now.Before(invocation.Deadline.UTC().Add(leadCallDeadlineGrace))
}

// actionProjectHasAdvanceableOrder 说明还有工单在动、或马上就要动。
//
// 🔴 「等领队来看」的那些状态（needs_review / reported / changes_requested）**不算**能推进。
// 它们等的是领队，而调用那一侧已经确认没有在途调用了——两个条件合起来才是
// 「没有人会再来推它」。单看工单会把 2026-08-19 那场判成还活着：它的工单正停在
// needs_review 上，等一个再也不会来的领队。
func (a *App) actionProjectHasAdvanceableOrder(ctx context.Context, owner, projectID string) bool {
	orders, err := a.actionRuntime.ListWorkOrders(ctx, owner, projectID, 200)
	if err != nil {
		return true
	}
	for _, order := range orders {
		if orderStateIsAdvanceable(order.State) {
			return true
		}
	}
	return false
}

// orderStateIsAdvanceable 说明这个工单状态代表「真的在动，或马上就要动」。
//
// 🔴 等领队来看的那些状态一律不算：needs_review / reported / changes_requested 等的是
// 领队，而卡死判据的另一半已经确认没有在途领队调用了。两个条件合起来才是「没人会再来推它」。
func orderStateIsAdvanceable(state string) bool {
	switch state {
	case WorkOrderQueued, WorkOrderDispatching, WorkOrderRunning:
		return true
	default:
		return false
	}
}

// settleStalledActionProject 把卡死的行动落到 failed，并按 C4 先要一句结论。
func (a *App) settleStalledActionProject(ctx context.Context, owner string, project ActionProject) {
	// 重读一遍：巡检拿到的是列表快照，这中间可能已经有人推动过它。
	current, found, err := a.actionRuntime.GetProject(ctx, owner, project.ID)
	if err != nil || !found || current.State != ActionProjectRunning {
		return
	}
	project = current
	// 巡检循环给的是 20 秒 ctx，而收口调用要几分钟——不换一份预算，这里连收敛本身都做不成。
	settleCtx, cancelSettle := actionSettleContext(ctx, project.OrchestratorSnapshot.Effort)
	defer cancelSettle()
	ctx = settleCtx
	_, nodes, _, nodesErr := a.actionRuntime.GetActionPlan(ctx, owner, project.ID, 0)
	if nodesErr != nil {
		nodes = nil
	}
	a.log.Warn("relay: 行动没有任何在途调用与可推进工单，按卡死收敛",
		zap.String("project", project.ID),
		zap.Time("updatedAt", project.UpdatedAt),
		zap.Duration("idle", time.Since(project.UpdatedAt.UTC())))
	if strings.TrimSpace(project.FinalAnswer) == "" {
		if answer := a.requestLeadCloseoutAnswer(
			ctx, owner, project, nodes, ActionProjectFailed,
		); answer != "" {
			a.recordActionFinalAnswer(ctx, owner, project.ID, answer)
			if refreshed, ok, getErr := a.actionRuntime.GetProject(ctx, owner, project.ID); getErr == nil && ok {
				project = refreshed
			}
		}
	}
	project.State = ActionProjectFailed
	if _, updateErr := a.actionRuntime.UpdateProject(ctx, project); updateErr != nil {
		a.log.Warn("relay: 卡死行动落终态失败",
			zap.String("project", project.ID), zap.Error(updateErr))
		return
	}
	// 名额立刻还回去——它被占住的那 14 天正是这条判断缺失的代价。
	a.releaseActionSlotReservation(ctx, owner, project.ID)
	// 工单也要一起收。 这里只做了一半：ap_del_ext_f4d4ee20 被判
	// failed、名额还了，它那张 needs_review 的工单却留到了今天。
	a.retireOpenWorkOrdersOfSettledProject(ctx, owner, project.ID)
	a.emitAttention(attentionEmission{
		accountID:       owner,
		kind:            AttentionSettled,
		notifType:       notify.TypeActionSettled,
		eventID:         "settled:" + project.ID + ":" + ActionProjectFailed,
		actionProjectID: project.ID,
		actionTitle:     project.Title,
	})
}
