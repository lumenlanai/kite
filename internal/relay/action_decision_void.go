package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
)

// 执行体放弃等待的提问随即作废（2026-09-06 实际运行验证 J4）。
//
// 🔴 提问的超时此前只在执行体那一端计时（daemon 侧 wire.ReviewRequest 的 timeout）。执行体等满
// 60 秒、按保守路径继续并交回了报告，而 relay / 收件箱不知道它已经不等了：卡片仍写「在等你回复」、
// 行动仍 waiting_decision、红点仍亮；reconcileActionProjectWaitingDecision 只把「所属工单已进终态」
// 的提问判为失效，交回等验收的工单不算终态——能让它进终态的领队评估又被这条提问挡着。
// 整场行动死锁在一个没人等的问题上。
//
// 现在有三条出路，任何一条成立都作废这条提问：
//   1. daemon 超时撤销（review.cancel reason=timeout）→ 当场作废；
//   2. 提问自带截止时刻（ExpiresAt，按执行体声明的 timeout 由 relay 同源记下）→ 过期作废；
//   3. 所属工单已交回（reported）或进终态 → 提问的人已经走了。
// 作废在载荷上打 Superseded + reason=worker_gave_up，界面据此说「执行体没等到答复，已按保守路径继续」。

const (
	// actionDecisionReasonWorkerGaveUp 记在作废载荷的 reason 上：执行体没等到答复，自己往下走了。
	actionDecisionReasonWorkerGaveUp = "worker_gave_up"
	// actionDecisionReasonActionEnded 记在作废载荷的 reason 上：这场行动已经结束，问题没人等了（汇流 DC-1）。
	actionDecisionReasonActionEnded = "action_ended"
	// actionDecisionExpiryGrace 是截止时刻之后再等的余量：daemon 的超时撤销帧通常先到，
	// 到不了（daemon 掉线）时 relay 自己按时钟作废。
	actionDecisionExpiryGrace = 15 * time.Second
)

// voidWorkerReviewQuestion 在执行体撤销求助时作废对应的收件箱提问。
func (a *App) voidWorkerReviewQuestion(reqID, sessionID, reason string) {
	if a.actionRuntime == nil || strings.TrimSpace(reqID) == "" {
		return
	}
	call, found := a.headlessLeadReqs.lookup(sessionID)
	if !found || call.Owner == "" || call.ProjectID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pending, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, call.Owner, call.ProjectID, InboxDecisionRequested, false, 1000,
	)
	if err != nil {
		return
	}
	seqs := make([]uint64, 0, 1)
	ids := make([]string, 0, 1)
	for _, event := range pending {
		if event.Payload.ReviewReqID == reqID {
			seqs = append(seqs, event.Seq)
			ids = append(ids, event.ID)
		}
	}
	if len(seqs) == 0 {
		return
	}
	a.log.Info("relay: 执行体放弃等待求助，作废收件箱里那条提问",
		zap.String("project", call.ProjectID), zap.String("reqId", reqID), zap.String("reason", reason))
	a.voidActionDecisionEvents(ctx, call.Owner, call.ProjectID, seqs, ids, actionDecisionReasonWorkerGaveUp)
}

// voidActionDecisionEvents 作废几条提问并把后果一路推到底：红点、通知、行动状态、下一步推进。
func (a *App) voidActionDecisionEvents(
	ctx context.Context,
	owner, projectID string,
	seqs []uint64,
	eventIDs []string,
	reason string,
) {
	if len(seqs) == 0 {
		return
	}
	for start := 0; start < len(seqs); start += maxInboxAckBatch {
		end := start + maxInboxAckBatch
		if end > len(seqs) {
			end = len(seqs)
		}
		if _, err := a.actionRuntime.VoidDecisionInboxEvents(
			ctx, owner, projectID, seqs[start:end], reason, time.Now().UTC(),
		); err != nil {
			a.log.Warn("relay: 作废提问失败", zap.String("project", projectID), zap.Error(err))
			return
		}
	}
	for _, id := range eventIDs {
		a.settleDecisionNotification(ctx, owner, id)
	}
	project, found, err := a.actionRuntime.GetProject(ctx, owner, projectID)
	if err != nil || !found {
		return
	}
	a.pushActionAttention(ctx, owner)
	project = a.reconcileActionProjectWaitingDecision(ctx, owner, project)
	a.pushActionProgress(ctx, owner, project)

}

// workerQuestionAbandoned 回答「提这条问题的执行体还在等吗」。
//
// 只看执行体自己的提问（带 ReviewReqID）：领队 / 云鸢发的问没有执行体在另一端等。
func (a *App) workerQuestionAbandoned(
	ctx context.Context,
	owner string,
	event DecisionInboxEvent,
	now time.Time,
) bool {
	if event.WorkOrderID == "" || strings.TrimSpace(event.Payload.ReviewReqID) == "" {
		return false
	}
	if event.Payload.ExpiresAt != nil && now.After(event.Payload.ExpiresAt.Add(actionDecisionExpiryGrace)) {
		return true
	}
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, event.WorkOrderID)
	if err != nil || !found {
		return false
	}
	// 交回了报告 / 被打回 / 进了终态：提问的那次执行已经结束，没有人在另一端等答复。
	switch order.State {
	case WorkOrderReported, WorkOrderChangesRequested, WorkOrderAccepted, WorkOrderFailed, WorkOrderCancelled:
		return true
	}
	return order.Attempt != event.Attempt
}

// settleDecisionNotification 把「智能体在等你拍板」那条通知标已读。
//
// 通知按 (账号, dedupe_key) 去重，key 由事件标识算出（attentionDedupeKey）；答复或作废之后
// 那条通知说的「在等你」已经不成立，再让它挂在铃铛上只会让用户去点一个什么都没有的东西。
func (a *App) settleDecisionNotification(ctx context.Context, owner, eventID string) {
	if a.notifyStore == nil || !a.notifyEnabled() || strings.TrimSpace(eventID) == "" {
		return
	}
	key := attentionDedupeKey(notify.TypeActionDecisionRequested, eventID, "")
	changed, err := a.notifyStore.MarkReadByDedupe(ctx, owner, key)
	if err != nil {
		a.log.Warn("relay: 提问结清后标通知已读失败", zap.String("event", eventID), zap.Error(err))
		return
	}
	if changed {
		a.RefreshUnread(ctx, owner)
	}
}

// emitDecisionAttention 发「智能体在等你拍板」通知，并保证它不会比「提问已作废」晚落库后留成未读。
//
// 🔴 提问写进收件箱（RequestDecision）和通知落库是两步：中间那条缝里，提问可能已被作废 / 答复，
// 而那一路的 settleDecisionNotification 只会标「已经在库里」的通知。通知晚到一步，就永远停在铃铛上，
// 说着一件已经没人在等的事。所以在发的两侧各看一眼提问是否还开着：
//   - 发之前已结清 → 不发（也不推手机）；
//   - 发之后才结清 → 补标已读。先落库、后复查，保证两种先后都收得住：
//     复查时作废已提交 → 这里补标；作废在复查之后才提交 → 它自己的标已读发生在本次落库之后。
func (a *App) emitDecisionAttention(owner string, event DecisionInboxEvent, in attentionEmission) {
	a.decisionEmitStage("before-check", event)
	if a.decisionSettled(owner, event) {
		return
	}
	a.decisionEmitStage("before-emit", event)
	a.emitAttention(in)
	if a.decisionSettled(owner, event) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a.settleDecisionNotification(ctx, owner, event.ID)
	}
}

func (a *App) decisionEmitStage(stage string, event DecisionInboxEvent) {
	if a.decisionEmitHook != nil {
		a.decisionEmitHook(stage, event)
	}
}

// decisionSettled 回答「这条提问已经作废或答复了吗」。查不到、查失败都按没结清算——和修复前一样照发。
func (a *App) decisionSettled(owner string, event DecisionInboxEvent) bool {
	if a.actionRuntime == nil || event.Seq == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, found, err := a.actionRuntime.GetDecisionInboxEvent(ctx, owner, event.ProjectID, event.Seq)
	return err == nil && found && current.AckedAt != nil
}

// voidOpenQuestionsOfEndedProject 把已结束行动下还没结清的提问一并作废（汇流 DC-1）。
//
// 🔴 此前行动进终态时只收云鸢自己发的问（有 questionCode 的那几种，见 supersedeSelfAskedQuestions）；
// 领队与执行体自己写的问、领队叫不动时的那一问都留着 acked_at 为空——只是因为计数滤掉了终态行动，
// 才从红点里消失，铃铛里那条「在等你拍板」却一直未读，时间线上它也还写着在等你。
// 行动都结束了，这些问已经没有人在等：作废、说清原因（action_ended），通知一并收掉。
func (a *App) voidOpenQuestionsOfEndedProject(ctx context.Context, owner, projectID string) int {
	if a.actionRuntime == nil || strings.TrimSpace(owner) == "" || strings.TrimSpace(projectID) == "" {
		return 0
	}
	pending, err := a.actionRuntime.ListDecisionInboxByType(ctx, owner, projectID, InboxDecisionRequested, false, 1000)
	if err != nil {
		a.log.Warn("relay: 行动已结束，读它还开着的提问失败", zap.String("project", projectID), zap.Error(err))
		return 0
	}
	seqs := make([]uint64, 0, len(pending))
	ids := make([]string, 0, len(pending))
	for _, event := range pending {
		if event.Owner != owner || event.AckedAt != nil {
			continue
		}
		seqs = append(seqs, event.Seq)
		ids = append(ids, event.ID)
	}
	now := time.Now().UTC()
	voided := 0
	for start := 0; start < len(seqs); start += maxInboxAckBatch {
		end := min(start+maxInboxAckBatch, len(seqs))
		n, voidErr := a.actionRuntime.VoidDecisionInboxEvents(ctx, owner, projectID, seqs[start:end], actionDecisionReasonActionEnded, now)
		if voidErr != nil {
			a.log.Warn("relay: 行动已结束，作废它还开着的提问失败", zap.String("project", projectID), zap.Error(voidErr))
			break
		}
		voided += n
	}
	for _, id := range ids {
		a.settleDecisionNotification(ctx, owner, id)
	}
	if voided > 0 {
		a.pushActionAttention(ctx, owner)
	}
	return voided
}

// supersedeSelfAskedQuestions 作废这场行动里前提已经不成立的、云鸢自己发的问，并把对应的通知一并收掉。
//
// 🔴 SupersedeDecisionInbox 只动收件箱；此前它的两个调用方都不收通知（汇流 DC-1 盘点）：
// 问作废了，铃铛里那条「在等你拍板」还挂着未读，点进去什么都没有。
// 收哪几条以仓储在同一个事务里实际作废的为准，中途新来、也被一并作废的那条不会漏收。
func (a *App) supersedeSelfAskedQuestions(ctx context.Context, owner, projectID string) (int, error) {
	ids, err := a.actionRuntime.SupersedeDecisionInbox(ctx, owner, projectID, actionSelfAskedQuestionCodes(), time.Now().UTC())
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		a.settleDecisionNotification(ctx, owner, id)
	}
	return len(ids), nil
}

// onActionProjectEnteredTerminal 是行动转入终态时的唯一收口（汇流 DC-1 复审 S2，挂在仓储的 UpdateProject 上，
// 见 actionProjectTerminalHookSetter）：还开着的提问一律作废（action_ended），通知收掉，牌堆随之刷新。
// 不论这场行动是怎么结束的（用户结束、委托收尾、直连失败、领队起不来……）。
func (a *App) onActionProjectEnteredTerminal(owner, projectID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.voidOpenQuestionsOfEndedProject(ctx, owner, projectID)
}
