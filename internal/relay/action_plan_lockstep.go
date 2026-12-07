package relay

// 节点与工单的同步纪律。
//
// 🔴 在此之前节点状态有两个来源：落库的那一份，与每轮从「该节点最新一张工单」推导出来的那一份，
// 由 syncActionPlanNodes 负责互译。每条新的生命周期（redo、在跑时 skip、作废、尝试用尽、原样保留即重试）
// 都需要在推导逻辑中新增例外分支。
// 工单 cancelled 映射成空串这一条最能说明问题：库里分不清「这一步不做了」和「这张单没派出去、要重来」。
//
// 现在只有一个来源：**仓储是节点执行状态的唯一写者**。每一次改工单状态的仓储写（两版仓储、每个方法）
// 在同一事务里按这张唯一的映射表回写**绑定到这张单**的节点；建单即绑定。harness 不再推断，只校验。
// 取消带上理由，映射表据此分流；节点有自己的迁移表，显式改节点状态的入口按它把关。

// 工单被取消的理由。它决定绑定节点的去向，由取消它的那条路径写下。
const (
	// WorkOrderCancelStep：这一步不做了（用户取消 / 领队跳过）→ 节点 skipped。
	WorkOrderCancelStep = "step"
	// WorkOrderCancelDiscard：这张单没派出去、这一步要重来 → 节点回 pending 并解绑。
	WorkOrderCancelDiscard = "discard"
	// WorkOrderCancelSuperseded：被新单 / 推倒重做取代 → 不动节点（它早已解绑或指向新单）。
	WorkOrderCancelSuperseded = "superseded"
	// WorkOrderCancelProject：整场行动收口时收掉的遗留单 → 不动节点（终态行动的节点按当时的样子留着）。
	WorkOrderCancelProject = "project"
)

func validWorkOrderCancelReason(reason string) bool {
	switch reason {
	case "", WorkOrderCancelStep, WorkOrderCancelDiscard, WorkOrderCancelSuperseded, WorkOrderCancelProject:
		return true
	default:
		return false
	}
}

// validWorkOrderCancelReasonTransition：理由只在取消那一刻写下，之后不改；没取消就不该有理由。
func validWorkOrderCancelReasonTransition(current, next WorkOrder) bool {
	if next.State != WorkOrderCancelled {
		return next.CancelReason == ""
	}
	if current.State == WorkOrderCancelled {
		return next.CancelReason == current.CancelReason
	}
	return validWorkOrderCancelReason(next.CancelReason)
}

// planNodeLockstep 是映射表给出的一次回写：节点该进哪个状态、要不要解绑。
type planNodeLockstep struct {
	state  string
	unbind bool
}

// planNodeStateForOrder 是**唯一**一张「工单状态 → 节点状态」映射表。
//
// 第二个返回值为 false 表示这次工单迁移不动节点（取消而理由是 superseded / project / 空）。
func planNodeStateForOrder(order WorkOrder) (planNodeLockstep, bool) {
	switch order.State {
	case WorkOrderQueued, WorkOrderDispatching:
		return planNodeLockstep{state: ActionPlanNodeDispatching}, true
	case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested,
		WorkOrderNeedsReview, WorkOrderBlocked:
		return planNodeLockstep{state: ActionPlanNodeRunning}, true
	case WorkOrderAccepted:
		return planNodeLockstep{state: ActionPlanNodeDone}, true
	case WorkOrderFailed:
		return planNodeLockstep{state: ActionPlanNodeFailed}, true
	case WorkOrderCancelled:
		switch order.CancelReason {
		case WorkOrderCancelStep:
			return planNodeLockstep{state: ActionPlanNodeSkipped}, true
		case WorkOrderCancelDiscard:
			return planNodeLockstep{state: ActionPlanNodePending, unbind: true}, true
		}
		return planNodeLockstep{}, false
	default:
		return planNodeLockstep{}, false
	}
}

// actionPlanNodeTransitionAllowed 是节点自己的迁移表。
//
// 它与工单迁移表是同构的：工单每一条合法迁移经映射表落到节点上都合法（仓储回写走的正是这条路）。
// 这张表把关的是**显式**改节点状态的入口（UpdateActionPlanNodeState）：派发前判死、用户取消一步、
// 领队推倒重做、用户要求重试——它们此前想写什么就写什么，写错了要等下一轮对账来「翻译」。
func actionPlanNodeTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case ActionPlanNodePending:
		return to == ActionPlanNodeDispatching || to == ActionPlanNodeFailed || to == ActionPlanNodeSkipped
	case ActionPlanNodeDispatching:
		return to == ActionPlanNodeRunning || to == ActionPlanNodePending ||
			to == ActionPlanNodeFailed || to == ActionPlanNodeSkipped
	case ActionPlanNodeRunning:
		// running → dispatching：返工重排（changes_requested → queued）。
		return to == ActionPlanNodeDone || to == ActionPlanNodeFailed || to == ActionPlanNodeSkipped ||
			to == ActionPlanNodeDispatching || to == ActionPlanNodePending
	case ActionPlanNodeDone:
		// 做完的事只有一条出路：领队点名推倒重做。
		return to == ActionPlanNodePending
	case ActionPlanNodeFailed:
		// failed → dispatching：用户点「重试那一步」把失败的工单重排。
		return to == ActionPlanNodePending || to == ActionPlanNodeSkipped || to == ActionPlanNodeDispatching
	case ActionPlanNodeSkipped:
		return to == ActionPlanNodePending
	default:
		return false
	}
}
