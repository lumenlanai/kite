package relay

// ops_outcome_notice.go —— 运维确认卡送回对话的内容：说这次操作的结局，不说用户按了哪个按钮。
// 只在调用有了结局时送，送回发起操作的那个对话；同一次调用只经一张卡送一次。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// opsOutcomeDue 是送结局前的关口，送回原对话和转给新主持两条路都先过它。ops=false 表示不是「调用」类运维卡，
// 按普通待决项送。call 为空表示这次不用送：还没有结局的什么都不记，等结算；不该再送的当场记为不送；
// retry 非空是这次没查成，按补送失败记账退避。
func (a *App) opsOutcomeDue(d AgentDecision) (call *opsCall, ops bool, retry error) {
	var view wire.OpsCallView
	if !isOpsDecision(d.ID) || json.Unmarshal([]byte(d.Context), &view) != nil || view.Kind != "call" && view.Kind != "connect" && view.Kind != appPermissionCard ||
		a.mcp == nil || a.mcp.store.db == nil {
		return nil, false, nil
	}
	if d.DeliveredVia != "" {
		return nil, true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if view.Kind != "call" {
		return a.connectOutcomeDue(ctx, d), true, nil
	}
	found, err := a.opsCalls().get(ctx, view.CallID)
	if errors.Is(err, sql.ErrNoRows) {
		a.skipOpsOutcome(ctx, d)
		return nil, true, nil
	}
	if err != nil {
		return nil, true, err
	}
	if opsOutcomeKey(found) == "" {
		return nil, true, nil
	}
	// 自动化的运行没有对话可送；结束超过一天的旧结局不再翻出来（升级前这类卡有的从没送达过）。
	_, bot := opsBotRunID(found.SessionID)
	if bot || a.decisionNow().UnixMilli()-found.FinishedAt > decisionRetryWindow.Milliseconds() {
		a.skipOpsOutcome(ctx, d)
		return nil, true, nil
	}
	// 同一次调用的结局只经一张卡送一处，其余的卡记为不送。
	chosen, err := a.opsCalls().outcomeCard(ctx, found.ID, found.Member)
	if err != nil {
		return nil, true, err
	}
	if chosen != d.ID {
		a.skipOpsOutcome(ctx, d)
		return nil, true, nil
	}
	return &found, true, nil
}

func (a *App) skipOpsOutcome(ctx context.Context, d AgentDecision) {
	if err := a.decisions.MarkDecisionDelivered(ctx, d.Owner, d.ID, wire.ReviewDeliveredNone, time.Now()); err != nil {
		a.log.Warn("relay: 不再送的操作结局没能记下", zap.String("decision", d.ID), zap.Error(err))
	}
}

// opsOutcomeKey 是调用结局的文案键；还没有结局返回空串。
func opsOutcomeKey(call opsCall) string {
	switch call.Status {
	case "succeeded", "failed", "unknown", "stale", "expired":
		return call.Status
	case "rejected":
		if call.Code == "ops_call_withdrawn" {
			return "withdrawn"
		}
		return "rejected"
	}
	return ""
}

// opsOutcomeReason 把失败的码归成智能体和用户都读得懂的几类原因；归不进的不说原因。
func opsOutcomeReason(code string) string {
	switch code {
	case "mcp_credential_gone", "ops_credential_unusable", "mcp_binding_expired", "mcp_binding_required", "mcp_access_revoked":
		return "credential"
	case "ops_needs_you", "ops_needs_presence", "mcp_vault_unreachable":
		return "vault"
	case "ops_permission_denied":
		return "permission"
	case "ops_upstream_rejected":
		return "provider"
	}
	return ""
}

// opsOutcomeNotice 是送回对话的正文；forwarded 表示发起的那位主持已经交接，现在送给新主持。
func opsOutcomeNotice(loc agenttext.Locale, d AgentDecision, call opsCall, forwarded bool) noticeText {
	if call.Status == connectOutcomeStatus {
		return connectOutcomeNotice(loc, d, forwarded)
	}
	key := opsOutcomeKey(call)
	if key == "" {
		return noticeText{}
	}
	prefix, who := "answer.prefix.user", "ops.outcome.who.asker"
	if forwarded {
		prefix, who = "answer.prefix.user_prev_host", "ops.outcome.who.prev_host"
	}
	if key == "expired" || key == "withdrawn" {
		prefix = "answer.prefix.relay" // 这两种结局不是用户的答复
	}
	outcome := agenttext.T(loc, "ops.outcome."+key, nil)
	if reason := opsOutcomeReason(call.Code); key == "failed" && reason != "" {
		outcome += agenttext.T(loc, "ops.outcome.reason."+reason, nil)
	}
	q := textx.TruncRunes(strings.Join(strings.Fields(d.Question), " "), 80)
	return noticeText{
		Body: agenttext.T(loc, "ops.outcome.body", agenttext.P{
			"prefix": agenttext.T(loc, prefix, nil), "who": agenttext.T(loc, who, nil), "question": q, "outcome": outcome,
		}),
		Refs: []wire.NoticeRef{{Kind: wire.NoticeRefDecision, ID: d.ID, Label: noticeLabel(textx.TruncRunes(q, 24))}},
	}
}

// deliverOpsOutcome 把结局送回发起操作的对话。对话暂时不在按补送失败记账退避。
func (a *App) deliverOpsOutcome(d AgentDecision, call opsCall) {
	s, ok := a.sessions.Get(call.SessionID)
	if !ok {
		a.noteDecisionDeliveryAttempt(d, "", errors.New("session_unavailable"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.queueNoticeDelivery(ctx, call.Member, s.ID, "ops:"+call.ID, opsOutcomeNotice(a.agentLocaleOf(s.ID), d, call, false),
		"decision", noticeSourceDecision, deliveryOpts{WhenBusy: "interject"}); err != nil {
		a.log.Warn("decision delivery rejected", zap.String("decision", d.ID), zap.Error(err))
		a.noteDecisionDeliveryAttempt(d, s.MachineID, err)
		return
	}
	if err := a.decisions.MarkDecisionDelivered(ctx, d.Owner, d.ID, wire.ReviewDeliveredInject, time.Now()); err != nil {
		a.log.Warn("relay: 操作结局已送出，但没能记下已送达", zap.String("decision", d.ID), zap.Error(err))
	}
}
