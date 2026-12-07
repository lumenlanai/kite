package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
)

// 行动级预留的生命周期，以及「等待名额」这个显式状态。
//
// 🔴 拿不到名额既不是失败，也不该无限重试。此前它两样都不是：工单静默留在队列里、
// 项目状态一动不动，界面上仍显示「进行中」——用户以为在跑、实际早停了；而重试是固定 20 秒
// 一轮的常速重扫，撞额度就静默 continue，不计次、不退避、不通知任何人。
//
// 现在定死三条：
//  1. 拿不到名额 → 进入「等待名额」，重试带指数退避且有次数上界，原因如实写进项目；
//  2. 等待超过阈值 → 走既有的决策提醒链路问人，给「继续等 / 提高上限 / 结束」三条出路；
//  3. **绝不因为拿不到资源就唤起领队**——这是调度问题不是计划问题，让模型去评估
//     既花钱又解决不了。领队只在节点到终态时被唤起，两条路不许混。

const (
	// 预留续租的目标 TTL。与资源认领同一个数：续租循环 20 秒跑一轮，90 秒足够容错，
	// 而没有续租者的预留会在一分半内自然消失——不存在无限期占位。
	actionReservationLease = actionClaimLease
	// 等待名额的重试退避：从一轮扫描起步，逐次翻倍到上限。
	actionResourceWaitBackoffBase = 20 * time.Second
	actionResourceWaitBackoffMax  = 10 * time.Minute
	// 重试次数上界。到顶不是失败，而是停下来问人——静默僵着才是最坏的那种结局。
	maxActionResourceWaitAttempts = 24
	// 等这么久还没拿到名额就问人。
	actionResourceWaitAskAfter = 5 * time.Minute
	// 一张 queued 却没有启动意图的工单，超过这个时长就当成「派发那一下没成」来收
	// 给一轮扫描周期的余量，避免和正在进行的首次派发抢。
	actionOrphanQueuedGrace = 2 * time.Minute
)

// actionResourceWaitBackoff 是第 attempt 次重试前该等多久。
func actionResourceWaitBackoff(attempt uint32) time.Duration {
	backoff := actionResourceWaitBackoffBase
	for i := uint32(1); i < attempt && backoff < actionResourceWaitBackoffMax; i++ {
		backoff *= 2
	}
	if backoff > actionResourceWaitBackoffMax {
		backoff = actionResourceWaitBackoffMax
	}
	return backoff
}

// actionReservationSlots 是这场行动该预留几个名额：取项目上限与系统上限中较小者。
// 预留不是「想要多少」，是「这场行动最多能同时跑几个」——多占的名额只会白挡别人。
func actionReservationSlots(project ActionProject) int {
	slots := project.LimitsSnapshot.MaxParallelWorkers
	if slots < 1 {
		slots = 1
	}
	if slots > systemOrchestratorMaxParallelWorkers {
		slots = systemOrchestratorMaxParallelWorkers
	}
	return slots
}

// actionReservationSlotsNow 是**此刻**该为这场行动留几个名额。
//
// 🔴 预留曾经恒等于项目上限（默认 4），不管这场行动此刻还剩几步。2026-09-03 生产实撞：
// 三场行动各留 4 个 = 12，账号上限 10，于是**每一场都派不出执行体**——而那一刻真正在跑的
// 无人值守进程是 0 个。三场行动各自问用户「继续等 / 再试一次 / 结束」，没有一个选项解得开，
// 只能手工结束其中一场来放行另外两场。
//
// 现在按「这场行动还剩几步没做完」取，上限仍是项目上限：预留是为了不被别人饿死，
// 不是为了占坑。计划还没出来时留 1 个——那一刻只有领队调用在跑，而领队不占执行名额。
func (a *App) actionReservationSlotsNow(
	ctx context.Context,
	owner string,
	project ActionProject,
) int {
	limit := actionReservationSlots(project)
	if a.actionRuntime == nil {
		return limit
	}
	_, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, owner, project.ID, 0)
	if err != nil || !found || len(nodes) == 0 {
		return 1
	}
	unfinished := 0
	for _, node := range nodes {
		if !actionPlanNodeTerminal(node.State) {
			unfinished++
		}
	}
	switch {
	case unfinished < 1:
		return 1
	case unfinished > limit:
		return limit
	default:
		return unfinished
	}
}

// ensureActionSlotReservation 在行动启动时一次性拿下并发额度。
//
// 它是幂等的：同一个项目重复调用只更新槽数与租约。拿不到（比如项目已经不在了）不算致命——
// 行动照常跑，只是退回到逐单现场竞争的老行为，不会因为预留失败就把一场行动判死。
func (a *App) ensureActionSlotReservation(
	ctx context.Context,
	owner string,
	project ActionProject,
) (ActionSlotReservation, error) {
	if a.actionRuntime == nil || owner == "" || project.ID == "" {
		return ActionSlotReservation{}, errActionReservationInvalid
	}
	slots := a.actionReservationSlotsNow(ctx, owner, project)
	now := time.Now().UTC()
	reservation := ActionSlotReservation{
		Owner: owner, ProjectID: project.ID, Slots: slots,
		Demands: []ResourceDemand{{
			// 启动时还不知道节点会落到哪台机器（计划由领队产出），所以预留只在账号级成立——
			// 那也正是要和其它行动、其它委托任务竞争的那一层。
			Key: actionResourceKey("account-slot", owner), Mode: ResourceShared,
			Units: slots, Capacity: systemOrchestratorMaxParallelWorkers,
		}},
		// 预留的持有者是「这个项目的预留」本身：续租循环按项目找它，不需要每次换一个新 id。
		//
		// 长度必须恒定。此前是前缀 + 完整项目标识，而持有者列宽与校验
		// 上界都是 64：委托行动的标识形如 `ap_del_ext_<40 hex>`（51 字符），加 18 字符前缀
		// 就是 69，**永远过不了校验**。表现是 relay 每 20 秒失败一次、刷一条不带错因的 warn，
		// 而那场委托行动从头到尾一个名额都没预留到。摘要与项目仍是一一对应，续租按
		// (owner, project_id) 找行，持有者只用于比对。
		LeaseOwner: actionResourceKey("relay-reservation", project.ID),
		LeaseUntil: now.Add(actionReservationLease),
	}
	return a.actionRuntime.AcquireSlotReservation(ctx, reservation, now)
}

// releaseActionSlotReservation 在行动进终态时把名额还回去。
func (a *App) releaseActionSlotReservation(ctx context.Context, owner, projectID string) {
	if a.actionRuntime == nil || owner == "" || projectID == "" {
		return
	}
	if _, err := a.actionRuntime.ReleaseSlotReservation(ctx, owner, projectID); err != nil {
		a.log.Warn("relay: 释放行动并发预留失败", zap.String("project", projectID), zap.Error(err))
	}
}

// reconcileActionSlotReservations 续租还活着的行动的预留，并回收已终态行动留下的那些。
//
// 对账式回收比「在每个终态路径上都记得释放一次」可靠：漏了任何一条路径，名额就会被一场
// 早已结束的行动占到租约过期为止。
func (a *App) reconcileActionSlotReservations(ctx context.Context, owner string) {
	if a.actionRuntime == nil {
		return
	}
	now := time.Now().UTC()
	reservations, err := a.actionRuntime.ListActiveSlotReservations(ctx, owner, now)
	if err != nil {
		return
	}
	for _, reservation := range reservations {
		project, found, projectErr := a.actionRuntime.GetProject(ctx, owner, reservation.ProjectID)
		if projectErr != nil {
			continue
		}
		if !found || actionProjectTerminal(project.State) {
			a.releaseActionSlotReservation(ctx, owner, reservation.ProjectID)
			continue
		}
		// 🔴 暂停的行动按定义**不再启新批**，却还占着账号级名额。
		// 一场被搁置的行动能把同账号其它行动全部饿死——而用户看到的是「别的行动一直派不出去」，
		// 完全联想不到是因为某个自己早就暂停了的行动。暂停就把名额还回去；
		// 继续时下一次推进会自己重新拿（见 advanceActionHarness）。
		if project.State == ActionProjectPaused {
			a.releaseActionSlotReservation(ctx, owner, reservation.ProjectID)
			continue
		}
		if reservation.LeaseUntil.Sub(now) > actionReservationLease/2 {
			continue
		}
		if _, renewed, renewErr := a.actionRuntime.RenewSlotReservation(
			ctx, owner, reservation.ProjectID, reservation.LeaseOwner,
			now.Add(actionReservationLease), now,
		); renewErr != nil || !renewed {
			// 续不上就重新申请一份：这场行动还活着，名额不该因为一次失租就丢给别人。
			if _, acquireErr := a.ensureActionSlotReservation(ctx, owner, project); acquireErr != nil &&
				!errors.Is(acquireErr, errActionRuntimeNotFound) {
				a.log.Warn("relay: 行动并发预留续租与重取均失败")
			}
		}
	}
}

// actionResourceWaitDetail 把「还差几个、被占多少」写成一句能给人看的事实。
//
// 🔴 这句话会**原样**出现在界面上和问话里。此前它返回的是「3/5」——一个没有主语的比值：
// 用户看到的是「当前占用：3/5。」，既不知道 3 是什么、也不知道 5 是什么。
// 数字本身不是事实，带着单位和主语的句子才是。
func actionResourceWaitDetail(snapshot ActionResourceSnapshot, dispatchCode string) string {
	switch strings.TrimPrefix(dispatchCode, "dispatch_") {
	case accountCode(snapshot.accountLimitCode):
		if snapshot.AccountConcurrent > 0 {
			return encodeActionWaitParams(map[string]string{
				"limit":   strconv.Itoa(snapshot.AccountConcurrent),
				"running": strconv.Itoa(snapshot.AccountRunning),
			})
		}
	case ActionDispatchProjectLimit:
		if snapshot.ProjectConcurrent > 0 {
			return encodeActionWaitParams(map[string]string{
				"limit": strconv.Itoa(snapshot.ProjectConcurrent),
			})
		}
	// 额度挡住时说清**是哪一家、什么时候能好**（#46）。
	//
	// 2026-09-03 生产实撞：时间线只有一句「这一步要用的智能体，用量已经到了你设的阈值。
	// 条件恢复后会自动接着做」——不说是哪一家、在哪台机器、也不说要等多久。
	// 用户没法判断该等五分钟还是等到明天，而库里 resource_wait_detail 是 NULL。
	case ActionDispatchQuotaThreshold, ActionDispatchQuotaStale, ActionDispatchQuotaUnavailable:
		return actionQuotaWaitParams(snapshot, strings.TrimPrefix(dispatchCode, "dispatch_"))
	}
	// 其余情况一个参数都不需要：等待原因码（actionResourceWaitReasonOf）已经把
	// 「是哪一类挡住的」说全了，界面按码查文案即可。
	return ""
}

// actionQuotaWaitParams 找出被额度挡住的那一档，把「谁、在哪、几时恢复」写成参数。
//
// 🔴 只报**事实**：机器标识由界面翻成机器名，智能体名用户本来就认得，恢复时刻取额度窗口
// 自己报的那个。取不到就少给一个参数——界面按有几个参数组句子，不编。
func actionQuotaWaitParams(snapshot ActionResourceSnapshot, reason string) string {
	for _, target := range snapshot.Targets {
		if target.Reason != reason {
			continue
		}
		params := map[string]string{
			"machineId": target.MachineID,
			"agent":     target.Agent,
		}
		var resumeAt int64
		for _, bucket := range target.QuotaBuckets {
			for _, window := range bucket.Windows {
				if window.ResetsAt <= 0 {
					continue
				}
				if resumeAt == 0 || window.ResetsAt < resumeAt {
					resumeAt = window.ResetsAt
				}
			}
		}
		if resumeAt > 0 {
			params["resumeAt"] = strconv.FormatInt(resumeAt, 10)
		}
		return encodeActionWaitParams(params)
	}
	return ""
}

// encodeActionWaitParams 把补充参数编成一小段 JSON。
//
// 这个字段以前装的是**中文句子**，直接显示给用户，撞在红线上
// （「relay 只回码不回文案，服务端没有账号语言这个概念」）；而且那些句子自己也有毛病：
// 每条自带句号，被调用方拼接时又补一个，界面上就成了「……暂不可用。。你想怎么办？」。
//
// 现在它只装**数字**，句子由界面按 reason 码 + 这些数字组。
// 存量数据里仍是中文句子：界面解析不出 JSON 时原样显示即可，不必迁移。
func encodeActionWaitParams(params map[string]string) string {
	if len(params) == 0 {
		return ""
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return ""
	}
	return string(raw)
}

// enterActionResourceWait 把行动置入「等待名额」，或在已经等着时推进一次重试计数。
// 返回是否该问人了。
func (a *App) enterActionResourceWait(
	ctx context.Context,
	project ActionProject,
	reason, detail string,
	now time.Time,
) (ActionProject, bool, error) {
	if project.State != ActionProjectRunning && project.State != ActionProjectWaitingResource {
		return project, false, nil
	}
	if project.ResourceWaitSince.IsZero() {
		project.ResourceWaitSince = now
		project.ResourceWaitAttempts = 0
	}
	project.State = ActionProjectWaitingResource
	project.ResourceWaitReason = reason
	project.ResourceWaitDetail = detail
	if project.ResourceWaitAttempts < maxActionResourceWaitAttempts {
		project.ResourceWaitAttempts++
	}
	updated, err := a.actionRuntime.UpdateProject(ctx, project)
	if err != nil {
		return project, false, err
	}
	waited := now.Sub(updated.ResourceWaitSince)
	askNow := waited >= actionResourceWaitAskAfter ||
		updated.ResourceWaitAttempts >= maxActionResourceWaitAttempts ||
		// 等不到的东西，一秒都不该让人等。
		//
		// 那五分钟的门槛是为「名额此刻被占着」设的：等一等确实会好。而 needsHuman /
		// noScope 这两条按定义等不到——`actionResourceWaitIsPermanent` 说的就是这件事。
		// 让它们也去排那五分钟，等于先让用户对着一行「正在安排」干等，再告诉他
		// 「其实第一秒就该叫你」。2026-08-28 生产实拍：n2 03:41:15 被硬拒，
		// 到 04:42:25 才等到那个问，**整整 1 小时 1 分钟**里界面上没有任何动作可做。
		actionResourceWaitIsPermanent(updated.ResourceWaitReason)
	return updated, askNow, nil
}

// leaveActionResourceWait 在终于派出去之后把等待痕迹清干净。
func (a *App) leaveActionResourceWait(ctx context.Context, project ActionProject) (ActionProject, error) {
	if project.State != ActionProjectWaitingResource && project.ResourceWaitSince.IsZero() {
		return project, nil
	}
	if project.State == ActionProjectWaitingResource {
		project.State = ActionProjectRunning
	}
	project.ResourceWaitSince = time.Time{}
	project.ResourceWaitReason = ""
	project.ResourceWaitDetail = ""
	project.ResourceWaitAttempts = 0
	updated, err := a.actionRuntime.UpdateProject(ctx, project)
	if err != nil {
		return updated, err
	}
	// 等待没了，为等待而发的那个问也该没了。
	//
	// 派出去了就意味着「暂时派不出下一步，你想怎么办」的前提已经不成立。
	// 不作废它，用户会在时间线中间看到一条永远待回复的问话——夹在「已经做完了」的上方，
	// 三个选项回答哪个都没有意义（2026-08-27 行动 `ap_c82cb510` 实拍）。
	//
	// 作废失败不影响这次派发：活已经派出去了，一条没清干净的提醒不该让它回滚。
	a.supersedeActionWaitQuestions(ctx, updated)
	return updated, nil
}

// supersedeActionWaitQuestions 把这场行动里**为等待而发**的问一次性作废。
//
// 只挑云鸢自己发的那两个码：领队与执行体自己写的问话没有 questionCode，
// 它们问的也不是调度状况——那些必须留着等人真的回答。
// actionSelfAskedQuestionCodes 是**云鸢自己发的**那些问的码。
//
// 它单独列出来，是因为「新加一种问话」这件事有一个不会报错的漏法：
// 加了关键变更的授权请求（action.approve.critical），却没把它接进这张表——
// 于是那条问在前提已经不成立之后仍然挂在时间线上，而四种旧的等待问话都会被收掉。
// 加了一半的东西不会报错，只会安静地留在界面上（修的正是同一种形态）。
//
// 领队与执行体自己写的问话**不在其中**：它们没有 questionCode，问的也不是云鸢那点调度状况，
// 作废它们等于替它们决定「这个不用答了」。
func actionSelfAskedQuestionCodes() []string {
	return []string{
		actionWaitQuestionResource, actionWaitQuestionBlocked,
		actionWaitQuestionBlockedStep,
		actionWaitQuestionWorkspace, actionWaitQuestionWorkspaceStep,
		actionApproveQuestionCritical,
	}
}

func (a *App) supersedeActionWaitQuestions(ctx context.Context, project ActionProject) {
	if a.actionRuntime == nil || project.ID == "" || project.Owner == "" {
		return
	}
	count, err := a.supersedeSelfAskedQuestions(ctx, project.Owner, project.ID)
	if err != nil {
		a.log.Warn("relay: 作废已失效的等待提问失败",
			zap.String("project", project.ID), zap.Error(err))
		return
	}
	if count > 0 {
		a.pushActionAttention(ctx, project.Owner)
	}
	if count > 0 {
		a.log.Info("relay: 等待已解除，作废为它发出的提问",
			zap.String("project", project.ID), zap.Int("superseded", count))
	}
}

// actionResourceWaitDue 判断这一轮该不该再试一次。退避读的是已重试次数，
// 起点是这一轮等待的开始时刻。
func actionResourceWaitDue(project ActionProject, now time.Time) bool {
	if project.ResourceWaitSince.IsZero() {
		return true
	}
	return !now.Before(project.ResourceWaitSince.Add(
		actionResourceWaitBackoff(project.ResourceWaitAttempts),
	))
}

// 等待名额的稳定原因码。它们是给界面定位用的，不是给用户读的句子——
// 界面据此说人话，云鸢这边只保证同一种情况永远是同一个码。
const (
	actionResourceWaitReasonBusy = "slots_taken"
	// agent_quota 曾经一个码压着四种处置：阈值触发（用户自己配的）、
	// 数据陈旧、读不到、要人决定。界面统一说「账号额度暂时不够」——
	// 2026-08-27 实测那次，codex 的额度用了 68%、**还剩三成**，那句话在字面上就是错的。
	// 四种的下一步完全不同（调阈值 / 等刷新或改 onUnavailable / 查登录 / 去拍板），
	// 合成一句话，用户只能瞎试。
	actionResourceWaitReasonQuota            = "agent_quota"
	actionResourceWaitReasonQuotaThreshold   = "agent_quota_threshold"
	actionResourceWaitReasonQuotaStale       = "agent_quota_stale"
	actionResourceWaitReasonQuotaUnavailable = "agent_quota_unavailable"
	actionResourceWaitReasonNeedsDecision    = "agent_quota_decision"
	actionResourceWaitReasonConcurrency      = "concurrency_limit"
	actionResourceWaitReasonCooldown         = "start_cooldown"
	// 以下五条此前没有自己的码，全被 default 兜进 agent_quota。
	// 界面据码说话，码错了说的话就一定错——而且错得很像真的。
	actionResourceWaitReasonOffline    = "machine_offline"
	actionResourceWaitReasonSchedule   = "outside_schedule"
	actionResourceWaitReasonNoAgent    = "agent_unavailable"
	actionResourceWaitReasonDenied     = "target_denied"
	actionResourceWaitReasonNoWorkspce = "workspace_unreachable"
	// 「工作区被自己的另一步占着」此前没有自己的码，
	// 被 resource_busy 一路兜进 slots_taken。四处说法因此各说各话：
	// 时间线说「工作区或独占资源正被别人占着」（对）、徽标说「等待可用名额」（错，名额空着）、
	// 问话主句说「正在等一个能干活的执行智能体」（错，智能体有的是）、库里记 slots_taken（错）。
	// 后果不是措辞难看：用户会去调大并发额度，而那个旋钮对这件事完全无效。
	//
	// 另外「被**别人**占着」也不准——占着它的是这场行动**自己的另一个节点**，
	// 所以这条码的文案参数里带着那一步的名字。
	actionResourceWaitReasonWorkspaceBusy = "workspace_busy"
	// 这两条与上面所有码有本质区别：**等下去不会变好**。
	// 名额、冷却、额度、离线都可能自己恢复，这两条只有人介入才会变，
	// 所以界面上那句「会在腾出名额后自动接着做」对它们是**假话**。
	actionResourceWaitReasonNeedsHuman = "needs_human"
	actionResourceWaitReasonNoScope    = "scope_not_granted"
	// actionResourceWaitReasonMachinePurpose：领队所在的电脑被标成了环境机 / 生产机。
	actionResourceWaitReasonMachinePurpose = "machine_kind_not_dispatchable"
	// actionResourceWaitReasonBlockedDependency：还有步骤没做完，却**一步都开不了工**——
	// 它们等的那一步没做成。
	//
	// 🔴 这种僵局此前没有任何人负责：没有工单在动、没有领队在跑、也没有可派的节点，
	// 于是每一轮推进都空转一次，界面上写着「执行中」。2026-09-03 生产实撞：
	// 我把返工用尽的那一步取消掉之后，依赖它的 7 个节点全部 pending，
	// 行动静默停摆 57 分钟（卡死收敛要 90 分钟才会介入，而它给的结局是「判死」，
	// 不是用户此刻要的「那剩下的活还做不做」）。
	actionResourceWaitReasonBlockedDependency = "blocked_dependency"
	// 分不出来时说「分不出来」，不冒充额度。
	actionResourceWaitReasonUnknown = "no_eligible_target"
)

// 云鸢自己发问用的码。界面按码查文案（中英各一份），云鸢这边一个字的正文都不出。
const (
	actionWaitQuestionResource = "action.wait.resource"
	actionWaitQuestionBlocked  = "action.wait.blocked"
	// 工作区排队要有自己的问法，不能继续借「等一个能干活的执行智能体」。
	//
	// 2026-08-29 实拍：智能体有的是、名额 4/16 空着，而卡的是 capacity=1 的工作区锁。
	// 用那句话问人，人只会去调并发额度——一个对这件事完全无效的旋钮。
	// 说得出占着它的是哪一步时用带名字的那条：「在等本行动的『改代码』这一步」。
	actionWaitQuestionWorkspace     = "action.wait.workspace"
	actionWaitQuestionWorkspaceStep = "action.wait.workspace.step"

	actionWaitOptionKeepWaiting = "action.wait.keepWaiting"
	actionWaitOptionRetryNow    = "action.wait.retryNow"
	actionWaitOptionRearrange   = "action.wait.rearrange"
	actionWaitOptionEnd         = "action.wait.end"

	// 依赖失败的僵局要有自己的问法与出路。
	//
	// 2026-09-05 实际运行验证（I8）：第 ⑥ 步失败、后面 7 步全在等它，云鸢问的是「派不出下一步，
	// 等下去不会自己变好」，出路里给了「我调整过了，现在再试一次」——那是资源等待的语义
	// （调并发、改策略、装智能体），这里用户根本没有东西可调，点下去只会原样再问一遍；
	// 卡片也没说是**哪一步、为什么**没做成。现在：卡片点名那一步与原因，出路是
	// 「重试那一步 / 换个方式办 / 结束」。「我调整过了」只留给真有东西可调的那些等待。
	actionWaitQuestionBlockedStep = "action.wait.blocked.step"
	actionWaitOptionRetryFailed   = "action.wait.retryFailed"
)

// actionDecisionTakesOverProject 回答「这条问一发出去，行动是不是就该改说『在等你拍板』」。
//
// 两种情形要合并成同一个答案：
//
//   - 在跑 → 有问要答，当然是在等人；
//   - 停在**永远等不到**的那种等待上（needsHuman / noScope）→ 这场行动此刻真正在等的
//     就是人，不是名额。此前它留在 `waiting_resource` 上，于是用户中途说的那句话被
//     `actionUserMessageDispositionOf` 判成「排队等领队下一轮」，而那一轮永远不会来
//     （2026-08-28 实际运行验证，见该函数注释）。
//
// **临时性的等待不在此列**：等名额、等冷却、等机器上线的那些照旧留在 waiting_resource 上。
// 它们是可派发状态，名额一空 harness 就会自己接着派；改成 waiting_decision 会让这条自愈
// 的路被一个「你想怎么办」堵死，非要人答一句才动。
func actionDecisionTakesOverProject(project ActionProject) bool {
	if project.State == ActionProjectRunning {
		return true
	}
	return project.State == ActionProjectWaitingResource &&
		actionResourceWaitIsPermanent(project.ResourceWaitReason)
}

// actionResourceWaitIsPermanent 回答「这一条等下去有没有意义」。
//
// 它决定界面敢不敢说「会自动接着做」，也决定要不要立刻把人叫来。
func actionResourceWaitIsPermanent(reason string) bool {
	switch reason {
	case actionResourceWaitReasonNeedsHuman, actionResourceWaitReasonNoScope,
		// 电脑被标成环境机 / 生产机：只有用户换机器或改用途才会变。
		actionResourceWaitReasonMachinePurpose:
		return true
	// 这三条同样**等下去不会变好**，只是此前被当成了「待会儿就行」。
	//
	// 2026-09-03 生产实撞（行动 ap_b183c1fa）：mac 上不存在那条 Linux 路径，
	// 而界面写着「等待可用名额」、时间线承诺「条件恢复后会自动接着做」——
	// mac 永远不会自己长出那个目录。问话给的三个选项是「继续等 / 我调整过了再试 / 结束」，
	// 没有一个解得开；用户照那句承诺去等，等到的只有 24 张空工单。
	//
	//	没有这个目录  → 换一台机器，或让用户先把仓库放上去；
	//	策略挡着     → 用户去设置里开；
	//	没装这一家   → 用户去装。
	//
	// 三条都要人动手，所以问话要给「换个方式办」，而不是「继续等」。
	case actionResourceWaitReasonNoWorkspce,
		actionResourceWaitReasonDenied,
		actionResourceWaitReasonNoAgent,
		// 依赖的那一步没做成：等下去它不会自己变成做成了。
		actionResourceWaitReasonBlockedDependency:
		return true
	default:
		return false
	}
}

func actionResourceWaitReasonOf(dispatchCode string) string {
	if strings.HasPrefix(dispatchCode, "dispatch_") && dispatchConcurrencyReason(strings.TrimPrefix(dispatchCode, "dispatch_")) {
		return actionResourceWaitReasonConcurrency
	}
	switch dispatchCode {
	case "resource_busy":
		return actionResourceWaitReasonBusy
	case "dispatch_" + ActionDispatchCooldown:
		return actionResourceWaitReasonCooldown
	case "dispatch_" + ActionDispatchNeedsHuman:
		return actionResourceWaitReasonNeedsHuman
	case "dispatch_" + ActionDispatchScopeNotGranted:
		return actionResourceWaitReasonNoScope
	case "dispatch_" + ActionDispatchMachinePurpose:
		return actionResourceWaitReasonMachinePurpose
	case "dispatch_" + ActionDispatchQuotaThreshold:
		return actionResourceWaitReasonQuotaThreshold
	case "dispatch_" + ActionDispatchQuotaStale:
		return actionResourceWaitReasonQuotaStale
	case "dispatch_" + ActionDispatchQuotaUnavailable:
		return actionResourceWaitReasonQuotaUnavailable
	case "dispatch_" + ActionDispatchAccountUnconfirmed:
		return actionResourceWaitReasonQuotaUnavailable
	case "dispatch_" + ActionDispatchDecisionRequired:
		return actionResourceWaitReasonNeedsDecision
	case "dispatch_" + ActionDispatchMachineOffline:
		return actionResourceWaitReasonOffline
	case "dispatch_" + ActionDispatchOutsideSchedule:
		return actionResourceWaitReasonSchedule
	case "dispatch_" + ActionDispatchAgentUnavailable:
		return actionResourceWaitReasonNoAgent
	case "dispatch_" + ActionDispatchMachineDenied,
		"dispatch_" + ActionDispatchAgentDenied:
		return actionResourceWaitReasonDenied
	case "dispatch_" + ActionDispatchWorkspaceUnreachable:
		return actionResourceWaitReasonNoWorkspce
	case "dispatch_" + ActionDispatchWorkspaceBusy:
		return actionResourceWaitReasonWorkspaceBusy
	case "dispatch_" + ActionDispatchBlockedDependency:
		return actionResourceWaitReasonBlockedDependency
	default:
		return actionResourceWaitReasonUnknown
	}
}

// recordActionResourceWait 把一次「派不出去」记成显式的等待状态，并在等太久时问人。
//
// 🔴 它**不唤起领队**。资源阻塞是调度问题，不是计划问题——让模型去评估「为什么没派出去」
// 既花钱又解决不了。领队只在节点到终态时被唤起，两条路不许混。
func (a *App) recordActionResourceWait(
	ctx context.Context,
	owner string,
	project ActionProject,
	dispatchCode string,
) {
	a.recordActionResourceWaitWith(ctx, owner, project, dispatchCode, true, "")
}

func (a *App) recordActionResourceWaitWith(
	ctx context.Context,
	owner string,
	project ActionProject,
	dispatchCode string,
	ask bool,
	detail string,
) {
	now := time.Now().UTC()
	if detail == "" {
		if snapshot, err := a.buildActionResourceSnapshot(ctx, owner, project); err == nil {
			detail = actionResourceWaitDetail(snapshot, dispatchCode)
		}
	}
	updated, askNow, err := a.enterActionResourceWait(
		ctx, project, actionResourceWaitReasonOf(dispatchCode), detail, now,
	)
	if err != nil {
		a.log.Warn("relay: 记录等待名额状态失败",
			zap.String("project", project.ID), zap.String("code", dispatchCode), zap.Error(err))
		return
	}
	if !askNow || !ask {
		return
	}
	// direct / route 只是借内部运行图承载一次性委托，不是行动中心里的受管行动。
	// 等名额事实由委托事件流回给调用方；在这里再造一条行动决策，会让一句简单对话凭空变成
	// 「等你决定怎么处理的行动」，同时把导航红点永久点亮。
	if updated.DelegateSource.AppID != "" && updated.DelegateMode != DelegateModeManaged {
		return
	}
	a.askAboutActionResourceWait(ctx, owner, updated, now)
}

// askAboutActionResourceWait 走既有的决策提醒链路告诉用户：这场行动停在等名额上了。
//
// 三条出路都写进选项里——继续等 / 提高并发上限 / 结束这个行动。**不许静默僵着**：
// 一场看起来「进行中」实际早停了的行动，比一次明确的失败更难被发现。
func (a *App) askAboutActionResourceWait(
	ctx context.Context,
	owner string,
	project ActionProject,
	now time.Time,
) {
	if a.actionRuntime == nil {
		return
	}
	// 同一轮等待只问一次：幂等键锚在这一轮的起点上，重试多少次都不会变成一串提醒。
	// 用紧凑时间戳而不是 RFC3339——幂等键有长度上界，项目 id 已经占掉一大半。
	key := "resource-wait:" + project.ID + ":" +
		strconv.FormatInt(project.ResourceWaitSince.UTC().UnixNano(), 36)
	// 云鸢自己发的问只给码和参数，句子由界面按用户的语言组。
	// 这里曾经直接拼中文（英文用户会收到中文），而且拼出来还是错的：
	// detail 每条自带句号、拼接又补一个 → 双句号；「当前占用：」这个前缀对
	// 12 条 detail 里的 7 条根本不成立（离线、没装、不在时段…都不是"占用"）。
	//
	// 选项按「等不等得到」分：等不到的东西不给「继续等待」，
	// 给了就是骗人——2026-08-27 那场行动等的是一个永远不会来的名额。
	permanent := actionResourceWaitIsPermanent(project.ResourceWaitReason)
	questionCode := actionWaitQuestionResource
	optionCodes := []string{
		actionWaitOptionKeepWaiting,
		actionWaitOptionRetryNow,
		actionWaitOptionEnd,
	}
	if permanent {
		questionCode = actionWaitQuestionBlocked
		optionCodes = []string{
			actionWaitOptionRearrange,
			actionWaitOptionRetryNow,
			actionWaitOptionEnd,
		}
	}
	params := map[string]string{}
	if project.ResourceWaitReason != "" {
		params["reason"] = project.ResourceWaitReason
	}
	if project.ResourceWaitDetail != "" {
		params["detail"] = project.ResourceWaitDetail
	}
	// 工作区排队问的是另一件事：卡的不是名额也不是智能体，
	// 是这场行动**自己的另一步**正占着同一个目录。「换个方式办」在这里是有用的
	// （让领队把这几步排到不同工作区或不同机器上），而「我调整过了再试一次」不是——
	// 用户改不了这把锁。
	if project.ResourceWaitReason == actionResourceWaitReasonBlockedDependency {
		optionCodes = []string{
			actionWaitOptionRetryFailed,
			actionWaitOptionRearrange,
			actionWaitOptionEnd,
		}
		if blocked := actionWaitParamsOf(project.ResourceWaitDetail); blocked["step"] != "" {
			questionCode = actionWaitQuestionBlockedStep
			for _, key := range []string{"step", "n", "failure"} {
				if value := strings.TrimSpace(blocked[key]); value != "" {
					params[key] = value
				}
			}
		}
	}
	if project.ResourceWaitReason == actionResourceWaitReasonWorkspaceBusy {
		questionCode = actionWaitQuestionWorkspace
		if step := actionWaitStepName(project.ResourceWaitDetail); step != "" {
			questionCode = actionWaitQuestionWorkspaceStep
			params["step"] = step
		}
		optionCodes = []string{
			actionWaitOptionKeepWaiting,
			actionWaitOptionRearrange,
			actionWaitOptionEnd,
		}
	}
	if len(params) == 0 {
		params = nil
	}
	updated, event, created, err := a.actionRuntime.RequestDecision(ctx, ActionDecisionRequest{
		Owner: owner, ProjectID: project.ID,
		SessionID:      project.OrchestratorSessionID,
		QuestionCode:   questionCode,
		QuestionParams: params,
		OptionCodes:    optionCodes,
		IdempotencyKey: key,
		Now:            now,
	})
	if err != nil {
		a.log.Warn("relay: 等待名额提醒创建失败")
		return
	}
	if !created {
		return
	}
	a.notifyActionInbox(event)
	a.emitDecisionAttention(owner, event, attentionEmission{
		accountID: owner,
		kind:      AttentionDecision,
		notifType: notify.TypeActionDecisionRequested,
		eventID:   event.ID,
		// actionTitle 少不得：这条通知没有会话可定位（领队是 headless 的），
		// 不带行动名就会在 emitAttention 那道「说不清哪个会话就不打扰」的门上被**静默丢掉**——
		// 只在日志里留一行 warn，用户那边一个字都收不到。
		//
		// 2026-08-28 实际运行验证：那场行动 03:41 起停在「需要你本人拍板」，
		// 而 notifications 表里 08-28 一整天一条 action.decision_requested 都没有
		//（最近一条停在 08-22）。**最该叫人的那一刻，恰恰是唯一没叫的一刻。**
		// 同一个坑 askAboutLeadUnavailable 早就填过了，这一处漏了。
		actionProjectID: updated.ID,
		actionTitle:     updated.Title,
	})
}

// actionWaitStepName 从等待明细里取出「占着工作区的是哪一步」的名字。
//
// 那是**领队给这一步起的名字**，界面本来就在展示它（步骤列表、执行会话名都取它），
// 原样带过去不违「relay 只回码不回文案」——那条红线管的是云鸢自己说的话。
func actionWaitStepName(detail string) string {
	return strings.TrimSpace(actionWaitParamsOf(detail)["step"])
}

// actionWaitParamsOf 解开 enterActionResourceWait 记下的等待细节（JSON 键值对）；不是那种形状就给空表。
func actionWaitParamsOf(detail string) map[string]string {
	detail = strings.TrimSpace(detail)
	if !strings.HasPrefix(detail, "{") {
		return map[string]string{}
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(detail), &params); err != nil || params == nil {
		return map[string]string{}
	}
	return params
}
