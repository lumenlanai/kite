package relay

// 连接卡送回对话的结果：只走运维结局那一个投递入口（deliverOpsOutcome），离线补送、转给新主持都一样。

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// 连接卡的结果码，kite_get_ops_call 的 card.answer 就是这几个。
const (
	connectAnswerConnected     = "connected"
	connectAnswerRejected      = "reject"
	connectAnswerPrepareFailed = "prepare_failed"
	connectAnswerTimeout       = "timeout"
	connectAnswerCanceled      = "canceled"
)

// connectOutcomeStatus 把连接卡装成一条待送的结局，好走同一个投递入口。
const connectOutcomeStatus = "connect"

// connectCardAnswer 是一张连接卡的结果；还在等返回空串。
func connectCardAnswer(d AgentDecision) string {
	switch d.Status {
	case decisionAnswered:
		return d.Answer
	case decisionExpired:
		return connectAnswerTimeout
	case decisionPending:
		return ""
	}
	return connectAnswerCanceled
}

// connectOutcomeDue 返回要送的那一条；nil = 这次不送。撤回的卡不送：撤回的一方当场拿到了结果。
func (a *App) connectOutcomeDue(ctx context.Context, d AgentDecision) *opsCall {
	answer := connectCardAnswer(d)
	if answer == appPermissionDecided && d.ResolvedBy == decisionByRelay {
		answer = connectAnswerCanceled // nobody chose: there is nothing to report
	}
	switch answer {
	case connectAnswerConnected, connectAnswerRejected, connectAnswerPrepareFailed, connectAnswerTimeout, appPermissionDecided:
	case "":
		return nil
	default:
		a.skipOpsOutcome(ctx, d)
		return nil
	}
	if d.ResolvedAt != nil && a.decisionNow().Sub(*d.ResolvedAt) > decisionRetryWindow {
		a.skipOpsOutcome(ctx, d)
		return nil
	}
	return &opsCall{ID: d.ID, SessionID: d.SessionID, Member: d.Owner, Status: connectOutcomeStatus}
}

func connectOutcomeNotice(loc agenttext.Locale, d AgentDecision, forwarded bool) noticeText {
	var view connectCardContext
	if json.Unmarshal([]byte(d.Context), &view) != nil {
		return noticeText{}
	}
	answer := connectCardAnswer(d)
	if view.Kind == appPermissionCard {
		return appPermissionNotice(loc, d, view, forwarded)
	}
	prefix := "answer.prefix.relay"
	if answer == connectAnswerRejected {
		prefix = "answer.prefix.user"
		if forwarded {
			prefix = "answer.prefix.user_prev_host"
		}
	}
	name := textx.TruncRunes(strings.Join(strings.Fields(view.ServiceName), " "), 80)
	site := name
	if view.ConnectSite != nil {
		site = localText(loc, *view.ConnectSite)
	}
	account := ""
	if view.Account != "" {
		account = agenttext.T(loc, "connect.outcome.account", agenttext.P{"account": textx.TruncRunes(view.Account, 80)})
	}
	return noticeText{
		Body: agenttext.T(loc, "connect.outcome."+answer, agenttext.P{
			"prefix": agenttext.T(loc, prefix, nil), "site": site, "account": account, "name": name,
		}),
		Refs: []wire.NoticeRef{{Kind: wire.NoticeRefDecision, ID: d.ID, Label: noticeLabel(textx.TruncRunes(name, 24))}},
	}
}
