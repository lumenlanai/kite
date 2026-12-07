package daemon

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ask_to_show 的结构化结果。
//
// 结果放在 structuredContent 里，是一份按 outcome 区分的判别联合；tools/list 声明 outputSchema。文本块照旧写人话，
// 再附一个同值的 JSON 文本块（不认 structuredContent 的客户端也拿得到）。
//
//	created          新建了一条待看记录                       decisionId expiresAt delivery [shownAt]
//	merged_request   内容更新到了已有的那一条，期限不顺延       decisionId revision expiresAt
//	duplicate        与已有的那一条完全相同，没有再提示         decisionId revision expiresAt
//	merged_page      用户正开着这一页，就地更新并按额度续期     tunnelExpiresAt renewed [lastDecisionId]
//	rejected         没送出去                                code
//	unknown          没等到云鸢的回音，可能送到也可能没送到      —
//	legacy_result    新 daemon 接旧 relay：只有 outcome（由旧结果映射）+ legacy:true，没有 decisionId，不去查
//
// 所有 v2 分支都带 legacy:false；schema 排他：每个分支把 legacy 与 outcome 都写成常量，恰好命中一个。
// daemon 判断对端是新是旧只看结果帧里有没有 outcome 字段，不另加 hello 能力。

const (
	askOutcomeCreated       = wire.DebugAskOutcomeCreated
	askOutcomeMergedRequest = wire.DebugAskOutcomeMergedRequest
	askOutcomeDuplicate     = wire.DebugAskOutcomeDuplicate
	askOutcomeMergedPage    = wire.DebugAskOutcomeMergedPage
	askOutcomeRejected      = wire.DebugAskOutcomeRejected
	askOutcomeUnknown       = "unknown"
)

// 本地产生的拒绝码（没走到 relay 的那几种）。
const (
	askCodePortInvalid      = "port_invalid"
	askCodeRelayUnreachable = "relay_unreachable"
)

// askToShowOutputSchema 是 outputSchema：七个分支的 oneOf。每个分支都把 legacy 列为必填并写成常量。
func askToShowOutputSchema() map[string]any {
	str := map[string]any{"type": "string"}
	timeStr := map[string]any{"type": "string", "format": "date-time"}
	branch := func(outcome string, legacy bool, required []string, props map[string]any) map[string]any {
		p := map[string]any{
			"outcome": map[string]any{"const": outcome},
			"legacy":  map[string]any{"const": legacy},
			// meaning 是同一句人话：真实客户端（Claude Code 实测）拿到 structuredContent 时只把它给模型、不再给文本块，
			// 所以“提醒出现在屏幕上不代表看过”“期限不顺延”这类必须让智能体知道的话要放进结构化结果里。
			"meaning": map[string]any{"type": "string"},
		}
		if outcome == askOutcomeCreated || outcome == askOutcomeMergedRequest || outcome == askOutcomeDuplicate {
			p["shots"] = map[string]any{"type": "object", "properties": map[string]any{"state": map[string]any{"enum": []string{"awaiting_open", "pending_update", "unsupported"}}, "items": map[string]any{"type": "integer"}, "planned": map[string]any{"type": "integer"}, "code": str}, "required": []string{"state", "items", "planned"}}
		}
		for k, v := range props {
			p[k] = v
		}
		req := append([]string{"outcome", "legacy"}, required...)
		return map[string]any{"type": "object", "properties": p, "required": req, "additionalProperties": false}
	}
	legacy := branch("", true, nil, map[string]any{
		"notificationId": str,
		"code":           str,
	})
	legacy["properties"].(map[string]any)["outcome"] = map[string]any{
		"enum": []string{askOutcomeCreated, askOutcomeMergedRequest, askOutcomeDuplicate, askOutcomeMergedPage, askOutcomeRejected},
	}
	// MCP 的 Tool.outputSchema 要求根级就是 type:"object"；七个分支里各自的 type 补不上这一层。
	return map[string]any{
		"type": "object",
		"oneOf": []any{
			branch(wire.DebugAskRoutedToHost, false, []string{"submissionId"}, map[string]any{"submissionId": str}),
			branch(askOutcomeCreated, false, []string{"decisionId", "expiresAt", "delivery"}, map[string]any{
				"decisionId": str, "expiresAt": timeStr, "shownAt": timeStr,
				"delivery": map[string]any{"enum": []string{wire.DebugAskDeliveryDelivered, wire.DebugAskDeliveryStored}},
			}),
			branch(askOutcomeMergedRequest, false, []string{"decisionId", "revision", "expiresAt"}, map[string]any{
				"decisionId": str, "revision": map[string]any{"type": "integer"}, "expiresAt": timeStr,
			}),
			branch(askOutcomeDuplicate, false, []string{"decisionId", "revision", "expiresAt"}, map[string]any{
				"decisionId": str, "revision": map[string]any{"type": "integer"}, "expiresAt": timeStr,
			}),
			branch(askOutcomeMergedPage, false, []string{"tunnelExpiresAt", "renewed"}, map[string]any{
				"tunnelExpiresAt": timeStr, "renewed": map[string]any{"type": "boolean"}, "lastDecisionId": str,
			}),
			branch(askOutcomeRejected, false, []string{"code"}, map[string]any{"code": str}),
			branch(askOutcomeUnknown, false, nil, nil),
			legacy,
		},
	}
}

func rfc3339(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// withStructured 给文本结果附上 structuredContent 与同值的 JSON 文本块；人话同时放进 structuredContent.meaning。
func withStructured(res toolResult, structured map[string]any) toolResult {
	if len(res.Content) > 0 && res.Content[0].Text != "" {
		structured["meaning"] = res.Content[0].Text
	}
	res.StructuredContent = structured
	raw, err := json.Marshal(structured)
	if err == nil {
		res.Content = append(res.Content, toolContent{Type: "text", Text: string(raw)})
	}
	return res
}

// askToShowRejected 是本地就能判定的拒绝（没走到 relay）：参数不对、连不上云鸢。
func askToShowRejected(code, text string) toolResult {
	return withStructured(textResult(text, true), map[string]any{"outcome": askOutcomeRejected, "code": code, "legacy": false})
}

// askToShowUnknown：没等到云鸢的回音。
func askToShowUnknown(text string) toolResult {
	return withStructured(textResult(text, true), map[string]any{"outcome": askOutcomeUnknown, "legacy": false})
}

// legacyAskOutcome 把旧 relay 的结果帧映射成新的 outcome（只用于 legacy_result 分支）。
func legacyAskOutcome(res wire.DebugTunnelRequestResult) string {
	switch res.Status {
	case wire.DebugAskRejected:
		return askOutcomeRejected
	case wire.DebugAskMerged:
		if res.MergedInto == wire.DebugAskMergedTunnel {
			return askOutcomeMergedPage
		}
		return askOutcomeMergedRequest
	}
	if res.Duplicate {
		return askOutcomeDuplicate
	}
	return askOutcomeCreated
}

// askToShowStructuredFor 按 relay 的结果帧组出 structuredContent。res.Outcome 为空 = 对端是旧 relay。
func askToShowStructuredFor(res wire.DebugTunnelRequestResult) map[string]any {
	if res.Outcome == "" {
		out := map[string]any{"outcome": legacyAskOutcome(res), "legacy": true}
		if res.NotificationID != "" {
			out["notificationId"] = res.NotificationID
		}
		if res.Status == wire.DebugAskRejected && res.Code != "" {
			out["code"] = res.Code
		}
		return out
	}
	out := map[string]any{"outcome": res.Outcome, "legacy": false}
	if res.Shots != nil && (res.Outcome == askOutcomeCreated || res.Outcome == askOutcomeMergedRequest || res.Outcome == askOutcomeDuplicate) {
		out["shots"] = res.Shots
	}
	switch res.Outcome {
	case wire.DebugAskRoutedToHost:
		out["submissionId"] = res.SubmissionID
	case askOutcomeCreated:
		out["decisionId"], out["expiresAt"], out["delivery"] = res.DecisionID, rfc3339(res.DecisionExpiresAt), res.Delivery
		if res.ShownAt != nil {
			out["shownAt"] = rfc3339(res.ShownAt)
		}
	case askOutcomeMergedRequest, askOutcomeDuplicate:
		out["decisionId"], out["revision"], out["expiresAt"] = res.DecisionID, res.Revision, rfc3339(res.DecisionExpiresAt)
	case askOutcomeMergedPage:
		out["tunnelExpiresAt"], out["renewed"] = rfc3339(res.ExpiresAt), res.Renewed
	case askOutcomeRejected:
		out["code"] = res.Code
	}
	return out
}

// askToShowV2Text 是新 relay 结果的人话：每个分支说清这次请求的下落，并交代期限与后续怎么查 / 撤。
func askToShowV2Text(where string, res wire.DebugTunnelRequestResult) (string, bool) {
	const follow = "开不开由他决定——你拿不到那个地址。用 get_decision 凭编号查询下落，页面不再需要时用 withdraw_decision 撤回。"
	expiry := ""
	if res.DecisionExpiresAt != nil {
		expiry = fmt.Sprintf("有效期到 %s（UTC），再请求只是更新内容、期限不顺延；到期后再调一次会生成新的一条。",
			res.DecisionExpiresAt.UTC().Format("2006-01-02 15:04"))
	}
	switch res.Outcome {
	case wire.DebugAskRoutedToHost:
		return fmt.Sprintf("已交给会话主持评审（submissionId=%s），尚未通知用户；主持处理后再按会话设置决定是否请用户看。这不是用户的答复。", res.SubmissionID), false
	case askOutcomeCreated:
		var head string
		switch {
		case res.Delivery == wire.DebugAskDeliveryDelivered:
			head = fmt.Sprintf("已经送到用户眼前：他打开的云鸢网页上出现了「%s 想请你看一眼」的提醒（编号 %s）——提醒已出现在他的屏幕上，不代表他看过这一页。", where, res.DecisionID)
		case res.WebClients == 0:
			head = fmt.Sprintf("已经存下（编号 %s），但他现在没有打开云鸢网页；他下次打开就会在「等你决定」里看到「%s 想请你看一眼」。", res.DecisionID, where)
		default:
			head = fmt.Sprintf("已经存下并推给了他打开的网页（编号 %s），但没等到网页回报真实展示——他可能刚好不在那个页面上。", res.DecisionID)
		}
		return head + " " + expiry + follow, false
	case askOutcomeMergedRequest:
		return fmt.Sprintf("这个端口已经有一条用户还没处理的请求（编号 %s，内容版本 %d）：已把它的名称、页面和说明更新成这一次的（%s），没有再提醒他一次。%s%s",
			res.DecisionID, res.Revision, where, expiry, follow), false
	case askOutcomeDuplicate:
		return fmt.Sprintf("这条请求之前已经发过、用户还没处理（编号 %s），没有重复添加，也没有再提醒他。%s%s", res.DecisionID, expiry, follow), false
	case askOutcomeMergedPage:
		return askToShowMergedText(where, res), false
	case askOutcomeRejected:
		return "没送出去：" + askToShowRejectText(res.Code), true
	}
	return "云鸢回了一个认不出的结果，不确定有没有送到；请把这件事告诉用户。", true
}
