package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// 用户在网页 / 手机上答复领队提出的待决策。
//
// 🔴 在此之前，用户唯一能答复的地方是领队那台机器上的终端——人不在电脑前就只能干等，
// 而项目会一直停在「等决策」上永不结算。这个端点让答复回到用户手上：写下选择 → 这条待决策
// 结清 → 项目继续往前走 → 答复同时递进领队会话，让它知道人已经拍板了。

type actionDecisionAnswerRequest struct {
	Answer string `json:"answer"`
}

func (a *App) postActionDecisionAnswer(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionDecisionAnswerRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	answer := strings.TrimSpace(req.Answer)
	if !validActionText(answer, 4096, true) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_answer"})
		return
	}
	seq, parseErr := strconv.ParseUint(strings.TrimSpace(c.Param("seq")), 10, 64)
	if parseErr != nil || seq == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_decision"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	// owner + projectID 一起进查询，越权读天然拿不到别人的待决策。
	events, err := a.actionRuntime.ListDecisionInbox(ctx, actor, project.ID, seq-1, true, 1)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "action_runtime_unavailable"})
		return
	}
	// 工单级的提问同样能在这里答。
	//
	// 此前这一行还有一个 `events[0].WorkOrderID != ""` 的拒绝条件，而 RequestDecision 是允许
	// 执行智能体在自己的会话里提问的——于是那类问题落进来之后，网页上只有一个「打开任务」
	// 按钮、没有任何答复入口，项目停在等人拍板、红点常亮，用户唯一的出路是取消整场行动。
	//
	// 用户不需要知道「项目级 / 工单级」这个区分：在时间线里它就是一条消息，答复入口与领队提问
	// 长得一样。投递按事件的归属走（见 deliverActionDecisionAnswer）。
	if len(events) == 0 || events[0].Seq != seq || events[0].Type != InboxDecisionRequested {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}

	a.settleActionDecision(c, ctx, actor, project, events[0], answer)
}

// actionDecisionSettlement 是一条答复落实之后的事实，交给外壳各自渲染。
//
// 🔴 两种外壳看得见的东西不一样：网页那份能拿到整个行动对象，通用委托面**不能**——
// 它是第三方产品，行动对象里有机器标识、编排会话、快照与限额，都不在委托契约的范围内。
// 所以结算这一段只产出事实，响应形状由各自的 handler 决定。
type actionDecisionSettlement struct {
	Project ActionProject
	Event   DecisionInboxEvent
	// Answered 说明**这一次调用**有没有真的写进一条答复。
	//
	// 重复回答（重复点击、多端同时答、调用方按 at-least-once 重投）为 false：第一次说了算，
	// 后来的既不覆盖答案也不再递进给任何人，但仍然回 200 —— 对重试者而言这条问题确实已经
	// 答上了，把它变成错误只会让调用方以为出了问题而继续重试。
	Answered bool
}

// errActionDecisionLeadUnreachable：答复送不到提问的人手上。它不是「答错了」，
// 是这一刻投不出去——所以一个字都不改，让调用方稍后再答一次。
var errActionDecisionLeadUnreachable = errors.New("action decision: lead unreachable")

// errActionDecisionNotPending：这条提问已经不在等了（别处先答了、正在被别处投递、或已作废）。
// 结算里附着它此刻的样子，外壳按各自的契约渲染。
var errActionDecisionNotPending = errors.New("action decision: not pending")

// actionDecisionClaimPrefix 是「这条提问正被某一路答复占住、还在投递」时结清者上记的票。
// 投递成功后换成真正的答复者；失败就放回去。读到这个前缀的事件说明答复还没落定。
const actionDecisionClaimPrefix = "claim-"

func newActionDecisionClaim() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return actionDecisionClaimPrefix + hex.EncodeToString(raw[:])
}

func actionDecisionClaimToken(value string) bool {
	return strings.HasPrefix(value, actionDecisionClaimPrefix) && len(value) > len(actionDecisionClaimPrefix) && len(value) <= 64
}

// actionDecisionClaimInFlight：这条提问的答复已经占住、还没投递完（结论未定，可能被放回去）。
func actionDecisionClaimInFlight(event DecisionInboxEvent) bool {
	return event.AckedAt != nil && actionDecisionClaimToken(event.AckedBySessionID)
}

// actionDecisionClaimStaleAfter：占住之后过了这么久还没确认也没放回，就当那一路已经不在了
// （请求断开之后的收尾也失败了、relay 正好重启），由对账循环放回去（汇流 DC-1 复审 C1）。
// 投递本身是秒级的（路由一帧或落一行库），两分钟足够把正常在投的那一路让过去。
const actionDecisionClaimStaleAfter = 2 * time.Minute

// actionDecisionClaimFinishTimeout 是占住之后那几步（投递、确认或放回、兑现后果）自带的时限。
const actionDecisionClaimFinishTimeout = 10 * time.Second

// actionDecisionEventAsSeen 是给人看的那一份：投递中的占位还没有结论，照「仍在等」呈现
// （汇流 DC-1 复审 C2）——不显示一句还没确认的答复，投递失败放回之后界面也不必改口。
func actionDecisionEventAsSeen(event DecisionInboxEvent) DecisionInboxEvent {
	if !actionDecisionClaimInFlight(event) {
		return event
	}
	event.AckedAt = nil
	event.AckedBySessionID = ""
	event.Payload.Answer = ""
	return event
}

// settleActionDecision 把一条答复落实到底，并渲染**网页**那份响应。
func (a *App) settleActionDecision(
	c *gin.Context,
	ctx context.Context,
	actor string,
	project ActionProject,
	event DecisionInboxEvent,
	answer string,
) {
	settlement, err := a.settleActionDecisionAnswer(ctx, actor, project, event, answer)
	writeActionDecisionSettlement(c, settlement, err)
}

// writeActionDecisionSettlement 渲染网页那份结算响应（按 seq 答与底部输入框共用）。
func writeActionDecisionSettlement(c *gin.Context, settlement actionDecisionSettlement, err error) {
	if errors.Is(err, errActionDecisionLeadUnreachable) {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "lead_unreachable", "project": settlement.Project, "event": settlement.Event,
			"answered": false, "deliveredToLead": false,
		})
		return
	}
	if errors.Is(err, errActionDecisionNotPending) {
		// 别处先答了 / 正在投递 / 已作废：如实回现状，不重复递进。投递中的照「仍在等」给（C2）。
		c.JSON(http.StatusConflict, gin.H{
			"error": "decision_not_pending", "project": settlement.Project, "event": actionDecisionEventAsSeen(settlement.Event),
			"answered": false, "deliveredToLead": false,
		})
		return
	}
	if err != nil {
		writeActionAPIError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"project": settlement.Project, "event": settlement.Event,
		"answered": settlement.Answered, "deliveredToLead": settlement.Answered,
	})
}

// settleActionDecisionAnswer 把一条答复落实到底：占住 → 投递 → 落定 → 兑现后果 → 重算「等人拍板」→ 回读。
//
// 🔴 它有四个调用方（「等你决定」里的卡、网页按 seq 答、从底部输入框说话、发起委托的产品在原处回答），
// 必须共用同一段——这几步的**顺序**是被真实事故钉下来的，几份实现迟早会在其中一步上漂开。
//
// 🔴 先原子占住，再投递（汇流 DC-1 复审 S1）。此前是「看内存里的快照没结清 → 投递 → 结清」，
// 不看结清实际动了几行：卡上答 A、委托方同时答 B，两路都看见「没结清」，两句都投给了领队；
// 答复撞上「结束行动」也一样。现在用一条带条件的写（acked_at 为空）把这条提问占住，影响一行才算占到，
// 只有占到的那一路投递；没占到回 errActionDecisionNotPending。
//
// 🔴 投不出去就放回去（此前的事故：先结清再投递，领队会话已经不在时答复被静默吞掉）：
// 占位释放，提问回到「在等你」，用户还能再答一次；响应如实说没送到。
func (a *App) settleActionDecisionAnswer(
	ctx context.Context,
	actor string,
	project ActionProject,
	event DecisionInboxEvent,
	answer string,
) (actionDecisionSettlement, error) {
	claim := newActionDecisionClaim()
	claimed, err := a.actionRuntime.AckDecisionInbox(
		ctx, actor, project.ID, claim, []uint64{event.Seq}, answer, time.Now().UTC(),
	)
	if err != nil {
		return actionDecisionSettlement{Project: project, Event: event}, err
	}
	if claimed != 1 {
		return actionDecisionSettlement{Project: project, Event: a.rereadDecisionEvent(ctx, actor, project.ID, event)},
			errActionDecisionNotPending
	}
	// 🔴 占到之后的每一步都不再跟着请求走（汇流 DC-1 复审 C1）：客户端在投递中断开，请求的 ctx 一取消，
	// 确认或放回就写不进库，这条提问会一直挂着占位票——卡已离场、委托方重投永远是「稍后再发」。
	// 改用不随请求取消、自带时限的 ctx 把这一次答复收完；万一还是没收完（relay 正好重启），
	// 对账循环会在 actionDecisionClaimStaleAfter 之后把占位放回去。
	ctx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), actionDecisionClaimFinishTimeout)
	defer cancelFinish()
	if !a.deliverActionDecisionAnswer(ctx, actor, project, event, answer) {
		if _, releaseErr := a.actionRuntime.FinishDecisionInboxClaim(
			ctx, actor, project.ID, event.Seq, claim, "", true,
		); releaseErr != nil {
			a.log.Warn("relay: 答复没送到，放回提问失败", zap.String("project", project.ID), zap.Error(releaseErr))
		}
		// 占住的这一刻行动正好结束了：结束那一路跳过了被占住的这条，放回来之后由这里补作废。
		if current, found, getErr := a.actionRuntime.GetProject(ctx, actor, project.ID); getErr == nil && found {
			project = current
			if actionProjectTerminal(current.State) {
				a.voidOpenQuestionsOfEndedProject(ctx, actor, project.ID)
			}
		}
		// 占住期间这张卡被当成已答离场了，放回之后让它回来。
		a.pushActionAttention(ctx, actor)
		return actionDecisionSettlement{Project: project, Event: a.rereadDecisionEvent(ctx, actor, project.ID, event)},
			errActionDecisionLeadUnreachable
	}

	answeredBy := project.OrchestratorSessionID
	if answeredBy == "" {
		answeredBy = actionDecisionAnsweredByUser
	}
	confirmed, err := a.actionRuntime.FinishDecisionInboxClaim(
		ctx, actor, project.ID, event.Seq, claim, answeredBy, false,
	)
	if err != nil {
		return actionDecisionSettlement{Project: project, Event: event}, err
	}
	if !confirmed {
		// 占位已经不是这张票了：只会是对账循环判它超时放了回去（投递拖过了 actionDecisionClaimStaleAfter）。
		// 答复已经送出，但这条提问回到了「在等你」——如实记下来，不假装落定了。
		a.log.Warn("relay: 答复送出后占位已被放回，提问回到在等",
			zap.String("project", project.ID), zap.Uint64("seq", event.Seq))
		return actionDecisionSettlement{Project: project, Event: a.rereadDecisionEvent(ctx, actor, project.ID, event)},
			errActionDecisionNotPending
	}
	a.notifyActionInbox(event)
	// 答复落了账，铃铛里那条「在等你拍板」也随之结清。
	a.settleDecisionNotification(ctx, actor, event.ID)
	// 「等你决定」里那张卡随之离场。
	a.pushActionAttention(ctx, actor)
	// 🔴 有几类问话的选项是**要有后果的**：答完就得真的发生点什么，
	// 否则用户点了「结束这个行动」，界面照旧写着「进行中」，行动却再也不动——
	// 那比不给选项更糟。
	project = a.applyActionDecisionOutcome(ctx, actor, project, event, answer)
	project = a.reconcileActionProjectWaitingDecision(ctx, actor, project)
	return actionDecisionSettlement{Project: project, Event: a.rereadDecisionEvent(ctx, actor, project.ID, event), Answered: true}, nil
}

// rereadDecisionEvent 回读这条提问此刻的样子；读不到就给原样。
func (a *App) rereadDecisionEvent(ctx context.Context, owner, projectID string, event DecisionInboxEvent) DecisionInboxEvent {
	if refreshed, err := a.actionRuntime.ListDecisionInbox(
		ctx, owner, projectID, event.Seq-1, true, 1,
	); err == nil && len(refreshed) == 1 && refreshed[0].Seq == event.Seq {
		return refreshed[0]
	}
	return event
}

// actionDecisionAnsweredByUser 记在收件箱事件的结清者上：领队会话已经不在时，答复仍然由人做出，
// 不能假装是某个会话结清的。
const actionDecisionAnsweredByUser = "user-console"

// actionDecisionVoidedBySystem 记在「随所属工单一起失去意义」的提问上。
//
// 结清者不能冒充某个会话，也不能冒充用户：那条问题没有人答过，它只是不再需要答了。
// 界面据 payload.answer 为空区分这两种「已结清」，说「这条问题随那一步结束」而不是「已回复」。
const actionDecisionVoidedBySystem = "action-void"

// reconcileActionProjectWaitingDecision 重算「等人拍板」。
//
// 🔴 此前它叫 resumeActionProjectAfterDecision，只在「用户从网页答复某条待决策」这一条路径上跑
// 口径挂在项目状态上，而那个状态**只有一条出口**——任何别的
// 方式让那条待决策失去意义（工单被取消、领队自己往下走了、答复发生在领队那台机器上），
// 项目就永久停在等人拍板，红点也就永久亮着。
//
// 现在它是一个幂等的重算：谁结清的都算，可以被多条路径反复触发（答复之后、工单进终态之后、
// 20 秒一轮的对账循环里）。两件事一起做：
//  1. 所属工单已经进终态的提问就地结清——那条问题已经没有意义，留着只会挡住整场行动；
//  2. 没有任何一条提问还在等人时，把项目拉回在跑，并立刻推一步。
func (a *App) reconcileActionProjectWaitingDecision(
	ctx context.Context,
	owner string,
	project ActionProject,
) ActionProject {
	if project.State != ActionProjectWaitingDecision {
		return project
	}
	// 🔴 先收占位（汇流 DC-1 复审 C1/C2）：超时的放回去成为待答；还在投递的照「仍在等」算——
	// 它的结论未定，投递失败会被放回。不算进去的话，这里会在投递的那几秒里把行动拉回在跑，
	// 放回之后行动状态与收件箱就对不上了。读不到就什么都不改。
	inFlight, err := a.sweepActionDecisionClaims(ctx, owner, project.ID)
	if err != nil {
		return project
	}
	pending, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, owner, project.ID, InboxDecisionRequested, false, 1000,
	)
	if err != nil {
		return project
	}
	moot := make([]uint64, 0)
	mootIDs := make([]string, 0)
	mootSettled := 0
	abandoned := make([]uint64, 0)
	abandonedIDs := make([]string, 0)
	blocking := inFlight
	now := time.Now().UTC()
	for _, event := range pending {
		if event.WorkOrderID != "" && a.actionWorkOrderSettledNow(ctx, owner, event.WorkOrderID) {
			moot = append(moot, event.Seq)
			mootIDs = append(mootIDs, event.ID)
			continue
		}
		// 提问的执行体已经不等了（过了它自己声明的截止时刻，或已交回 / 被打回）：
		// 作废并说清是为什么，而不是让整场行动停在一个没人等的问题上。
		if a.workerQuestionAbandoned(ctx, owner, event, now) {
			abandoned = append(abandoned, event.Seq)
			abandonedIDs = append(abandonedIDs, event.ID)
			continue
		}
		blocking++
	}
	for start := 0; start < len(abandoned); start += maxInboxAckBatch {
		end := start + maxInboxAckBatch
		if end > len(abandoned) {
			end = len(abandoned)
		}
		if _, voidErr := a.actionRuntime.VoidDecisionInboxEvents(
			ctx, owner, project.ID, abandoned[start:end], actionDecisionReasonWorkerGaveUp, now,
		); voidErr != nil {
			a.log.Warn("relay: 作废执行体已放弃等待的提问失败", zap.Error(voidErr))
			break
		}
	}
	for _, id := range abandonedIDs {
		a.settleDecisionNotification(ctx, owner, id)
	}
	if len(abandoned) > 0 {
		a.pushActionAttention(ctx, owner)
	}
	// 结清一次最多 128 条（收件箱那一层的上限）：整批递进去会被判无效，
	// 于是一条都清不掉，界面上那些早已失效的提问会一直挂着「在等你回复」。
	for start := 0; start < len(moot); start += maxInboxAckBatch {
		end := start + maxInboxAckBatch
		if end > len(moot) {
			end = len(moot)
		}
		n, ackErr := a.actionRuntime.AckDecisionInbox(
			ctx, owner, project.ID, actionDecisionVoidedBySystem, moot[start:end], "", time.Now().UTC(),
		)
		if ackErr != nil {
			a.log.Warn("relay: 结清随工单终态失效的提问失败")
			break
		}
		mootSettled += n
	}
	for _, id := range mootIDs {
		a.settleDecisionNotification(ctx, owner, id)
	}
	// 「等你决定」里那几张卡随之离场（汇流 DC-1 复审 S3）。
	if mootSettled > 0 {
		a.pushActionAttention(ctx, owner)
	}
	if blocking > 0 {
		return project
	}
	project.State = ActionProjectRunning
	updated, err := a.actionRuntime.UpdateProject(ctx, project)
	if err != nil {
		a.log.Warn("relay: 重算「等人拍板」后恢复行动项目失败")
		return project
	}
	// 状态真的动了才推：这个函数每 20 秒被对账循环调一遍，无条件推会把界面变成定时全量重载。
	a.pushActionProgress(ctx, owner, updated)

	return updated
}

// sweepActionDecisionClaims 收这个行动里的答复占位（汇流 DC-1 复审 C1）：
// 占住超过 actionDecisionClaimStaleAfter 还没确认也没放回的，放回去成为待答，并推 action.attention
// 让卡回到「等你决定」；返回还在投递中（没超时）的条数。
//
// 正常情况下占位几秒内就会落定或放回（那几步不随请求取消，见 settleActionDecisionAnswer）；
// 走到这里的只会是收尾本身也失败了，或者 relay 在投递中途重启。
func (a *App) sweepActionDecisionClaims(ctx context.Context, owner, projectID string) (int, error) {
	claims, err := a.actionRuntime.ListDecisionInboxClaims(ctx, owner, projectID, 1000)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	inFlight, released := 0, 0
	for _, event := range claims {
		if event.AckedAt == nil || now.Sub(*event.AckedAt) < actionDecisionClaimStaleAfter {
			inFlight++
			continue
		}
		ok, releaseErr := a.actionRuntime.FinishDecisionInboxClaim(
			ctx, owner, projectID, event.Seq, event.AckedBySessionID, "", true,
		)
		if releaseErr != nil {
			a.log.Warn("relay: 放回超时的答复占位失败", zap.String("project", projectID), zap.Error(releaseErr))
			inFlight++
			continue
		}
		if ok {
			released++
		}
	}
	if released > 0 {
		a.log.Info("relay: 放回超时的答复占位", zap.String("project", projectID), zap.Int("released", released))
		a.pushActionAttention(ctx, owner)
	}
	return inFlight, nil
}

// actionWorkOrderSettledNow 读一眼这张工单现在有没有最终结论。读不到就当**没有**：
// 宁可让一条提问继续等人，也不能因为一次查询失败把它悄悄结清掉。
func (a *App) actionWorkOrderSettledNow(
	ctx context.Context,
	owner, workOrderID string,
) bool {
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, workOrderID)
	if err != nil || !found || order.Owner != owner {
		return false
	}
	return actionWorkOrderSettled(order.State)
}

// deliverActionDecisionAnswer 把答复递到领队那边。
//
// 领队改成按需一次性调用之后，**答复不需要"送"给任何人**：它落在收件箱里，
// harness 下一次唤起领队评估时会连同当时的进展一起带上去。没有常驻会话，也就没有
// 「送不到」这种失败——这正是把领队从 PTY 里搬出来换到的东西之一。
//
// 存量行动（本版之前起的、仍挂着一把 PTY 领队）保持原路：那把 TUI 是交互式的，
// 光改状态它不会自己动起来，必须往里递一句话。
//
// 「送不到」在存量路径上有两种：会话已经结束 / 挂起（写进去也没人读），或它那台机器离线
// （帧发不出去）。两种都要在动收件箱之前判出来，否则答复就没了。
func (a *App) deliverActionDecisionAnswer(
	ctx context.Context,
	owner string,
	project ActionProject,
	event DecisionInboxEvent,
	answer string,
) bool {
	// 由 relay 自己兑现的答复不需要任何人在场。
	//
	// 「结束这个行动」的消费者就是下面的 applyActionDecisionOutcome——它把项目置为已取消、
	// 把名额还回去。把它拿去问领队会话在不在，是问错了对象：用户要的是**停下来**，
	// 系统却因为「领队会话已经结束」拒收，让他去重新发起这个行动。他要结束，系统让他重开。
	if actionDecisionAnswerEndsAction(answer) {
		return true
	}
	// 无人值守执行体那次求助，答复要顺着它来的那条路回去。
	//
	// 它是一次性调用，没有会话，下面那条 SessionPrompt 的路对它无效（order.SessionID 为空
	// 就直接 return 了）。它此刻正阻塞在 request_review 上等这一句——
	// 不把答案送回去，用户答了等于没答，执行体照样等到超时。
	if reqID := strings.TrimSpace(event.Payload.ReviewReqID); reqID != "" {
		return a.deliverReviewAnswerFromAction(owner, reqID, answer)
	}
	// 工单级的提问是**执行智能体**问的，不是领队。
	//
	// 它那把 TUI 还在跑时，答复要递到它自己的会话里去——那是提问的人。它已经结束时不算失败：
	// 答复落在收件箱里，领队下一次评估照样读得到（renderHarnessDecisions 不区分提问归属）。
	// 这里回 false 会让用户对着一条「答不掉的问题」反复被拒，而那恰恰是本版要消灭的死路。
	if event.WorkOrderID != "" {
		a.deliverWorkOrderDecisionAnswer(ctx, owner, event, answer)
		return true
	}
	// 判据不能是「OrchestratorSessionID 空不空」。
	//
	// 委托任务把它的决策路由标识也放在这个字段上（delegateTaskDecisionSessionID，`ds_` 前缀），
	// 于是委派建出来的行动都被当成「挂着一把真 PTY 领队的存量行动」，去会话表里查一个从来
	// 不存在的会话，查不到就判定「答复没送到」——用户答几次被拒几次。
	//
	// 同一个坑 harness 上已经踩过一次并留下了 actionRunsOnLegacyLeadSession（见那里的注释）。
	// 这里当时漏用了它。判据只有一个，不要有第二份。
	if !actionRunsOnLegacyLeadSession(project) {
		// headless 领队：答复留在收件箱里即可，下一次评估自然读得到。
		return true
	}
	if project.OrchestratorSnapshot.MachineID == "" {
		return false
	}
	if session, live := a.sessions.Get(project.OrchestratorSessionID); !live || !session.Running {
		return false
	}
	text := "关于你提出的「" + textx.TruncForAudit(event.Payload.Question) + "」，我的答复是：" +
		answer + "。请据此继续未完成的任务。"
	return a.sendInternalSessionMessage(ctx, owner, project.OrchestratorSessionID, project.OrchestratorSnapshot.MachineID,
		"decision:"+project.ID+":"+event.ID, text)

}

// deliverWorkOrderDecisionAnswer 把答复递给提问的那个执行智能体。尽力而为：
// 它的会话已经不在、或那台机器离线，都不算失败（见调用处的说明）。
func (a *App) deliverWorkOrderDecisionAnswer(
	ctx context.Context,
	owner string,
	event DecisionInboxEvent,
	answer string,
) {
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, event.WorkOrderID)
	if err != nil || !found || order.Owner != owner || order.SessionID == "" {
		return
	}
	// 🔴 必须比对**是哪一次执行**在问。工单重试会换一次尝试、换一把新会话，而那句
	// 「关于你提出的…我的答复是…」对新会话是一句凭空冒出来的指令——它没问过这个问题，
	// 却会照着做。对不上就不注入：答复留在收件箱里，领队下一轮照样读得到。
	if event.Attempt != order.Attempt || order.State != WorkOrderRunning {
		return
	}
	if session, live := a.sessions.Get(order.SessionID); !live || !session.Running {
		return
	}
	text := "关于你提出的「" + textx.TruncForAudit(event.Payload.Question) + "」，我的答复是：" +
		answer + "。请据此继续未完成的任务。"
	a.sendInternalSessionMessage(ctx, owner, order.SessionID, order.TargetMachine,
		"decision:"+order.ID+":"+event.ID, text)

}

// ── 有后果的答复 ────────────────────────────────────────────────────────────
//
// 🔴 「你想怎么办」给出的每一个选项都必须有服务端的消费者。
//
// 领队连着叫不动之后我们问用户「再试一次 / 结束这个行动」——如果答复只是被记进收件箱、
// 没有任何分支解析它，那么：答「再试一次」不会重置失败计数，harness 下一轮照样直接跳过；
// 答「结束这个行动」什么都不会发生。用户看到的是一个永远「进行中」却什么都不做的行动，
// 而顶部还写着「领队正在推进」。给了选项却不兑现，比不给选项更糟。

// actionDecisionAnswerEndsAction 判断用户的答复是不是「结束这个行动」。
//
// 按选项原文匹配（两种语言各一份）。匹配不上就当成「继续」——
// 宁可少停一次，也不能把用户没要求的终止做出来。
func actionDecisionAnswerEndsAction(answer string) bool {
	switch strings.TrimSpace(answer) {
	// 码优先（云鸢自己发的问给码，界面回码）。
	// 两句原文继续认，存量问话与领队自己写的选项还在用它们。
	case actionWaitOptionEnd, "结束这个行动", "结束这个会话", "End this action", "End this session":
		return true
	default:
		return false
	}
}

// actionDecisionAnswerAsksRetry 判断用户是不是明说了「我调整过了，现在再试一次」。
//
// 它和「继续等待」的差别不在要不要叫醒 harness——两者都会叫醒——
// 而在**要不要让这一轮等待重新开始**。等待提醒的幂等键锚在 ResourceWaitSince 上，
// 「同一轮等待只问一次」；不把它清掉，重试失败后界面上一个字都不会变，
// 用户看到的就是「我答了，什么也没发生」（2026-08-27 实拍）。
// 清掉之后，下一次仍然派不出去会重新问一次——那才是「试过了，还是不行」的如实反馈。
func actionDecisionAnswerAsksRetry(answer string) bool {
	switch strings.TrimSpace(answer) {
	case actionWaitOptionRetryNow, "提高并发上限后再试", "Retry after raising the limit":
		return true
	default:
		return false
	}
}

// actionDecisionAnswerAsksRearrange 判断用户是不是选了「换个做法」。
//
// 这个选项**此前没有服务端消费者**。
//
// 它只在「等下去也没用」那种阻塞里给出（actionWaitQuestionBlocked），意思正是
// 「这条路走不通，重新拆一次」。而 applyActionDecisionOutcome 落到最后只是 kickActionHarness——
// 推进会原样再撞一次同一堵墙，然后因为提醒的幂等键还锚在同一轮等待上而**连问都不再问一次**。
// 2026-08-28 生产实拍：用户唯一能让这场行动重新动起来的办法，是自己去计划卡片下面找到
// 「换个方式办 → 重新拆一次」。给了选项却不兑现，比不给选项更糟。
// actionDecisionAnswerAsksRetryFailed 是「重试那一步」：把没做成的步骤重新排上。
func actionDecisionAnswerAsksRetryFailed(answer string) bool {
	return strings.TrimSpace(answer) == actionWaitOptionRetryFailed
}

func actionDecisionAnswerAsksRearrange(answer string) bool {
	return strings.TrimSpace(answer) == actionWaitOptionRearrange
}

// actionDecisionAnswersScopeApproval 报告这条被答复的是不是那条**关键变更授权请求**，
// 并把用户的表态翻成 approved / rejected。
//
// 「你想怎么办」给出的每一个选项都必须有服务端的消费者——这条尤其如此：
// 一个点了「我批准」却什么都不会发生的按钮，比没有这个按钮更糟。
func actionDecisionAnswersScopeApproval(
	event DecisionInboxEvent,
	answer string,
) (decision string, ok bool) {
	if event.Payload.QuestionCode != actionApproveQuestionCritical {
		return "", false
	}
	switch strings.TrimSpace(answer) {
	case actionApproveOptionGrant:
		return ActionScopeGrantApproved, true
	case actionApproveOptionDeny:
		return ActionScopeGrantRejected, true
	default:
		// 认不出就当没表过态：宁可再问一次，也不能把一个含糊的答复读成「他同意了」。
		return "", false
	}
}

// applyActionDecisionOutcome 把答复变成真实后果。返回可能已被改写的项目。
func (a *App) applyActionDecisionOutcome(
	ctx context.Context,
	owner string,
	project ActionProject,
	event DecisionInboxEvent,
	answer string,
) ActionProject {
	if event.WorkOrderID != "" {
		// 工单级的问话没有「结束整场行动」这类行动级后果——那些选项是执行智能体自己写的，
		// 语义只对它那一步成立。
		//
		// 这里**不叫醒 harness**：此刻项目还停在「等人拍板」，推一步只会立刻早退，
		// 还会占住那把去重锁，把随后 reconcile 里真正有效的那次叫醒吃掉。
		// 状态翻回在跑之后由 reconcileActionProjectWaitingDecision 叫醒。
		return project
	}
	if actionDecisionAnswerEndsAction(answer) {
		if !actionProjectTerminal(project.State) {
			project.State = ActionProjectCancelled
			project.UpdatedAt = time.Now().UTC()
			updated, err := a.actionRuntime.UpdateProject(ctx, project)
			if err != nil {
				a.log.Warn("relay: 用户选择结束行动，落库失败")
				return project
			}
			project = updated
			// 结束就要把占着的名额还回去，否则别的行动照样起不来。
			a.releaseActionSlotReservation(ctx, owner, project.ID)
			// 在途的工单与领队调用一并收口：留着它们，界面会继续显示
			// 「领队正在安排下一步」，而那个进程早就不在了。
			a.retireOpenWorkOrdersOfSettledProject(ctx, owner, project.ID)
		}
		return project
	}
	// 这一轮等待的起点必须清掉，而且**三个选项都要清**。
	//
	// 提醒的幂等键锚在 ResourceWaitSince 上（「同一轮等待只问一次」）。答过之后不清，
	// 下一次仍然派不出去时 RequestDecision 会命中同一把键、created=false，于是
	// askAboutActionResourceWait 直接返回——问不出来，状态也就再也翻不到「等你拍板」。
	// 用户看到的是「我答了，什么也没发生」，而且此后一次都不会再被叫。
	// 上一版只在「立即重试」那一条上清，另外两条留着同一颗地雷。
	if !project.ResourceWaitSince.IsZero() &&
		(actionDecisionAnswersWaitQuestion(event) || actionDecisionAnswerAsksRetry(answer)) {
		project.ResourceWaitSince = time.Time{}
		project.UpdatedAt = time.Now().UTC()
		if updated, err := a.actionRuntime.UpdateProject(ctx, project); err == nil {
			project = updated
		} else {
			a.log.Warn("relay: 答复等待提问后重置等待起点失败")
		}
	}
	// 关键变更的表态要先落成持久事实，再让推进继续。
	//
	// 顺序不能反：先 kick 再落库的话，推进那一轮读到的还是「没问过」，
	// 于是它会再问一次同一件事——用户刚点完批准，界面上又冒出同一条请求。
	if decision, isApproval := actionDecisionAnswersScopeApproval(event, answer); isApproval {
		nodeID := strings.TrimSpace(event.Payload.QuestionParams["nodeId"])
		scopes := splitActionScopeParam(event.Payload.QuestionParams["scopes"])
		if nodeID != "" && len(scopes) > 0 {
			a.recordCriticalChangeDecision(ctx, owner, project, nodeID, scopes, decision)
		} else {
			// 参数不全就落不了库，那这次表态等于没发生——必须留下痕迹，
			// 否则用户点了批准、行动却一动不动，而每一层日志都干干净净。
			a.log.Warn("relay: 关键变更表态缺少定位参数，未能落库",
				zap.String("project", project.ID), zap.String("node", nodeID))
		}
		// 拒绝也要让推进走一轮：那一步要被判死，并把「用户说了不」交给下一轮领队。

		return project
	}
	if actionDecisionAnswerAsksRetryFailed(answer) {
		// 用户要的是「那一步再来一次」：重排失败的工单，让派发接着走。
		// 一步都排不上（重试次数用尽、或那一步已被换掉）时不能停在原地再问一遍，交给领队换个方式。
		if a.retryFailedPlanSteps(ctx, owner, project) == 0 {
			a.kickActionReplan(owner, project)
			return project
		}

		return project
	}
	if actionDecisionAnswerAsksRearrange(answer) {
		// 「换个做法」= 重新拆一次。走的是「换个方式办 → 重新拆一次」同一条路，
		// 不新造第二套语义；它自己会在放开单飞门之后再推一步，这里因此不再 kick。
		a.kickActionReplan(owner, project)
		return project
	}
	// 「再试一次」「继续等待可用名额」这类：答复本身就是让它接着走。
	// 领队那边的失败计数按「答复之后重新起算」放行——见 leadBatchAttempts。

	return project
}

// actionDecisionAnswersWaitQuestion 报告这条被答复的提问是不是**云鸢自己发的等待提问**。
//
// 只认云鸢自己发的那几个码：领队与执行体自己写的问话不锚在等待轮次上，
// 清掉它们的起点没有意义。
func actionDecisionAnswersWaitQuestion(event DecisionInboxEvent) bool {
	switch event.Payload.QuestionCode {
	case actionWaitQuestionResource, actionWaitQuestionBlocked, actionWaitQuestionBlockedStep:
		return true
	// 关键变更的授权请求**也锚在这一轮等待上**：发它之前那一句
	// recordActionResourceWaitQuietly 已经把行动置成 needs_human 的等待。
	//
	// 漏掉它的后果有两层，第二层更贵：
	//   ① 用户点了「我批准」、那一步真的跑起来了，而界面还挂着「等你处理」——
	//      前端 projectWaitingOnHuman 的判据正是「等待痕迹还在 = 这一轮阻塞仍然成立」，
	//      它的注释白纸黑字写着「不会把一个早已解决的旧阻塞一直显示成等你处理」。
	//   ② 这场行动**后面再也问不出来**：下一次真撞上等名额时，幂等键还锚在那个没被
	//      清掉的起点上，RequestDecision 命中同一把键、created=false，
	//      askAboutActionResourceWait 直接返回。那正是 /
	//      花两版才填掉的地雷。
	case actionApproveQuestionCritical:
		return true
	default:
		return false
	}
}

// splitActionScopeParam 把问话参数里的动作面码列表拆回一组。
//
// 🔴 它读的是**云鸢自己写进 params 的那一串**（askForCriticalChangeApproval），
// 不是用户输入，所以不必防注入；但仍要过一遍词表规范化——存量事件、被改过的载荷、
// 以后新增的码，都不该让一个认不出的串变成一把授权。
func splitActionScopeParam(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return wire.NormalizeActionScopes(strings.Split(raw, ","))
}
