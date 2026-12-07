package relay

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// 用户中途对一场行动说一句话。
//
// 🔴 此前用户只有「被问到时」才有一个说话的口子，而那个输入框还长在提问卡里。想中途说
// 「先别动那个仓库」「第 3 步不用做了」，页面上没有任何地方可说——只能暂停、取消、重开一场。
//
// 又把「在跑时不收话」这条规矩推翻了：那是把一个实现约束原样翻译成了用户动作。
// 现在照收，默认排队——本轮结束时连同这一轮的进展一起交给领队。
//
// 四条纪律都在服务端：
//
//  1. **这句话怎么处理由状态判，不由前端的按钮长什么样**。前端按状态换按钮位置只是同一条
//     规则的表达；判据在这里，否则多开一个标签页就绕过去了。
//  2. **不新造第二条投递通道**。等回复时这句话就是那条提问的答复，走 postActionDecisionAnswer
//     同一条路；其余情形落成一条收件箱事件，领队下一次评估与当时的进展一起读。
//  3. **插话不打断任何正在干活的智能体**。它不触发取消、不改工单状态，只进事件流等人来读。
//     即便用户选了「立即发送，打断本轮」，作废的也只是领队那一轮评估——已经派出去的
//     执行体手上那一步照跑完。
//  4. **打断允许失败，并且如实说**。领队那一轮可能刚好已经返回，这时候作废已经晚了：
//     降级为排队，如实回「这一轮已经结束了，你的话排在下一轮」，不假装打断成功。

type actionMessageRequest struct {
	Text string `json:"text"`
	// InterruptCallID 非空 = 「立即发送，打断本轮」：它是用户在界面上看到的那一次在跑的
	// 领队调用的标识。由服务端裁决打不打得断，见 interruptActionLeadRound。
	//
	// 🔴 必须带标识，不能只说「打断当前那一轮」：按下的那一刻可能已经换了一轮，
	// 无标识的打断会砍掉一个用户根本没看见过的调用。
	InterruptCallID string `json:"interruptCallId,omitempty"`
}

// 稳定拒绝码。界面把它们翻成人话，所以取值一旦发布就不再改：文案可以改，码不能改。
const (
	// actionMessagePauseFirstCode **已退役**。
	//
	// 🔴 它是已发布的契约码，所以不删定义、也不拿它去表达别的意思——只是从此不再返回。
	// 在跑时说话现在是排队，不再需要「先暂停」这个动作，这个码没有了对应的现实。
	actionMessagePauseFirstCode = "action_running_pause_first"
	actionMessageFinishedCode   = "action_finished"
	actionMessageNoLeadCode     = "action_no_lead"
	// actionMessageDeliveredCode：这句话已经交给领队了，撤不回来——它已经在读了。
	actionMessageDeliveredCode = "message_already_delivered"
)

// actionUserMessageWithdrawnBy 记在被用户撤回的插话上。
//
// 🔴 撤回是**逻辑删**，绝不能真把那一行抹掉。评估的去重锚取的是「这场行动全部插话（含已读）
// 的最大 seq」（见 latestActionUserMessageSeq）——真删会让锚变小，撞上一个已经评估成功过的
// 旧锚，于是下一轮**本该发生的评估被判成「已经评估过」**，行动从此不再动，而每一层看起来
// 都正常。标一个只有撤回才会出现的读取者，锚原地不动，界面据它把这句话从流里去掉。
const actionUserMessageWithdrawnBy = "user-withdrawn"

func (a *App) postActionProjectMessage(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionMessageRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	text := strings.TrimSpace(req.Text)
	if !validActionText(text, maxActionUserMessageRunes, true) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_message"})
		return
	}
	if !actionProjectHasMessageLead(project) {
		writeActionAPIError(c, errActionRuntimeNoLead)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	switch actionUserMessageDispositionOf(project.State) {
	case actionUserMessageAnswer:
		a.answerOldestActionDecisionWith(c, ctx, actor, project, text)
	case actionUserMessageQueue:
		// 在跑 / 等名额：排队。带了调用标识就先记下这句话，再去裁决打不打得断——
		// 顺序反了会有一个窗口：这一轮被停掉、新一轮起来了，而这句话还没落库。
		a.recordActionUserMessage(c, ctx, actor, project, text, strings.TrimSpace(req.InterruptCallID))
	case actionUserMessageHold:
		a.recordActionUserMessage(c, ctx, actor, project, text, "")
	default:
		// 结束了就是结束了。收下一句没人会读的话，比拒收更糟。
		c.JSON(http.StatusConflict, gin.H{"error": actionMessageFinishedCode})
	}
}

// answerOldestActionDecisionWith 把这句话当作**最早那条还没答的提问**的答复。
//
// 为什么是最早那条：提问是按顺序问出来的，用户在页面上看到的第一条待答复也是它。
// 要答别的那条，点它自己那条消息上的选项——那条路带着 seq，指向明确。
func (a *App) answerOldestActionDecisionWith(
	c *gin.Context,
	ctx context.Context,
	actor string,
	project ActionProject,
	text string,
) {
	// 🔴 这句话可能与卡上的答复撞车（汇流 DC-1 复审 S1）：卡那一路先占住了最早那条，这里就没占到。
	// 没占到不是把话退回去的理由——重新看一眼：还有别的在等就答那条，没有就按普通留言记下。
	// 每一轮都至少让一条提问离开「在等」，所以几轮之内必然收敛；上限只是防一个坏掉的仓储无限转。
	for attempt := 0; attempt < 4; attempt++ {
		pending, err := a.actionRuntime.ListDecisionInboxByType(
			ctx, actor, project.ID, InboxDecisionRequested, false, 1,
		)
		if err != nil {
			a.respondActionRuntimeUnavailable(c, err)
			return
		}
		if len(pending) == 0 {
			break
		}
		settlement, settleErr := a.settleActionDecisionAnswer(ctx, actor, project, pending[0], text)
		if !errors.Is(settleErr, errActionDecisionNotPending) {
			writeActionDecisionSettlement(c, settlement, settleErr)
			return
		}
		if current, found, getErr := a.actionRuntime.GetProject(ctx, actor, project.ID); getErr == nil && found {
			project = current
		}
	}
	// 状态说在等人，收件箱里却没有在等的提问：这正是 reconcile 要修的那种漂移
	// （也包括上面那种撞车：最后一条刚被卡那一路答走）。就地重算一次，然后按重算之后的状态
	// 收下这句话——**话一个字都不该因为一次内部状态漂移而丢掉**。重算后若已进终态，如实回「已经结束了」。
	project = a.reconcileActionProjectWaitingDecision(ctx, actor, project)
	if actionUserMessageDispositionOf(project.State) == actionUserMessageReject {
		c.JSON(http.StatusConflict, gin.H{
			"error": actionMessageFinishedCode, "project": project,
		})
		return
	}
	a.recordActionUserMessage(c, ctx, actor, project, text, "")
}

// recordActionUserMessage 把这句话记下来，等领队下一次评估时读。
func (a *App) recordActionUserMessage(
	c *gin.Context,
	ctx context.Context,
	actor string,
	project ActionProject,
	text string,
	interruptCallID string,
) {
	event, err := a.appendActionUserMessage(ctx, actor, project, text)
	if err != nil {
		writeActionUserMessageError(c, err)
		return
	}
	a.writeActionUserMessageAccepted(c, actor, project, event, interruptCallID)
}

// appendActionUserMessage 只做落库这一件事，不碰 HTTP：改写要在落库成功之后才去撤旧话，
// 那条路径没法把「写回执」和「落库」绑在一起（见 postActionProjectMessageEdit）。
func (a *App) appendActionUserMessage(
	ctx context.Context,
	actor string,
	project ActionProject,
	text string,
) (DecisionInboxEvent, error) {
	event, created, err := a.actionRuntime.AppendUserMessage(ctx, ActionUserMessage{
		Owner: actor, ProjectID: project.ID, Text: text, Now: time.Now().UTC(),
	})
	if err != nil {
		return DecisionInboxEvent{}, err
	}
	if created {
		// 界面据这条推送把这句话接到流末尾，不必等下一轮兜底刷新。
		a.notifyActionInbox(event)
	}
	return event, nil
}

func writeActionUserMessageError(c *gin.Context, err error) {
	if errors.Is(err, errActionRuntimeInvalid) {
		// 状态在这一瞬间进了终态（别的标签页把它停了）：如实说，不静默吞掉这句话。
		c.JSON(http.StatusConflict, gin.H{"error": actionMessageFinishedCode})
		return
	}
	writeActionAPIError(c, err)
}

// writeActionUserMessageAccepted 回执这句话被怎么处理了。
//
// queued 说明它是「排在本轮之后」（在跑 / 等名额）还是「收下待领」（暂停 / 还没开工）：
// 两者在存储上是同一条通道，差别只在界面怎么说这件事。它由**项目状态现算**，不由调用方
// 传进来——同一个事实由两处各说一遍，迟早会有一处说错。
func (a *App) writeActionUserMessageAccepted(
	c *gin.Context,
	actor string,
	project ActionProject,
	event DecisionInboxEvent,
	interruptCallID string,
) {
	body := gin.H{
		"project": project, "event": event, "answered": false, "deliveredToLead": false,
		"queued": actionUserMessageDispositionOf(project.State) == actionUserMessageQueue,
	}
	if interruptCallID != "" {
		body["interrupt"] = a.interruptActionLeadRound(actor, project, interruptCallID)
	}
	c.JSON(http.StatusOK, body)
}

// interruptActionLeadRound 裁决一次「立即发送，打断本轮」。
//
// 🔴 裁决点是原子的：stopProjectLeadCall 与结果回投（deliver）在同一把锁下抢同一个登记项，
// 谁先删掉谁就赢。所以不需要为「刚好同时」设计什么补偿。
//
// 🔴 裁决范围是**这场行动的领队那一轮**，不是「这个账号名下这个标识」：这个端点上的
// 「本轮」指的就是用户此刻看着的这场行动的那一轮评估。别的行动的领队调用、以及这场行动
// 派出去的执行体，都不在它的权限之内——打断它们既不是用户的意思，还会让工单被判失败。
//
// 裁决值直接就是回给界面的那三个词（见 headlessStopOutcome）：中间不再有一张翻译表——
// 同一组三态写两遍，迟早会有一遍漏掉一支。
func (a *App) interruptActionLeadRound(
	actor string,
	project ActionProject,
	callID string,
) headlessStopOutcome {
	if a.headlessLeadReqs == nil {
		return headlessStopNotFound
	}
	machineID, outcome := a.headlessLeadReqs.stopProjectLeadCall(actor, project.ID, callID)
	if outcome == headlessStopAborted {
		a.reapStoppedHeadlessCall(actor, callID, machineID)
	}
	return outcome
}

// postActionProjectMessageWithdraw 撤回一条还没交给领队的插话。
//
// 「发出去之前都能反悔」：排队中的那句显示在输入框上方，可改可撤；已经交给领队的不能撤——
// 那时它已经在读了，说「撤回成功」就是骗人。
func (a *App) postActionProjectMessageWithdraw(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	seq, ok := parseActionMessageSeq(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	outcome, err := a.withdrawActionUserMessage(ctx, actor, project.ID, seq)
	if !respondUnlessWithdrawn(c, outcome, err) {
		return
	}
	// 撤回也是「这个行动动了」：别的标签页要跟着把那一行去掉。
	a.pushActionProgress(ctx, actor, project)
	c.JSON(http.StatusOK, gin.H{"project": project, "seq": seq, "withdrawn": true})
}

// respondUnlessWithdrawn 是撤回结局到 HTTP 的**唯一**一处映射：撤不动时它已经把回执写好了，
// 返回 false 让调用方就此打住；返回 true 表示这条插话确实还在自己手上，可以往下走。
//
// 🔴 撤回与改写是同一件事的两种收尾，两处各写一遍这张映射，迟早会有一处把「已经交给领队」
// 说成 404——那对用户是完全不同的两句话（一句是「没有这条」，一句是「它已经在读了」）。
func respondUnlessWithdrawn(
	c *gin.Context,
	outcome actionUserMessageWithdrawOutcome,
	err error,
) bool {
	switch {
	case err != nil:
		writeActionAPIError(c, err)
	case outcome == actionUserMessageWithdrawNotFound:
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
	case outcome == actionUserMessageWithdrawDelivered:
		c.JSON(http.StatusConflict, gin.H{"error": actionMessageDeliveredCode})
	default:
		return true
	}
	return false
}

// postActionProjectMessageEdit 改写一条还没交给领队的插话。
//
// 实现是「撤回 + 重发」而不是就地改字：新的那句要拿一个更大的 seq，评估去重锚才会跟着变大，
// 下一轮才会真的重新读它。就地改字会留下一个「话变了、锚没变」的行动——它再也等不到下一轮。
//
// 🔴 两步的顺序是**先落新话、再撤旧话**，不能反过来。
//
// 先撤后落时，落新那一步一旦没成（状态在这一瞬间进了终态、仓储瞬时不可用、请求超时），
// 用户那句话就两头不着：旧的已经作废、新的没进来，而界面上它只是凭空消失了——用户看到的是
// 「我改了一下，话没了」。反过来则最坏留下一条重复的话：重复看得见，也还能再撤一次；
// 丢掉的那句谁也找不回来。撤旧话之前先点查一次「它现在还撤不撤得动」，
// 于是「seq 根本不存在」「已经交给领队了」这两种情况仍然在落新话之前就如实回掉。
func (a *App) postActionProjectMessageEdit(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	seq, ok := parseActionMessageSeq(c)
	if !ok {
		return
	}
	var req actionMessageRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	text := strings.TrimSpace(req.Text)
	if !validActionText(text, maxActionUserMessageRunes, true) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_message"})
		return
	}
	if !actionProjectHasMessageLead(project) {
		writeActionAPIError(c, errActionRuntimeNoLead)
		return
	}
	if actionUserMessageDispositionOf(project.State) == actionUserMessageReject {
		c.JSON(http.StatusConflict, gin.H{"error": actionMessageFinishedCode})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	outcome, err := a.inspectActionUserMessageWithdraw(ctx, actor, project.ID, seq)
	if !respondUnlessWithdrawn(c, outcome, err) {
		return
	}
	event, err := a.appendActionUserMessage(ctx, actor, project, text)
	if err != nil {
		// 新话没落成：旧话原封不动留在队列里，用户看到的是「这次改写没成功」，
		// 而不是「话没了」。
		writeActionUserMessageError(c, err)
		return
	}
	// 新话已经在库里了，撤旧话失败最坏只是留下一条重复的——不回滚新话。
	if _, withdrawErr := a.withdrawActionUserMessage(ctx, actor, project.ID, seq); withdrawErr != nil {
		a.log.Warn("relay: 改写插话时撤回原文失败，原文与改写后的话会同时排队")
	}
	a.writeActionUserMessageAccepted(c, actor, project, event, "")
}

// inspectActionUserMessageWithdraw 只看「这条插话现在还撤不撤得动」，一个字都不写。
//
// 改写要在落新话之前就把「没有这么一条」「已经交给领队了」回掉，而那时还不能真的去撤——
// 撤了之后落新话再失败，用户那句话就没了。
//
// 🔴 点查，不是「拉一千条再线性找」：一次撤回的代价不该与这场行动说过多少话成正比，
// 而那个一千条的窗口本身就是上界——超出去之后，早先那些话再也撤不掉。
// 类型也在这里核对：收件箱里还住着提问与报告，撤回不该能拿一条提问的 seq 去把它「撤」掉。
func (a *App) inspectActionUserMessageWithdraw(
	ctx context.Context,
	owner, projectID string,
	seq uint64,
) (actionUserMessageWithdrawOutcome, error) {
	event, found, err := a.actionRuntime.GetDecisionInboxEvent(ctx, owner, projectID, seq)
	if err != nil {
		return actionUserMessageWithdrawNotFound, err
	}
	if !found || event.Type != InboxUserMessage {
		return actionUserMessageWithdrawNotFound, nil
	}
	if event.AckedAt != nil {
		return actionUserMessageWithdrawDelivered, nil
	}
	return actionUserMessageWithdrawOK, nil
}

func parseActionMessageSeq(c *gin.Context) (uint64, bool) {
	seq, err := strconv.ParseUint(strings.TrimSpace(c.Param("seq")), 10, 64)
	if err != nil || seq == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_seq"})
		return 0, false
	}
	return seq, true
}

// actionUserMessageWithdrawOutcome 是一次撤回的结果。
type actionUserMessageWithdrawOutcome int

const (
	// actionUserMessageWithdrawNotFound：这场行动名下没有这么一条插话。
	actionUserMessageWithdrawNotFound actionUserMessageWithdrawOutcome = iota
	// actionUserMessageWithdrawDelivered：已经交给领队（或已经撤过）了，撤不回来。
	actionUserMessageWithdrawDelivered
	// actionUserMessageWithdrawOK：撤回成功，它不会被带进任何一次评估。
	actionUserMessageWithdrawOK
)

// withdrawActionUserMessage 撤回一条尚未被领队读走的插话。
//
// 🔴 与领队的竞争由 AckDecisionInbox 那条 `acked_at IS NULL` 的更新裁决：领队正在读的那一批
// 已经先一步 Ack 过，我们的更新影响 0 行，于是如实回「已经交出去了」。不靠先查后写的乐观假设。
func (a *App) withdrawActionUserMessage(
	ctx context.Context,
	owner, projectID string,
	seq uint64,
) (actionUserMessageWithdrawOutcome, error) {
	outcome, err := a.inspectActionUserMessageWithdraw(ctx, owner, projectID, seq)
	if err != nil || outcome != actionUserMessageWithdrawOK {
		return outcome, err
	}
	acked, err := a.actionRuntime.AckDecisionInbox(
		ctx, owner, projectID, actionUserMessageWithdrawnBy,
		[]uint64{seq}, "", time.Now().UTC(),
	)
	if err != nil {
		return actionUserMessageWithdrawNotFound, err
	}
	if acked == 0 {
		return actionUserMessageWithdrawDelivered, nil
	}
	return actionUserMessageWithdrawOK, nil
}

// actionUserMessageWithdrawn 报告这条事件是不是一条被撤回的插话。
//
// 撤回的那一行仍留在收件箱里（去重锚要它），但它对用户来说没有发生过：读接口不给、
// 领队的提示词不带（那一条走「未读」筛选，已经天然排除）。
func actionUserMessageWithdrawn(event DecisionInboxEvent) bool {
	return event.Type == InboxUserMessage &&
		event.AckedBySessionID == actionUserMessageWithdrawnBy
}
