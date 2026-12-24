package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 代号行动交接主持时，待转达给前任主持的答复随行动保留。
//
// 此前待决项只记发问会话：主持换人以后，用户在网页上的答复会送回已经结束的会话，新主持永远收不到。
// 现在待决项带 task_id；答复到达时若发问会话已经不是此刻的主对话，就把答复交给此刻的主对话，并标明「这是对前任提问的答复」；
// 没人主持期间先不送（DeliveredVia 保持为空），新主对话起来以后补送。

// routeTaskDecision 判断一条已结束的待决项该不该走「跟着主持走」的路。handled=true 表示这里已经处理（送出或挂起），调用方不再按原路送。
func (a *App) routeTaskDecision(d AgentDecision) (handled bool) {
	if d.TaskID == "" || a.tasks == nil {
		return false
	}
	t, ok := a.taskOf(d.TaskID)
	if !ok || !t.hasCodename() || t.Owner != d.Owner || t.codenameState() == actionStateEnded {
		return false
	}
	// 别处发起的换权限申请，主持换人也不改投：答复不送进没发问的对话。
	if a.askedByMember(t, d) || isPermissionAskRef(d.ID) && d.AskerCredential != "" {
		return false
	}
	main, live := a.mainLive(t)
	if live && main.ID == d.SessionID {
		return false // 发问的就是此刻的主对话：原路送回
	}
	if !live {
		return true // 没人主持：挂着，等新主对话起来补送（redeliverTaskDecisions）
	}
	go a.forwardDecisionToMain(t, main, d)
	return true
}

// askedByMember：发问的会话此刻是这条行动的成员（任务对话）。它的答复原路送回，绝不改投——
// 第一次送和之后的补送同一口径，「前任主持」只说真正的前任主持。
func (a *App) askedByMember(t AgentTask, d AgentDecision) bool {
	asker, ok := a.sessions.Get(d.SessionID)
	return ok && asker.TaskID == t.ID && taskRoleOf(t, asker) == taskRoleMember
}

// decisionForwardText 是送给新主对话的那条输入：说明这是对前任提问的答复。编号放在 Refs 里，不写进正文。
func decisionForwardText(loc agenttext.Locale, d AgentDecision, extensions ...relayChoiceSet) noticeText {
	if isProposalRef(d.ID) {
		return proposalNoticeText(loc, d, true)
	}
	return decisionNoticeText(loc, d, agenttext.T(loc, "answer.decision.who.prev_host", nil), true, extensions...)
}

func (a *App) forwardDecisionToMain(t AgentTask, main Session, d AgentDecision) {
	a.noteDecisionDeliveryAttempt(d, main.MachineID, a.tryForwardDecisionToMain(t, main, d))
}

// tryForwardDecisionToMain 送一次；没送成返回原因（交给 noteDecisionDeliveryAttempt 记账），不需要送返回 nil。
func (a *App) tryForwardDecisionToMain(t AgentTask, main Session, d AgentDecision) error {
	if d.selfWithdrawn() {
		return nil
	}
	loc := a.agentLocaleOf(main.ID)
	var text noticeText
	if call, ops, retry := a.opsOutcomeDue(d); ops {
		if call == nil {
			return retry
		}
		text = opsOutcomeNotice(loc, d, *call, true)
	} else {
		text = decisionForwardText(loc, d, a.decisionFamilies...).join(a.approvalNote(loc, d))
	}
	if _, waiting := a.currentSessionQuestions(main.ID); waiting {
		return errDecisionMainAsking // 主对话正停在一个提问上：先不往里塞字，退避后再补送
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := a.sendSessionToolInput(ctx, t.Owner, main, sessionToolArgs{SessionID: main.ID, Text: text.Body, Submit: true, Key: "decision-fwd:" + d.ID + ":" + main.ID, notice: &sessionToolNotice{Source: noticeSourceDecisionForward, Refs: text.Refs}}); err != nil {
		a.log.Warn("relay: 对前任提问的答复转给新主对话失败", zap.String("decision", d.ID), zap.String("main", main.ID), zap.Error(err))
		return err
	}
	// 字已经送进去了，但没能记下「已送达」：返回错误让它按暂时失败记账、退避后再来；重发用同一个幂等键，不会重复送。
	if err := a.decisions.MarkDecisionDelivered(ctx, t.Owner, d.ID, "forwarded", time.Now()); err != nil {
		a.log.Warn("relay: 答复已转给新主对话，但没能记下已送达", zap.String("decision", d.ID), zap.String("main", main.ID), zap.Error(err))
		return err
	}
	a.audit.Log(AuditEntry{Kind: AuditReviewResolve, Actor: t.Owner, SessionID: main.ID, Target: d.ID, Result: "delivered", Detail: "via=forwarded task=" + t.ID + " asker=" + d.SessionID})
	return nil
}

// redeliverTaskDecisions 把这条行动里已经有结果、却还没送达任何会话的待决项补送给此刻的主对话。
// 新主对话起来之后调一次；之后每轮清扫也调——只拣到期的（失败按退避记在答复自己身上，见 decision_delivery.go）。
func (a *App) redeliverTaskDecisions(ctx context.Context, t AgentTask) {
	if a.decisions == nil || !t.hasCodename() {
		return
	}
	main, live := a.mainLive(t)
	if !live {
		return
	}
	a.rearmMainAskingDecisions(ctx, t, main) // 主对话刚从提问里出来：因它停在提问上而放弃的答复放回补送一次
	list, err := a.decisions.ListRedeliverableDecisions(ctx, t.Owner, t.ID, a.decisionNow(), 200)
	if err != nil {
		a.log.Warn("relay: 查询行动待决项失败", zap.String("task", t.ID), zap.Error(err))
		return
	}
	for _, d := range list {
		a.redeliverDecisionToMain(t, main, d)
	}
}

// redeliverAfterMainQuestionEnded：主对话的提问结束了，立刻补送一轮（不等下一次清扫）。
func (a *App) redeliverAfterMainQuestionEnded(t AgentTask) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a.redeliverTaskDecisions(ctx, t)
}
