package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// 「换个方式办」。
//
// 🔴 它改的是**这场行动怎么执行**，不是「这句话走哪条分支」。
//
// 在输入框上放了一个模式选择器，让用户在按下发送之前先替云鸢做一次内部分类；
// 本版把入口收敛成一句话（判据 C3），改判因此挪到领队第一版安排**下面**——那时才知道
// 它打算派给谁、用哪个目录，改判才有对象可改。三条出路对应三件用户说得出口的事：
// 指定某台机器与某个智能体、换一个工作目录、让领队重新拆一次。
//
// 边界：**改判发生在执行开始之前才是无损的**。已经派出去的活按既有暂停语义
// 处理——不再派新的，在跑的那一步跑完。这里不去杀任何在跑的工单。

type actionArrangementRequest struct {
	Revision  uint64 `json:"revision"`
	MachineID string `json:"machineId,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Replan    bool   `json:"replan,omitempty"`
}

type actionArrangementResult struct {
	Project ActionProject `json:"project"`
	// Replanning 表示领队正在重新拆——它是一次真实的远程往返，放后台做（与受理同一条纪律）。
	Replanning bool `json:"replanning"`
	// Paused 表示这次改判发生在已经派出活之后，于是这场行动按暂停语义停下了。
	Paused bool `json:"paused"`
}

func (a *App) postActionProjectArrangement(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionArrangementRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	if req.Revision == 0 || req.Revision != project.Revision {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		return
	}
	if actionProjectTerminal(project.State) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_state"})
		return
	}
	req.MachineID = strings.TrimSpace(req.MachineID)
	req.Agent = strings.TrimSpace(req.Agent)
	req.Workspace = strings.TrimSpace(req.Workspace)
	retarget := req.MachineID != "" || req.Agent != "" || req.Workspace != ""
	if !retarget && !req.Replan {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid"})
		return
	}
	// 机器与智能体要么一起给，要么一个都不给：只换机器不换智能体，等于把一个这台机器上
	// 未必装了的智能体钉上去，报错会晚到派活那一刻。
	if (req.MachineID == "") != (req.Agent == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid"})
		return
	}
	if req.Workspace != "" && !portableAbsolutePath(req.Workspace) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "workspace_invalid"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	if retarget {
		snapshot := project.OrchestratorSnapshot
		if req.MachineID != "" {
			// The old account-wide profile is retired. Retain the project's own
			// model and effort for the same agent; do not apply another vendor's
			// model when switching agents.
			if !strings.EqualFold(snapshot.Agent, req.Agent) {
				snapshot.Model, snapshot.Effort = "", ""
			}
			snapshot.MachineID = req.MachineID
			snapshot.Agent = req.Agent
		}

		if req.Workspace != "" {
			snapshot.Workspace = req.Workspace
		}
		// 一处安全门都不放宽：领队能力、目标在线且已装、目标 daemon 确认工作目录真实存在、
		// 机器 scope、工作区 jail——全部由这一道既有的门回答，与启动一场行动走同一条路。
		target, err := a.prepareActionLeadTarget(ctx, actor, snapshot)
		if err != nil {
			writeActionStartAPIError(c, err)
			return
		}
		snapshot.Workspace = target.workspace
		updated, err := a.actionRuntime.RetargetProject(ctx, actor, project.ID, snapshot, project.Revision)
		if err != nil {
			writeActionAPIError(c, err)
			return
		}
		project = updated
		// 现场变了，「那台机器上没有这个目录」那条记忆就该作废。
		//
		// 它是靠真派一次问出来的，也只能靠再派一次推翻。换了目标机或换了工作目录之后
		// 还揣着旧答案，用户按界面的指引把仓库放上去、或者改派到另一台机器，
		// 都不会有任何变化——那正是这条记忆最该被推翻的时刻。
		a.forgetNodeWorkspaceUnreachable(project.ID)
	}

	orders, err := a.actionRuntime.ListWorkOrders(ctx, actor, project.ID, 1)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	result := actionArrangementResult{Project: project}
	// 已经派出去过活：改判不再是无损的，按既有暂停语义停下——不再派新的，在跑的那一步跑完。
	if len(orders) > 0 && actionProjectDispatchable(project.State) &&
		project.State != ActionProjectPaused {
		paused := project
		paused.State = ActionProjectPaused
		if updated, pauseErr := a.actionRuntime.UpdateProject(ctx, paused); pauseErr == nil {
			project = updated
			result.Project = updated
			result.Paused = true
		} else if !errors.Is(pauseErr, errActionRuntimeInvalid) {
			writeActionAPIError(c, pauseErr)
			return
		}
	}
	// 改派进审计：这是用户对一场行动做的实质改动，得查得到。
	detail := "action rearrange · project=" + project.ID
	if retarget {
		detail += " · target=" + project.OrchestratorSnapshot.MachineID +
			"/" + project.OrchestratorSnapshot.Agent
	}
	if req.Replan {
		detail += " · replan"
	}
	a.audit.Log(AuditEntry{
		Kind: AuditActionRearrange, MachineID: project.OrchestratorSnapshot.MachineID,
		Actor: actor, Target: project.OrchestratorSnapshot.Workspace,
		Detail: detail,
	})
	if req.Replan {
		a.kickActionReplan(actor, project)
		result.Replanning = true
	}
	c.JSON(http.StatusOK, result)
}

// kickActionReplan 在后台让领队把这场行动重新拆一次。
//
// 🔴 与推进共用同一把单飞锁（actionHarnessRunning）：重拆也是一次真金白银的领队调用，
// 它和一次正在跑的推进同时问领队，就会各问一次、各写一版计划。
func (a *App) kickActionReplan(owner string, project ActionProject) {
	// 门被占着时**不能就这么算了**。
	//
	// runActionSingleFlight 命中 LoadOrStore 会直接返回，一声不吭。网页上按「重新拆一次」
	// 那条路影响不大（用户看得见没反应，可以再点一次），但「换个做法」是**答复**触发的：
	// 答完之后 ResourceWaitSince 刚被清掉、harness 撞上同一堵墙又重新问一次，
	// 而用户以为自己已经让它换做法了。那正是「给了选项却不兑现」本身。
	//
	// 20 秒一轮的行动对账经常正握着这把锁（它会 reconcile 等人拍板的行动并推一步），
	// 所以这不是小概率。等门放开再跑，与「立即发送，打断本轮」同一条既有纪律。
	if released, running := a.actionSingleFlightGate(owner, project.ID); running {
		// 🔴 只等**一跳**，不递归。
		//
		// 等到之后直接进 runActionSingleFlight：那一刻门若又被别人拿走，它照旧 no-op，
		// 与「立即发送，打断本轮」同一个保证。回头再调 kickActionReplan 会形成一条
		// 「门一放开就再等一次」的 goroutine 链，每一跳都新起一个协程和一个定时器——
		// 一场被频繁对账的行动能把它拖得很长。等不到就交给 20 秒的行动对账兜底。
		a.afterActionSingleFlight(released, func() { a.startActionReplan(owner, project) })
		return
	}
	a.startActionReplan(owner, project)
}

// startActionReplan 真正去占门并重拆。门被占着时按 runActionSingleFlight 的既有语义 no-op。
func (a *App) startActionReplan(owner string, project ActionProject) {
	a.runActionSingleFlight(owner, project, func(ctx context.Context) {
		a.replanActionProject(ctx, owner, project)
	}, func() {
		// 🔴 kick 必须在单飞门放开**之后**：门还被自己占着时 kickActionHarness 会命中
		// LoadOrStore 直接返回，新一轮推进静默不发生——那是一种查不出来的停摆。
		// 「放开之后才跑」由 runActionSingleFlight 保证，这里只说要做什么。

	})
}

// replanActionProject 唤起领队重新拆一版计划，落成计划修订链上的新一版。
//
// 已经做完的步骤由 carryActionPlanNodeState 继承下来——「重新拆」不是「重做一遍」。
func (a *App) replanActionProject(ctx context.Context, owner string, project ActionProject) {
	current, found, err := a.actionRuntime.GetProject(ctx, owner, project.ID)
	if err != nil || !found || actionProjectTerminal(current.State) {
		return
	}
	// 存量行动仍挂着一把真的领队 PTY，它自己在派活——重拆会在计划里写下一份与它实际在做的事
	// 无关的安排。判据只有一处，和 harness 用同一个（见 advanceActionHarness）。
	if actionRunsOnLegacyLeadSession(current) {
		return
	}
	plan, nodes, hasPlan, err := a.actionRuntime.GetActionPlan(ctx, owner, current.ID, 0)
	if err != nil {
		return
	}
	expected := uint64(0)
	if hasPlan {
		expected = plan.Revision
		nodes = a.verifyActionPlanNodes(ctx, owner, current, nodes, a.listActionWorkOrders(ctx, owner, current))
	}
	var proposal leadPlanProposal
	if !a.ensureEffectiveActionEvaluationScope(ctx, owner, current) {
		return
	}
	userMessages := a.pendingActionUserMessages(ctx, owner, current)
	idempotencyKey := "plan:replan:" + current.ID + ":" + uint64String(expected)
	if !a.startLeadInvocation(ctx, LeadInvocation{
		Owner: owner, ProjectID: current.ID, Purpose: HeadlessLeadPurposePlan,
		PlanRevision: expected, IdempotencyKey: idempotencyKey,
	}, leadInvocationBudget(headlessLeadCall{Effort: current.OrchestratorSnapshot.Effort})) {
		return
	}
	prompt, promptErr := a.renderInitialPlanPrompt(ctx, owner, current, userMessages)
	prompt = "用户要求把这件事**重新安排一次**：请不要沿用上一版的拆法，从头拆一遍。\n已经做完的步骤会被保留下来，不要让它们重做。\n\n" + prompt
	var result headlessLeadResult
	err = promptErr
	if err == nil {
		result, err = a.callHeadlessLead(ctx, headlessLeadCall{
			Owner: owner, ProjectID: current.ID,
			SourceApp: current.DelegateSource.AppID, SourceName: current.DelegateSource.DisplayName,
			MachineID: current.OrchestratorSnapshot.MachineID,
			Agent:     current.OrchestratorSnapshot.Agent,
			Workspace: current.OrchestratorSnapshot.Workspace,
			// 重拆一次计划仍是领队的活，用的还是领队那份模型与思考深度。
			Model:   current.OrchestratorSnapshot.Model,
			Effort:  current.OrchestratorSnapshot.Effort,
			Purpose: HeadlessLeadPurposePlan,
			Prompt:  prompt,
			Schema:  leadInitialPlanSchema,
			Validate: func(raw string) error {
				if err := validateInitialLeadPlan(
					raw, &proposal, current.OrchestratorSnapshot.MachineID, current.ID,
				); err != nil {
					return err
				}
				return a.validateLeadPlanCodeProjects(ctx, owner, proposal)
			},
		})
	}
	if err == nil {
		// 🔴 重拆不吞在跑的活：领队没排进这一版的、已经派出去的步骤原样接回来
		// （见 retainInFlightActionPlanNodes）。空计划因此只在「一步都还没派出去」时
		// 才真的是一份空计划。
		// 重拆这条路的纠正事实同样记下来，下一轮领队据此不再重复。
		_, opNotes := derivePlanOps(nodes, proposal, false)
		next := retainInFlightActionPlanNodes(
			nodes,
			carryActionPlanNodeState(
				nodes, planNodesFromProposal(proposal), redoNodeIDsFromProposal(proposal),
				// 🔴 用户点的是「换个方式办」：他要的就是换一种做法，名字理应跟着变。
				// 这条路上锁住标题，界面会显示一个过时的名字，看起来像根本没换。
				false,
			),
		)
		_, _, saveErr := a.actionRuntime.SaveActionPlanRevision(ctx, ActionPlan{OpNotes: opNotes,
			Owner: owner, ProjectID: current.ID, Objective: proposal.Objective,
			Origin: ActionPlanOriginUser, OriginDetail: proposal.Summary,
			NoWorkReason: proposal.NoWorkReason,
		}, next, expected)
		if errors.Is(saveErr, errActionRuntimeConflict) {
			err = fmt.Errorf("%w: %w", errLeadPlanConflict, saveErr)
		} else if saveErr != nil {
			err = saveErr
		}
		if saveErr == nil {
			// 换个方式办这条路也要兑现：推倒重做的旧单退役、跳过的在跑单收掉。
			a.retireWorkOrders(ctx, owner, redoneWorkOrderIDs(nodes, proposal))
			a.cancelSkippedInFlightOrders(ctx, owner, current,
				inFlightSkipOrders(nodes, skipNodeIDsFromProposal(proposal)))
		}
		if err == nil {
			a.markActionUserMessagesRead(ctx, owner, current, userMessages)
			// 同 requestInitialActionPlan：只有真的不用派活时那句话才是结论。
			if proposal.NoWorkNeeded {
				a.recordActionFinalAnswer(ctx, owner, current.ID, proposal.Answer)
			}
		}
	}
	a.recordLeadInvocation(ctx, LeadInvocation{
		Owner: owner, ProjectID: current.ID, Purpose: HeadlessLeadPurposePlan,
		PlanRevision: expected,
		Attempts:     result.Attempts, DurationMs: result.Duration.Milliseconds(),
		Outcome: leadOutcomeOf(err), ReasonCode: leadReasonCodeOf(err), Error: leadErrorText(err),
		BodyReceived: result.BodyReceived, RawResult: result.Raw,
		IdempotencyKey: idempotencyKey,
	})
	// 被用户按停的那一轮不是失败，与 harness 两条路同款豁免
	// （见 requestInitialActionPlan / evaluateActionPlanIfDue）。少了它，用户每按一次
	// 「立即发送，打断本轮」，运维日志上就多一条「领队重新拆解失败」的假告警——
	// 真正的领队故障会淹没在这些噪声里。
	if err != nil && !errors.Is(err, errHeadlessLeadStopped) {
		a.log.Warn("relay: 领队重新拆解失败")
	}
}
