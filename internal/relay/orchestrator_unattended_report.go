package relay

import (
	"encoding/json"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 无人值守执行体的报告，怎么才能不是 relay 自己填的默认值。
//
// ── 这一版之前是什么样 ────────────────────────────────────────────────────────
// `submitUnattendedWorkReport` 直接构造 WorkReport，`CompletionState` 硬编码 done、
// `EvidenceRefs` / `Changes` / `DecisionRequests` / `FollowUps` 硬编码空数组，
// `ReviewDecision` 连这一项都没有，然后进仓储——`guardActionWorkReport` 一次都不经过，
// 因为那道守卫挂在**执行体自己通过 MCP 交报告**的入口上，而无人值守的执行体没有会话，
// 它不从那儿走。
//
// 2026-08-30 实际运行验证（行动 ap_ddcc887e）跨三场真行动 15/15 份报告：
//
//	changes_json  evidence_refs_json  decision_requests_json  follow_ups_json  review_decision
//	  EMPTY            EMPTY                 EMPTY                  EMPTY           ''
//
// 于是 relay 侧针对这些字段建的每一道闸门，**输入永远是空数组**：
// A5「审查给 changes 而界面全绿」、 A4「completionState 没人写」、
// D2「evidence_refs 全空」——一串被当成独立缺陷修过好几轮的现象，是同一处。
//
// 最刺眼的一次：`publish-pr` 的报告第一句是「门禁未全绿，**未推送、未创建 PR**」，
// 而 reportContradictionPhrases 里就有「未推送」。闸建好了，这句话从它旁边过去了。
//
// ── 这一版怎么改 ──────────────────────────────────────────────────────────────
//  1. 让执行体**真的产出**这些字段：任务书要它在最后追加一个 JSON 尾块，relay 解析它。
//     不动 argv、不加 --json-schema——各家 CLI 对 schema 的取值形态并不一致，
//     为了几个字段去动启动形态，代价远大于收益（那次断链就是这么来的）。
//  2. 解析不到也不再假装：completion_state 由**正文**说了算，
//     正文说没做完就落 partial，而不是无条件 done。
//  3. 两条路共用同一套字段规整（normalizeWorkReportFields），
//     区别只在「能不能退回去重说」：MCP 那条能退一次，一次性调用退不了——
//     它早就结束了，只能纠正 + 留痕。

// unattendedReportMarker 是尾块的围栏。用一个不会在正常正文里出现的标记，
// 而不是 ```json ——报告正文里本来就常有 json 代码块（贴配置、贴响应），
// 拿它当锚会把人家的示例读成报告。
// 🔴 围栏的字面量在 `internal/wire`：契约的两端都要认它——relay 据它切分与解析，
// daemon 的真机门据它断言真 CLI 到底照不照做。两边各写一份，改一处漏一处，
// 这条链会在没有任何报错的情况下断掉。
const (
	unattendedReportOpen  = wire.ActionReportEnvelopeOpen
	unattendedReportClose = wire.ActionReportEnvelopeClose
)

// unattendedReportEnvelope 是执行体在正文末尾追加的那一块。
//
// 字段名与 MCP 工具面(submit_work_report)逐字一致：同一件事在两条承载上不该有两套名字，
// 执行体在 PTY 场景见过的就是这套。
type unattendedReportEnvelope struct {
	CompletionState  string             `json:"completion_state"`
	EvidenceRefs     []string           `json:"evidence_refs"`
	Changes          []WorkReportChange `json:"changes"`
	ReviewDecision   string             `json:"review_decision"`
	DecisionRequests []string           `json:"decision_requests"`
	FollowUps        []string           `json:"follow_ups"`
}

// splitUnattendedReport 把产出切成「给人读的正文」和「给机器读的尾块」。
//
// 🔴 尾块必须从正文里**剥掉**：它原样留在 summary 里，就会出现在用户的时间线上——
// 一段 JSON 顶着「这一步干了什么」的位置，比没有还糟。
//
// 找的是**最后一个**完整围栏：执行体可能在正文里解释这个格式（「最后要输出一个
// <<<KITE-REPORT ... 块」），那种提及不该被当成真的尾块。
func splitUnattendedReport(raw string) (string, *unattendedReportEnvelope) {
	text := raw
	open := strings.LastIndex(text, unattendedReportOpen)
	if open < 0 {
		return raw, nil
	}
	rest := text[open+len(unattendedReportOpen):]
	close := strings.Index(rest, unattendedReportClose)
	if close < 0 {
		return raw, nil
	}
	body := strings.TrimSpace(rest[:close])
	body = strings.TrimPrefix(body, ">>>")
	body = strings.TrimSuffix(strings.TrimSpace(body), "<<<")
	var envelope unattendedReportEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &envelope); err != nil {
		// 尾块坏了不算致命：正文还在，报告照常交。坏在哪由调用方留痕。
		return raw, nil
	}
	summary := strings.TrimSpace(text[:open])
	tail := strings.TrimSpace(rest[close+len(unattendedReportClose):])
	if tail != "" {
		summary = strings.TrimSpace(summary + "\n\n" + tail)
	}
	return summary, &envelope
}

// normalizeWorkReportFields 是两条提交路共用的字段规整。
//
// 它只做**能机检的纠正**，不替谁判断哪句话才是真的：
//   - state 空 → partial（「没说清」是一种状态，不是 done）
//   - 正文说没做完而 state 是 done → partial
//   - review_decision 不在词表里 → 丢掉（不认识的值比空更坏，下游会当成有结论）
//
// 返回被纠正的理由，供调用方留痕；没纠正就是空串。
func normalizeWorkReportFields(report *WorkReport) string {
	if report == nil {
		return ""
	}
	report.CompletionState = strings.TrimSpace(report.CompletionState)
	switch report.CompletionState {
	case WorkReportDone, WorkReportPartial, WorkReportBlocked:
	case "":
		report.CompletionState = WorkReportPartial
		return "completion_state 空缺"
	default:
		bad := report.CompletionState
		report.CompletionState = WorkReportPartial
		return "completion_state 取值不认识：" + bad
	}
	if phrase, contradicts := workReportContradictsDone(
		report.CompletionState, report.Summary, report.Changes,
	); contradicts {
		report.CompletionState = WorkReportPartial
		return "正文写着「" + phrase + "」而自陈 done"
	}
	return ""
}

// normalizeReviewDecision 只认词表里的两个值。
//
// 空是合法的：这一步不是评审，不参与任何判定（见 validateLeadCloseout ④）。
// 但一个不认识的值会让下游把它当成「有结论」，那比空更危险。
func normalizeReviewDecision(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case WorkReportReviewAccept:
		return WorkReportReviewAccept
	case WorkReportReviewChanges:
		return WorkReportReviewChanges
	default:
		return ""
	}
}

// applyUnattendedReportEnvelope 把解析到的尾块填进报告，并留下该留的痕。
//
// 一次性调用没有「退回去重说」这条路：执行体早就结束了，退回只会让这一步永远交不出报告，
// 而那比一个填错的字段更糟——那一步会一直挂在「在跑」上，谁都不知道它已经结束了。
// 所以这里全部是「收下 + 纠正 + 留痕」。
func (a *App) applyUnattendedReportEnvelope(
	report *WorkReport, envelope *unattendedReportEnvelope, order WorkOrder,
	independentReview bool,
) {
	if report == nil {
		return
	}
	if envelope != nil {
		report.CompletionState = envelope.CompletionState
		report.EvidenceRefs = normalizeUnattendedStrings(envelope.EvidenceRefs)
		report.DecisionRequests = normalizeUnattendedStrings(envelope.DecisionRequests)
		report.FollowUps = normalizeUnattendedStrings(envelope.FollowUps)
		report.ReviewDecision = normalizeReviewDecision(envelope.ReviewDecision)
		report.Changes = normalizeUnattendedChanges(envelope.Changes)
	} else {
		// 防御性兜底：正常执行在调用契约校验处已经拒绝缺失/损坏尾块；即便有旧调用绕过，
		// 也只能记 partial，绝不能由 relay 补造一个 done。
		report.CompletionState = WorkReportPartial
	}
	// 评审结论只有**独立审查那一步**填了才算数。
	//
	// 2026-09-03 生产实撞：一个普通执行体在尾块里填了 review_decision=changes，
	// relay 原样收下，领队据此把「被它判不合格的那些步」全部要求重做——
	// 而它根本不是审查节点，那条结论是它对自己那一步的评价。
	// 提示词里说过「只有审查节点才填」，但提示词是请求，不是保证。
	if report.ReviewDecision != "" && !independentReview {
		a.log.Warn("relay: 非审查步骤填了评审结论，按无效清掉",
			zap.String("workOrder", order.ID), zap.String("node", order.PlanNodeID),
			zap.String("reviewDecision", report.ReviewDecision))
		report.ReviewDecision = ""
	}
	if reason := normalizeWorkReportFields(report); reason != "" {
		a.log.Warn("relay: 一次性调用的报告已按正文纠正 completion_state",
			zap.String("workOrder", order.ID),
			zap.String("node", order.PlanNodeID),
			zap.Uint32("attempt", order.Attempt),
			zap.String("reason", reason),
			zap.String("state", report.CompletionState))
	}
	// 🔴 证据空要留痕，而且要说清是哪一步——这条 Warn 是「D2 到底生效没有」的唯一现场依据。
	if len(report.EvidenceRefs) == 0 && order.PlanNodeID != "" {
		a.log.Warn("relay: 一次性调用的报告没有 evidence_refs",
			zap.String("workOrder", order.ID),
			zap.String("node", order.PlanNodeID),
			zap.Uint32("attempt", order.Attempt),
			zap.Bool("envelope", envelope != nil))
	}
}

func normalizeUnattendedStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, item := range in {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeUnattendedChanges(in []WorkReportChange) []WorkReportChange {
	out := make([]WorkReportChange, 0, len(in))
	for _, change := range in {
		change.Repo = strings.TrimSpace(change.Repo)
		change.Ref = strings.TrimSpace(change.Ref)
		change.Summary = strings.TrimSpace(change.Summary)
		if change.Repo == "" && change.Ref == "" && change.Summary == "" {
			continue
		}
		out = append(out, change)
	}
	return out
}

// unattendedReportContractLines 是任务书里那段「最后要交什么」。
//
// 🔴 正文在 `internal/wire`，不在这里。理由是真机门：那道门要验的是
// **真 CLI 到底照不照这段话做**，它必须拿生产用的那一份去问，
// 手写一个简化副本只能证明「我编的这份能跑」（[gate-must-use-production-artifact]）。
func unattendedReportContractLines() string {
	return wire.ActionReportEnvelopeContract()
}
