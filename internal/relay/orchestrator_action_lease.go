package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const actionClaimSweepInterval = 20 * time.Second

func (a *App) runActionClaimCoordinator(ctx context.Context) {
	a.startSBJob(ctx, "sb.action.claims", nil)
}

func (a *App) actionOwnerIDs() []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, machine := range a.registry.List() {
		owner, owned, err := lookupMachineOwner(a.authn, machine.ID)
		if err != nil || !owned || owner == "" {
			continue
		}
		if _, duplicate := seen[owner]; duplicate {
			continue
		}
		seen[owner] = struct{}{}
		out = append(out, owner)
	}
	return out
}

func (a *App) reconcileActionClaims(parent context.Context) {
	if a.actionRuntime == nil {
		return
	}
	now := time.Now().UTC()
	if a.actionStarts != nil {
		for _, pending := range a.actionStarts.takeExpired(now, 128) {
			a.failActionStart(pending)
		}
	}
	for _, owner := range a.actionOwnerIDs() {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		claims, err := a.actionRuntime.ListClaims(ctx, owner, 5000)
		if err != nil {
			cancel()
			a.log.Warn("relay: 行动资源租约扫描失败")
			continue
		}
		for _, claim := range claims {
			order, found, lookupErr := a.actionRuntime.GetWorkOrder(ctx, owner, claim.WorkOrderID)
			if lookupErr != nil {
				continue
			}
			if !found || order.Attempt != claim.Attempt {
				_, _ = a.actionRuntime.ReleaseClaim(
					ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner,
				)
				continue
			}
			session, hasSession := a.sessions.Get(order.SessionID)
			liveOrSuspended := hasSession &&
				session.ID == order.SessionID &&
				session.EndedAt == nil &&
				(session.Running || session.SuspendedAt != nil)
			// 两条承载，两条判活依据。
			//
			// PTY 派发路径把「正在启动中」登记在 actionStarts 上；无人值守执行体走的是
			// 一次性非交互调用，它压根不进 actionStarts（该文件里 actionStarts 出现 0 次），
			// 在跑的事实登记在 headlessLeadReqs 上。少问后面这一句，20 秒巡检就会把每一个
			// 干活超过一轮的执行体判成「会话没了」——而执行体的预算是 30 分钟。
			pending := (a.actionStarts != nil &&
				a.actionStarts.hasWorkOrder(order.ID, order.Attempt)) ||
				(a.headlessLeadReqs != nil &&
					a.headlessLeadReqs.hasWorkOrder(owner, order.ID, order.Attempt))
			if pending {
				renewed, renewErr := a.renewActionClaim(ctx, claim, now)
				if a.actionClaimFenceLost(claim, now, renewed, renewErr) {
					a.failPendingActionClaim(order, claim)
				}
				continue
			}
			switch order.State {
			case WorkOrderDispatching:
				if !claim.LeaseUntil.After(now) {
					_, _ = a.actionRuntime.RequeueWorkOrder(
						ctx, owner, order.ID, order.Revision, now,
					)
				}
			case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested,
				WorkOrderAccepted, WorkOrderCancelled:
				if liveOrSuspended {
					if order.State == WorkOrderAccepted ||
						order.State == WorkOrderCancelled {
						// Terminal decisions fence the PTY. Retry on every
						// reconciliation so an offline daemon cannot turn one
						// dropped kill frame into an indefinite resource leak.
						a.killActionSession(order.TargetMachine, order.SessionID)
					}
					// A relay restart may outlive the persisted TTL while the
					// authoritative worker PTY is still running or temporarily
					// suspended behind an offline daemon. The fenced lease
					// owner/attempt may recover that exact claim; releasing it
					// here would let a conflicting worker overlap the live one.
					renewed, renewErr := a.renewActionClaim(ctx, claim, now)
					if a.actionClaimFenceLost(claim, now, renewed, renewErr) {
						a.fenceLostActionWorker(ctx, order, claim)
					}
					continue
				}
				// 租约还没到期 → 它没「不见」，它在收尾。
				//
				// 修过一次这条：headless 执行体在跑的事实登记在 headlessLeadReqs 上，
				// 巡检要问那一句，否则每个干活超过一轮的执行体都会被判成「会话没了」。
				// 但登记**在调用返回的那一刻就摘掉了**，而报告落库在那之后——中间几秒里，
				// 它在巡检眼里既不在跑、也没有会话（headless 本来就没有会话），于是被判死。
				//
				// 2026-08-24 实拍：执行体 14:07:07 跑完、result=ok、耗时 76.9s，
				// 14:07:16 被判 worker_session_missing——**活干完了，报告还没落库，就被判死了**。
				// 同一批的前两轮没撞上，只是因为落库够快。这是竞态，不是「有时会坏」。
				//
				// claim 是执行体持有的资源认领，跑的这一路巡检一直在给它续约（见上面 pending 分支）。
				// 租约未过期就说明这份活还占着资源、还没散场。真卡死的那种续不到约，
				// 最多晚 90 秒（actionClaimLease）照样判死——对一个预算 30 分钟的执行体，这点延迟不值一提，
				// 而把一份跑完的活判死，代价是整场行动白跑一轮。
				if claim.LeaseUntil.After(now) {
					continue
				}
				if order.State == WorkOrderRunning ||
					order.State == WorkOrderChangesRequested {
					// 事件产生了却不唤醒等待者，等于没产生：领队会继续睡到超时。
					_, event, created, markErr := a.actionRuntime.MarkWorkOrderNeedsReview(
						ctx,
						WorkOrderReviewMark{
							Owner: owner, ProjectID: order.ProjectID,
							WorkOrderID: order.ID, Attempt: order.Attempt,
							SessionID: order.SessionID,
							Reason:    "worker_session_missing",
							IdempotencyKey: "session-missing:" + order.SessionID +
								":" + uint32String(order.Attempt),
							Now: now,
						},
					)
					if markErr == nil && created {
						a.notifyActionInbox(event)
					}
				}
				_, _ = a.actionRuntime.ReleaseClaim(
					ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner,
				)
			default:
				_, _ = a.actionRuntime.ReleaseClaim(
					ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner,
				)
			}
		}
		cancel()
		a.kickQueuedActionWorkers(parent, owner)
		// 行动级并发预留与资源认领共用这一条循环：续租还活着的、回收已终态的
		// 对账式回收比在每条终态路径上都记得释放一次可靠得多。
		reservationCtx, cancelReservation := context.WithTimeout(parent, 20*time.Second)
		a.reconcileActionSlotReservations(reservationCtx, owner)
		// 卡死收敛与预留对账挂同一条循环：一场没有在途调用、也没有可推进
		// 工单的行动不会自己动，而它占着的名额会把同账号其它行动一起饿死——生产上真发生过
		// 一场行动挂在 running 上 14 天、名额续租不停。
		a.reconcileStalledActionProjects(reservationCtx, owner)
		cancelReservation()
		// 已终态行动名下的遗留工单，每个账号扫一次就够。
		//
		// 挂在这条循环上而不是进程启动那一刻：启动瞬间一台机器都还没连上来，
		// 账号列表是空的，扫了等于没扫。
		//
		// 给它自己的一份超时，不搭预留对账那 20 秒的车：这一趟要遍历整个账号的行动与工单，
		// 借用一个为别的活量身定的时限，只会让它每次都在半路被砍——而半路被砍的那一轮
		// 什么都没收到，标记又撤回，于是每 20 秒重来一次，白花开销。
		sweepCtx, cancelSweep := context.WithTimeout(parent, 2*time.Minute)
		a.sweepOrphanedActionWorkOrders(sweepCtx, owner)
		cancelSweep()
		// harness 也挂在这条循环上：崩溃后的恢复不需要另一套机制——
		// 推进是对账式的，被这里叫醒一次就能从持久状态接着往下走。
		a.kickActionHarnessForOwner(parent, owner)
	}
}

// kickActionHarnessForOwner 把这个账号名下还活着的行动各推一步。
func (a *App) kickActionHarnessForOwner(parent context.Context, owner string) {
	if a.actionRuntime == nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	projects, err := a.actionRuntime.ListLiveProjects(ctx, owner)
	if err != nil {
		return
	}
	for _, project := range projects {
		// 「等人拍板」也要被扫到。
		//
		// 那个状态此前只有一条出口——「用户从网页答复某条待决策」。任何别的方式让待决策失去
		// 意义（工单被取消、领队自己往下走了、答复发生在领队那台机器上），项目就永久停在这里，
		// 红点也永久亮着。重算是幂等的：没变化就什么都不做，变了才推一步。
		if project.State == ActionProjectWaitingDecision &&
			!actionRunsOnLegacyLeadSession(project) {
			project = a.reconcileActionProjectWaitingDecision(ctx, owner, project)
		} else if !actionProjectTerminal(project.State) {
			// 不在「等人拍板」的行动里也可能有提问被占住（执行体在跑时问的）：超时的占位同样要放回去，
			// 否则那张卡回不到「等你决定」（汇流 DC-1 复审 C1）。重算那一支自己会收。
			if _, sweepErr := a.sweepActionDecisionClaims(ctx, owner, project.ID); sweepErr != nil {
				a.log.Warn("relay: 扫答复占位失败", zap.String("project", project.ID), zap.Error(sweepErr))
			}
		}
		if !actionProjectDispatchable(project.State) {
			continue
		}
		// 存量行动仍挂着一把**真的**领队 PTY：它们按老路走（领队自己派活），harness 不去插手。
		// 委托任务的决策路由标识也住在同一个字段上，不能一并当成存量行动跳过。
		if actionRunsOnLegacyLeadSession(project) {
			// 🔴 但推送要照发。界面的兜底刷新已经从 30 秒放宽到 3 分钟——
			// 那是因为 harness 会推。存量行动 harness 不管，如果这里也不推，
			// 它们的陈旧窗口就从 30 秒变成了 3 分钟：这一版反而让它们更难看出进展。
			a.pushActionProgress(ctx, owner, project)
			continue
		}

	}
}

func (a *App) kickQueuedActionWorkers(parent context.Context, owner string) {
	if _, running := a.actionQueueDispatching.LoadOrStore(owner, struct{}{}); running {
		return
	}
	go func() {
		defer a.actionQueueDispatching.Delete(owner)
		ctx, cancel := context.WithTimeout(parent, 45*time.Second)
		defer cancel()
		// 定时扫描要守退避：撞不到名额时别 20 秒一轮地空转。
		a.dispatchQueuedActionWorkers(ctx, owner, 8, true)
	}()
}

// dispatchQueuedActionWorkers resumes a previously requested ordinary action worker after a
// resource/limit conflict or relay restart. The first explicit spawn already persisted the
// daemon-canonical ResourcePlan; no prompt or credential is persisted.
// respectBackoff 说明这一次是**定时扫描**（要守退避）还是**显式触发**（现在就试一次）。
// 退避是调度节奏、属于扫描器的职责；一次明确的「再试一下」不该被上一轮的退避挡住。
func (a *App) dispatchQueuedActionWorkers(
	ctx context.Context,
	owner string,
	limit int,
	respectBackoff bool,
) {
	if a.actionRuntime == nil || limit <= 0 {
		return
	}
	orders, err := a.actionRuntime.ListQueuedWorkOrders(ctx, owner, limit)
	if err != nil {
		a.log.Warn("relay: 行动公平队列读取失败")
		return
	}
	for _, order := range orders {
		if ctx.Err() != nil {
			return
		}
		// 委托工单不再被跳过。
		//
		// 契约 承诺「忙不是失败：工单留在队列里，云鸢按公平队列自动续跑，
		// 调用方不要重试」——而这里此前显式跳过了带 DelegatedTaskID 的工单，
		// 那条承诺对通用委托面根本不成立：抢不到资源的委托任务会一直躺在 queued 里没人管。
		if order.Mode != DelegationModeAttended {
			continue
		}
		if emptyWorkOrderResourcePlan(order.ResourcePlan) {
			// 🔴 资源计划为空 = 这张单**一次都没被成功派出去过**（计划是第一次派发时落的）。
			//
			// 续跑要沿用第一次那份启动意图，没有意图就没法续——所以这里跳过是对的。
			// 但只跳过就等于把它扔在这儿：早期版本，派发失败恰好产出这种工单，
			// 于是「建出来了、没人再碰」成了行动最常见的死法（实际运行验证：ap_67a2c073
			// 的第一步在 queued 上停了整晚）。派发侧已经不再留下这种单；
			// 存量与意外仍要有人收：过了一轮扫描周期还这样，就作废它、把节点退回待办，
			// 让下一次推进重新决议目标。
			if time.Since(order.CreatedAt) > actionOrphanQueuedGrace {
				a.discardUndispatchedWorkOrder(ctx, owner, order.ProjectID, order,
					errors.New("queued work order has no dispatch intent"))
			}
			continue
		}
		project, found, lookupErr := a.actionRuntime.GetProject(ctx, owner, order.ProjectID)
		if lookupErr != nil || !found {
			continue
		}
		// 停在等名额上的行动照常参与续跑，但要按退避节流——此前这里是固定 20 秒一轮的常速重扫，
		// 撞额度就静默 continue，不计次、不退避、不通知任何人。
		if project.State == ActionProjectWaitingResource {
			if respectBackoff && !actionResourceWaitDue(project, time.Now().UTC()) {
				continue
			}
		} else if project.State != ActionProjectRunning {
			continue
		}
		// 🔴 续跑要**沿用第一次那份启动意图**。
		//
		// 工单第一次被派出去时会记下启动意图（幂等键 + 意图摘要）；再派时给的意图必须一致，
		// 否则被判成「同一张工单接受了两种不同的启动意图」直接拒。此前这里一个字都不带，
		// 于是凡是记过启动意图的工单一进队列就再也续不上跑——契约承诺的「云鸢自动续跑、
		// 调用方不要重试」对它们等于没有，而调用方按承诺一直等下去。
		//
		// 载荷与首次派发共用同一个构造函数：两处各写各的时，
		// 差异藏在 prompt 上（节点原文 vs 工单正文），哈希对不上，续派照样一张都成不了。
		raw, marshalErr := json.Marshal(actionWorkerDispatchPayload(order, ""))
		if marshalErr != nil {
			continue
		}
		// 承载沿用这张工单第一次定下的那一个：等到名额再派时不能换承载，
		// 否则同一件活「排过队」和「没排过队」跑出来的形态就不一样了。
		_, spawnErr := a.spawnActionWorker(
			ctx,
			actionCaller{owner: owner, project: project},
			raw,
			// 一律无人值守（理由见 orchestrator_harness.go 那处）：
			// 排过队再派也不会突然变成一个要人盯着的终端。
			actionWorkerSessionOptions{unattended: true},
		)
		if spawnErr == nil {
			// 终于派出去了：把等待痕迹清干净，界面立刻回到「进行中」。
			if _, leaveErr := a.leaveActionResourceWait(ctx, project); leaveErr != nil {
				a.log.Warn("relay: 退出等待名额状态失败")
			}
			continue
		}
		switch code := actionToolErrorCode(spawnErr); code {
		case "resource_busy",
			"dispatch_" + ActionDispatchConcurrency,
			"dispatch_" + ActionDispatchQuotaThreshold,
			"dispatch_" + ActionDispatchQuotaStale,
			"dispatch_" + ActionDispatchQuotaUnavailable,
			"dispatch_" + ActionDispatchDecisionRequired,
			"dispatch_" + ActionDispatchCooldown:
			// 🔴 拿不到名额不是失败、也不是无限重试：进入显式的等待状态，
			// 重试带退避且有次数上界，等太久就问人。**绝不因此唤起领队**——
			// 这是调度问题不是计划问题，让模型去评估既花钱又解决不了。
			a.recordActionResourceWait(ctx, owner, project, code)
			continue
		case "route_unavailable", "machine_upgrading", "workspace_invalid":
			continue
		case "agent_cannot_take_work_order", "dispatch_intent_conflict":
			// 🔴 这两条都是**稳定拒绝**：等下去也不会变。
			//
			// `agent_cannot_take_work_order`：升级后判据从「智能体形态」换成「交不交得回结果」，
			// 存量里指向那几家的排队工单从此一条都派不出去。
			//
			// `dispatch_intent_conflict`：工单上记着的启动意图与这次给的
			// 对不上。修好构造侧之后新工单不会再撞，但**存量工单带着旧意图**——它们每 20 秒
			// 撞一次，撞到天荒地老。2026-08-23 实验场实证：一张返工重排的历史工单就这么卡着。
			//
			// 默认分支只写一行 Warn——工单永远躺在队列里，用户看到一场「在跑却什么都不发生」
			// 的行动，也不知道该去改什么。把它落成失败并说清原因：节点退回待办，
			// 下一次推进会重新决议目标、新建一张单，而这一次的原因看得见。
			a.failStuckWorkOrder(ctx, owner, order, spawnErr)
			continue
		default:
			// 这一行原先什么都不说：不说是哪一场行动、哪一张工单，也不说错在哪。
			// 于是「工单躺在队列里不动」这件事在日志里只留下一句无从下手的 Warn——
			// 本版排查返工重排时就撞上它，只能靠读代码反推可能的分支。
			// 做不到就如实说，红线要的是**说得出为什么**。
			a.log.Warn("relay: 行动公平队列自动续跑失败",
				zap.String("project", project.ID), zap.String("workOrder", order.ID),
				zap.Uint32("attempt", order.Attempt), zap.String("code", code),
				zap.Error(spawnErr))
		}
	}
}

func (a *App) renewActionClaim(
	ctx context.Context,
	claim ResourceClaim,
	now time.Time,
) (bool, error) {
	if claim.LeaseUntil.Sub(now) > actionClaimLease/2 {
		return true, nil
	}
	_, renewed, err := a.actionRuntime.RenewClaim(
		ctx, claim.Owner, claim.ID, claim.Attempt, claim.LeaseOwner,
		now.Add(actionClaimLease), now,
	)
	return renewed, err
}

func (a *App) actionClaimFenceLost(
	claim ResourceClaim,
	now time.Time,
	renewed bool,
	err error,
) bool {
	if err != nil {
		a.log.Warn("relay: 行动资源租约续租失败")
		return !claim.LeaseUntil.After(now)
	}
	return !renewed
}

func (a *App) failPendingActionClaim(order WorkOrder, claim ResourceClaim) {
	if a.actionStarts == nil {
		return
	}
	pending, found := a.actionStarts.takeWorkOrder(order.ID, order.Attempt)
	if !found {
		return
	}
	a.killActionSession(order.TargetMachine, pending.sessionID)
	a.failActionStart(pending)
}

func (a *App) fenceLostActionWorker(
	ctx context.Context,
	order WorkOrder,
	claim ResourceClaim,
) {
	a.killActionSession(order.TargetMachine, order.SessionID)
	if order.State == WorkOrderRunning || order.State == WorkOrderChangesRequested {
		_, event, created, err := a.actionRuntime.MarkWorkOrderNeedsReview(
			ctx,
			WorkOrderReviewMark{
				Owner: claim.Owner, ProjectID: order.ProjectID,
				WorkOrderID: order.ID, Attempt: order.Attempt,
				SessionID: order.SessionID, Reason: "resource_claim_lost",
				IdempotencyKey: "claim-lost:" + claim.ID + ":" + uint32String(claim.Attempt),
				Now:            time.Now().UTC(),
			},
		)
		if err != nil {
			a.log.Warn("relay: 行动 Worker 失租后进入 needs_review 失败")
		} else if created {
			a.notifyActionInbox(event)
		}
	}
	_, _ = a.actionRuntime.ReleaseClaim(
		ctx, claim.Owner, claim.ID, claim.Attempt, claim.LeaseOwner,
	)
}

func (a *App) killActionSession(machineID, sessionID string) {
	if machineID == "" || sessionID == "" {
		return
	}
	frame, err := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{
		RequestID: "action_fence_" + sessionID,
		SessionID: sessionID,
	})
	if err == nil {
		a.routeToDaemon(machineID, frame)
	}
}

// reclaimActionProjectSessions 兜底回收：项目取消或完成后，把这个项目名下**仍在运行**的会话全部杀掉。
//
// 为什么不能只靠 cancelActionWorker 逐单处理（用户问的资源回收缺口）：
// 那条路按 **WorkOrder 状态机**分流，而状态机不允许 reported / accepted 迁到 cancelled——于是这两种
// 单子走 default 分支直接返回，一个字节都不发。可 worker 提交完报告后 PTY **是活的**（它在等领队 review），
// 项目取消了它却还在那台机器上跑着，占并发、烧订阅额度、还能继续动工作区。
//
// 会话生命周期和 WorkOrder 状态机是两件事：单子进了终态不代表进程没了。这里按项目归属直接扫活会话，
// 不问单子处于什么状态——取消就是取消。kill 幂等，与上面已发过 kill 的单子重复也无害。
func (a *App) reclaimActionProjectSessions(owner, projectID string) {
	if owner == "" || projectID == "" {
		return
	}
	for _, session := range a.buildFleetSnapshotFor(owner).Sessions {
		if session.Running && session.ActionProjectID == projectID {
			a.killActionSession(session.MachineID, session.ID)
		}
	}
}

func (a *App) handleActionSessionEnded(session Session) {
	if a.actionRuntime == nil {
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, session.MachineID)
	if err != nil || !owned || owner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	project, projectFound, _ := a.actionRuntime.FindProjectBySession(ctx, owner, session.ID)
	if projectFound && actionProjectAwaitingLeadSettlement(project) {
		settled, updateErr := a.settleActionProjectAfterLeadEnd(ctx, project)
		if updateErr != nil {
			a.log.Warn("relay: 领队 PTY 结束后结算行动项目失败")
		} else if settled.State == ActionProjectCompleted {
			a.reclaimActionProjectSessions(owner, settled.ID)
		}
	}
	order, orderFound, _ := a.actionRuntime.FindWorkOrderBySession(ctx, owner, session.ID)
	if !orderFound {
		return
	}
	// 执行智能体跑完了 = 这一份额度确实被云鸢自己消耗过。标脏，
	// 下次真要派活前刷新——对已知的消耗用轮询去猜纯属浪费。
	a.markActionQuotaConsumed(owner, order.TargetMachine, order.TargetAgent, session.Agent)
	if order.State == WorkOrderRunning || order.State == WorkOrderChangesRequested {
		updated, event, created, updateErr := a.actionRuntime.MarkWorkOrderNeedsReview(
			ctx,
			WorkOrderReviewMark{
				Owner: owner, ProjectID: order.ProjectID,
				WorkOrderID: order.ID, Attempt: order.Attempt,
				SessionID: order.SessionID, Reason: "worker_pty_ended_without_current_report",
				IdempotencyKey: "session-ended:" + session.ID +
					":" + uint32String(order.Attempt),
				Now: time.Now().UTC(),
			},
		)
		if updateErr != nil {
			a.log.Warn("relay: worker PTY 无报告结束后进入 needs_review 失败")
		} else {
			order = updated
			if created {
				a.notifyActionInbox(event)
			}
		}
	}
	claims, _ := a.actionRuntime.ListClaims(ctx, owner, 5000)
	for _, claim := range claims {
		if claim.WorkOrderID == order.ID && claim.Attempt == order.Attempt {
			_, _ = a.actionRuntime.ReleaseClaim(
				ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner,
			)
		}
	}
}

// actionProjectDependsOnLead identifies the two states whose progress still depends on the
// orchestrator PTY. waiting_decision used to be omitted here, leaving a project permanently
// "waiting" after the user had already stopped its lead session.
func actionProjectDependsOnLead(project ActionProject) bool {
	// 只认**真的**领队 PTY：委托任务的决策路由标识住在同一个字段上，
	// 把它当成领队会话会让 harness 推进的行动被按「领队没了」结算掉。
	return actionRunsOnLegacyLeadSession(project) &&
		(project.State == ActionProjectRunning || project.State == ActionProjectWaitingDecision)
}

// actionProjectAwaitingLeadSettlement also includes non-quota paused projects so -era
// records that were already downgraded to paused can converge on the real terminal state during a
// later read. A quota pause is deliberately excluded: its lead session may be suspended for an
// automatic resume and is not evidence that orchestration has ended.
func actionProjectAwaitingLeadSettlement(project ActionProject) bool {
	if !actionRunsOnLegacyLeadSession(project) {
		return false
	}
	if actionProjectDependsOnLead(project) {
		return true
	}
	return project.State == ActionProjectPaused && project.QuotaPausedAt.IsZero()
}

// settleActionProjectAfterLeadEnd is the business fence after the lead PTY is gone. A process exit
// alone is never completion: completion requires at least one persisted work order, every order to
// be accepted, and no unacknowledged user decision. Everything else remains paused and recoverable.
func (a *App) settleActionProjectAfterLeadEnd(
	ctx context.Context,
	project ActionProject,
) (ActionProject, error) {
	targetState := ActionProjectPaused
	orders, err := a.actionRuntime.ListWorkOrders(ctx, project.Owner, project.ID, 1000)
	if err != nil {
		return ActionProject{}, err
	}
	allAccepted := len(orders) > 0
	for _, order := range orders {
		if order.State != WorkOrderAccepted {
			allAccepted = false
			break
		}
	}
	if allAccepted {
		events, listErr := a.actionRuntime.ListDecisionInbox(
			ctx, project.Owner, project.ID, 0, false, 1000,
		)
		if listErr != nil {
			return ActionProject{}, listErr
		}
		for _, event := range events {
			if event.Type == InboxDecisionRequested {
				allAccepted = false
				break
			}
		}
	}
	if allAccepted {
		targetState = ActionProjectCompleted
	}
	if project.State == targetState {
		return project, nil
	}
	project.State = targetState
	updated, err := a.actionRuntime.UpdateProject(ctx, project)
	if err == nil {
		return updated, nil
	}
	if !errors.Is(err, errActionRuntimeConflict) {
		return ActionProject{}, err
	}
	current, found, getErr := a.actionRuntime.GetProject(ctx, project.Owner, project.ID)
	if getErr != nil {
		return ActionProject{}, getErr
	}
	if !found {
		return ActionProject{}, errActionRuntimeNotFound
	}
	return current, nil
}

// reconcileActionProjectSession repairs a lost or previously mishandled session.done event. It
// writes durable state, so it must only run from trusted lifecycle/maintenance paths
// (reconcileActionLeadSettlements, authenticated write endpoints) and never from read-only
// projections. SessionStore keeps a durable EndedAt, so an active project pointing at an
// ended lead is not a legitimate steady state. The update is idempotent and CAS fenced; a
// concurrent transition wins and is re-read instead of overwritten.
func (a *App) reconcileActionProjectSession(
	ctx context.Context,
	project ActionProject,
) (ActionProject, error) {
	if a.actionRuntime == nil || a.sessions == nil || !actionProjectAwaitingLeadSettlement(project) {
		return project, nil
	}
	session, found := a.sessions.Get(project.OrchestratorSessionID)
	if found && (session.EndedAt == nil || reconcileAbsentRecoverable(session, a.sessions.now())) {
		return project, nil
	}
	// 会话清点不完整（启动回填失败、还没补齐）时，"本进程会话库里没有"只说明不知道，不能当成
	// "领队已结束"（REVIEW-KITE-1345 -2）。runSessionHydrationRecovery 补齐后，下一轮扫描自然接上。
	if !found && !a.sessions.HydrationReady() {
		return project, nil
	}
	// launchActionProjectLead durably binds the requested session before session.started arrives.
	// Do not mistake that bounded ACK window for a missing session. Once the same timeout used by
	// actionStartRouter has elapsed, an absent durable session can no longer legitimately be the
	// authoritative lead and must not leave the project looking active forever.
	if !found && time.Since(project.UpdatedAt) < actionStartTimeout {
		return project, nil
	}
	return a.settleActionProjectAfterLeadEnd(ctx, project)
}

// failStuckWorkOrder 把一张**永远派不出去**的工单落成失败，并把原因写进收件箱。
//
// 只用于稳定拒绝（等下去也不会变的那种）。暂时性的忙、离线、额度都不走这里——
// 那些是排队，不是失败。
func (a *App) failStuckWorkOrder(
	ctx context.Context,
	owner string,
	order WorkOrder,
	cause error,
) {
	current, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, order.ID)
	if err != nil || !found || current.State != WorkOrderQueued {
		return
	}
	// queued 的单只能**作废**，落不成 failed。
	//
	// 状态机把 queued→dispatching 留给资源认领（那一步要与 attempt、资源需求一起原子提交），
	// 其余出路只有 cancelled——见 workOrderStateTransitionAllowed。此前这里硬写 failed，
	// **每一次都被拒**，而那条 Warn 又不说原因，于是「稳定拒绝要落成失败」这条自写下起
	// 从未生效过：工单照旧躺在队列里，每 20 秒撞一次同一堵墙。
	// 2026-08-23 实验场实证（意图冲突那张单，连撞五分钟）。
	//
	// 作废 + 节点退回待办，正是这种情况该走的路：下一次推进会重新决议目标、新建一张单。
	//
	// ⚠️ 原因目前**只落日志**（discardUndispatchedWorkOrder 里带了 code 与 error）。
	// 此前这里还试图往收件箱写一条 worker_blocked 说清为什么，写法是
	// `Attempt: 1, SessionID: "queue"` ——而收件箱那两条通道（AppendWorkerSignal /
	// MarkWorkOrderNeedsReview）都要求 `attempt > 0` 且会话号非空，它们是为**执行体在跑时**
	// 发信号设计的。一张排队中的工单 attempt 是 0、没有会话号，结构上就进不去：
	// 那段代码自写下起每一次都被判无效，只是那条 Warn 不说原因，于是没人发现。
	//
	// 删掉它而不是放宽校验：放宽会让「这条事件属于哪一次执行」变得没有依据。
	// 「排队中的工单为什么派不出去要让用户看见」记进 backlog，单独修。
	a.discardUndispatchedWorkOrder(ctx, owner, current.ProjectID, current, cause)
}

// 维护扫描的资源上限：每页 200 条、每轮最多 5 页（20 秒一轮，约 1000 条/轮）。
// 上限只限制"一轮做多少"，不限制"能不能扫到"：游标跨轮保留，尾部最终必达。测试里会调小。
var (
	actionLeadSweepPageSize      = 200
	actionLeadSweepPagesPerRound = 5
)

// reconcileActionLeadSettlements 是领队结束后丢失 session.done 的维护兜底：定时扫描**所有**账号的行动，
// 把「领队会话已结束却仍停在进行中/暂停」的行动结算到真实终态。
//
// 🔴 这是状态修复的唯一非生命周期入口，且只在后台维护循环里调用。行动查询
// （list_actions / get_action / 行动中心）声明为只读，投影构建不得再顺手写状态——
// 否则只带读 scope 的委托票也能触发终态结算与委托事件同步（REVIEW-KITE-1345 P1-1）。
//
// 🔴 候选集来自持久层，不来自"本实例登记了哪些机器"，也不是"某账号最近 200 条"（-1）：
// 前者会让没有登记机器的账号永远不被扫，后者会让更新的 200 条草稿 / 终态把旧行动挤出窗口。
// 这里按 id 键集游标翻页，游标跨轮保留；翻到表尾再从头开始。已结算的行动离开候选状态，
// 不会占位；停在 paused 却不满足完成条件的行动只是被快速检查一次，不会阻塞后面的页。
//
// 🔴 本扫描以"relay 单实例"为前提：判断"领队是否已结束"读的是本进程的会话库，那是该实例
// 独有的热缓存。拓扑限制由 scripts/check_relay_topology.py 在 CI 与生产部署脚本（替换 relay 之前，
// 对合成后的 Compose 模型与宿主上的 relay 清点）里守住（-2 / -1）。
//
// 🔴 单实例也要求会话清点完整：启动回填失败时，会话库缺的不是"已结束"而是"不知道"。
// reconcileActionProjectSession 在 HydrationReady()==false 时不把缺失当结束（-2）。
func (a *App) reconcileActionLeadSettlements(parent context.Context) {
	if a.actionRuntime == nil || a.sessions == nil {
		return
	}
	a.leadSweepMu.Lock()
	defer a.leadSweepMu.Unlock()
	cursor := a.leadSweepCursor
	for page := 0; page < actionLeadSweepPagesPerRound; page++ {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		batch, err := a.actionRuntime.ListProjectsAwaitingLeadSettlement(ctx, cursor, actionLeadSweepPageSize)
		if err != nil {
			cancel()
			a.log.Warn("relay: 行动领队结算扫描失败")
			a.leadSweepCursor = cursor
			return
		}
		for _, project := range batch {
			if !actionProjectAwaitingLeadSettlement(project) {
				continue
			}
			if _, reconcileErr := a.reconcileActionProjectSession(ctx, project); reconcileErr != nil {
				a.log.Warn("relay: 行动领队结算扫描结算失败")
			}
		}
		cancel()
		if len(batch) < actionLeadSweepPageSize {
			a.leadSweepCursor = "" // 翻到表尾：下一轮从头开始，新进入候选状态的行动也会被覆盖
			return
		}
		cursor = batch[len(batch)-1].ID
	}
	a.leadSweepCursor = cursor
}
