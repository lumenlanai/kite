package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
)

// ── 收口：行动结束之前，领队必须有一次「只写结论」的机会─────────
//
// 🔴 为什么要单独有这一步，而不是指望评估轮顺手把结论带出来：
//
// 评估轮只在「这一版计划一步都不剩」时才收结论（actionPlanComplete(next)），而行动落终态
// 的判据是 relay 自己算的（工单预算耗尽、节点失败）。这两件事看的是**两个时刻的世界**：
//
//	2026-09-02 生产实况（ap_87da7940）：第 4 轮评估时领队看到的是「那一步还能再派一次」，
//	于是给了一版「还要继续」的计划、按 schema 把 answer 留空；relay 转头发现这条工单的
//	attempt 已经用尽，节点落 failed、计划到齐，直接结算 failed。领队从头到尾**没有一次**
//	被要求写结论，用户拿到的终局是一个孤零零的「失败」，final_answer 为 NULL。
//
// 这是本仓第三次撞上同一形态（前两次见）：两道闸门各自都在
// 正确工作，而它们看的世界差了一步。这里补的不是第三道闸门，是那个缺掉的动作本身——
// **行动要结束了，就去问领队要一句话**，问不到再让界面兜底。
//
// 与 不冲突：那条说的是「不许往结论位塞 relay 自己造的文案」，因为服务端
// 没有账号语言这个概念。这里塞进去的仍然是领队写的话，relay 只负责去要。

// leadCloseoutSchema 只要一段给用户的结论——这一步不改计划、不裁决、不派活。
const leadCloseoutSchema = `{
  "type": "object",
  "properties": {
    "answer": {
      "type": "string",
      "description": "写给用户的最终结论：这件事最后怎么样了、做成了什么、卡在哪、他还需要自己做什么。"
    }
  },
  "required": ["answer"],
  "additionalProperties": false
}`

type leadCloseoutProposal struct {
	Answer string `json:"answer"`
}

// requestLeadCloseoutAnswer 向领队要一句收口结论。拿不到就返回空串——
// 拿不到不是错误路径，行动照常落终态，界面按「没有留下收尾说明」渲染。
func (a *App) requestLeadCloseoutAnswer(
	ctx context.Context,
	owner string,
	project ActionProject,
	nodes []ActionPlanNode,
	target string,
) string {
	if a.actionRuntime == nil {
		return ""
	}
	snapshot := project.OrchestratorSnapshot
	if strings.TrimSpace(snapshot.MachineID) == "" || strings.TrimSpace(snapshot.Agent) == "" {
		// 没有领队可问（老数据 / 委托直达）：不编，交给界面兜底。
		return ""
	}
	// 幂等键钉在「这场行动 + 这个终态」上：结算重放只问一次，不会因为重试把额度烧光。
	idempotencyKey := "closeout:" + project.ID + ":" + target
	invocation := LeadInvocation{
		Owner: owner, ProjectID: project.ID, Purpose: HeadlessLeadPurposeCloseout,
		PlanRevision: 0, IdempotencyKey: idempotencyKey,
	}
	effort := leadEffortFor(snapshot.Effort, true)
	call := headlessLeadCall{
		Owner: owner, ProjectID: project.ID,
		SourceApp: project.DelegateSource.AppID, SourceName: project.DelegateSource.DisplayName,
		MachineID: snapshot.MachineID,
		Agent:     snapshot.Agent,
		Workspace: snapshot.Workspace,
		Model:     snapshot.Model,
		Effort:    effort,
		Purpose:   HeadlessLeadPurposeCloseout,
		Attempt:   1,
		Prompt:    a.renderCloseoutPrompt(ctx, owner, project, nodes, target),
		Schema:    leadCloseoutSchema,
	}
	var answer string
	call.Validate = func(raw string) error {
		parsed, err := validateLeadCloseoutAnswer(raw)
		if err != nil {
			return err
		}
		answer = parsed
		return nil
	}
	if !a.startLeadInvocation(ctx, invocation, leadInvocationBudget(call)) {
		// 已经问过了（或有一次在途）：不重复烧额度。
		return ""
	}
	result, err := a.callHeadlessLead(ctx, call)
	a.recordLeadInvocation(ctx, LeadInvocation{
		Owner: owner, ProjectID: project.ID, Purpose: HeadlessLeadPurposeCloseout,
		Attempts: result.Attempts, DurationMs: result.Duration.Milliseconds(),
		Outcome: leadOutcomeOf(err), ReasonCode: leadReasonCodeOf(err), Error: leadErrorText(err),
		BodyReceived: result.BodyReceived, RawResult: result.Raw,
		IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		// 问不到就算了：一场已经结束的行动不该因为「要不到结论」被卡住。
		a.log.Warn("relay: 收口结论没要到，界面按未收尾渲染",
			zap.String("project", project.ID), zap.String("target", target), zap.Error(err))
		return ""
	}
	return answer
}

// validateLeadCloseoutAnswer 校验收口回包并取出那句结论。
//
// 抽成独立函数是为了让回归测试走**产品代码这一处**，而不是在测试里重写一遍校验——
// 重写的那一份会跟着产品一起错（那条真机门就是这么全绿的）。
func validateLeadCloseoutAnswer(raw string) (string, error) {
	var proposal leadCloseoutProposal
	if err := json.Unmarshal([]byte(raw), &proposal); err != nil {
		return "", fmt.Errorf("收口结论不是合法 JSON：%w", err)
	}
	answer := strings.TrimSpace(proposal.Answer)
	if answer == "" {
		return "", errors.New(
			"answer 不能留空。这场行动已经结束了，不会再有下一步——" +
				"用一段话告诉用户：这件事最后怎么样了、做成了什么、卡在哪、他还需要自己做什么。" +
				"没做成也照实说，写清卡在哪一步、什么原因",
		)
	}
	return answer, nil
}

// renderCloseoutPrompt 把「为什么到此为止」摆给领队看，然后只要它一句话。
//
// 交代得越具体，结论越可能有用。尤其是失败的那些步——领队这一轮是全新的进程，
// 上一轮它看到的世界（「那一步还能再派一次」）已经不成立了，得把新事实告诉它。
func (a *App) renderCloseoutPrompt(
	ctx context.Context,
	owner string,
	project ActionProject,
	nodes []ActionPlanNode,
	target string,
) string {
	var b strings.Builder
	b.WriteString("这场行动已经结束了，不会再有下一步。你现在只做一件事：**写出交给用户的结论**。\n\n")
	b.WriteString("不要再规划、不要再派活、不要再裁决——那些都已经不适用了。\n\n")
	b.WriteString("## 这件事是什么\n\n")
	b.WriteString("名称：" + project.Title + "\n")
	if objective := strings.TrimSpace(project.Objective); objective != "" {
		b.WriteString("目标：" + objective + "\n")
	}
	b.WriteString("\n## 为什么到此为止\n\n")
	switch target {
	case ActionProjectFailed:
		b.WriteString("计划里的步骤已经全部走到终态，但**没有全部做成**：" +
			"有的失败了，有的重试次数已经用尽、不会再派。\n")
	case ActionProjectCompleted:
		b.WriteString("计划里的步骤已经全部做完。\n")
	default:
		b.WriteString("这场行动以 " + target + " 收场。\n")
	}
	done, total := actionPlanProgress(nodes)
	b.WriteString(fmt.Sprintf("\n完成 %d / %d 步。逐步状态：\n\n", done, total))
	ordered := append([]ActionPlanNode(nil), nodes...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	for _, node := range ordered {
		b.WriteString("- `" + node.ID + "`（" + node.Title + "）：" + node.State + "\n")
	}
	// 尝试回执是这一轮唯一的新事实来源：领队上一轮看到的是「还能再派」，
	// 而回执里写着它到底跑没跑起来、失败码是什么、有没有交回报告。
	if receipts, err := a.actionRuntime.ListActionAttemptReceipts(
		ctx, owner, project.ID, maxCloseoutReceipts,
	); err == nil && len(receipts) > 0 {
		b.WriteString("\n## 每一次尝试的真实结果\n\n")
		for _, receipt := range receipts {
			b.WriteString(fmt.Sprintf("- 工单 `%s` 第 %d 次：%s",
				receipt.WorkOrderID, receipt.Attempt, receipt.Result))
			if code := strings.TrimSpace(receipt.FailureCode); code != "" {
				b.WriteString("，稳定失败码 `" + code + "`")
			}
			if agent := strings.TrimSpace(receipt.ActualAgent); agent != "" {
				b.WriteString("，实际由 " + agent + " 执行")
			}
			if !receipt.ReportReceived {
				b.WriteString("，**没有交回报告**")
			}
			b.WriteString("\n")
			// 没按格式交回不等于什么都没做：把它已经说出口的话摆出来，
			// 由你自己判断这一步实际做成了什么。
			if detail := strings.TrimSpace(receipt.FailureDetail); detail != "" {
				b.WriteString("  - 失败原因：" + detail + "\n")
			}
			if salvaged := strings.TrimSpace(receipt.SalvagedOutput); salvaged != "" {
				b.WriteString("  - 它交回的内容（没能按要求的结构解析，原文照录）：\n\n```\n" +
					salvaged + "\n```\n")
			}
		}
	}
	// 交回来的报告要点也要给。
	//
	// 此前这里只有「节点状态 + 尝试回执」，而回执只回答「跑没跑起来、失败码是什么」，
	// 回答不了「它做成了什么」。2026-09-02 实际运行验证（ap_036f1af2）：执行体的报告里写着
	// 提交 851f55b、6 文件 +470/−6、9 条带退出码的证据、缺陷注入 A/B 两次结果，
	// 而收口那一次领队手上一样都没有，只能把这些全写成「未知」——结论诚实，却低估了实际进展。
	a.writeCloseoutReportDigest(ctx, &b, owner, nodes)
	b.WriteString("\n## 结论怎么写\n\n")
	b.WriteString("写给一个没看过任何报告、也不知道这些步骤名字的人。用完整的句子，说清楚：\n")
	b.WriteString("① 这件事最后怎么样了；② 实际做成了什么（没有就直说没有）；" +
		"③ 卡在哪、为什么；④ 他接下来还需要自己做什么。\n\n")
	b.WriteString("不要把失败写成成功，也不要因为没做成就只回一句「失败了」——" +
		"用户要的是能据此决定下一步的交代。\n")
	return b.String()
}

// maxCloseoutReceipts 收口提示词里最多列多少条回执：够说清为什么停，又不至于把提示词撑爆。
const maxCloseoutReceipts = 40

// settleHeadroom 是结算在那次收口调用之外还要留的余量：落库、归还名额、发通知。
const settleHeadroom = 90 * time.Second

// actionSettleContext 给结算一份**不受外层取消影响**的预算。
//
// 🔴 两层超时又一次差点咬到自己。收口调用（C4）比结算本身长一个数量级，而两个调用方的
// ctx 都罩不住它：
//
//   - settleCompletedHarness 跑在 single-flight 的预算里，那份预算按「一次领队调用 + 余量」
//     算（actionSingleFlightBudget 的注释写得很清楚），再叠一次收口就会被外层砍掉；
//   - settleStalledActionProject 跑在巡检循环的 **20 秒** ctx 里，收口必然超时。
//
// 砍在这里的后果不是「少一句结论」，是**落终态那一步跟着失败、行动停在 running**——
// 正是这一版要消灭的那种僵尸。所以结算自己算预算，并且绑住不变量：
// 它必须罩得住那次收口调用，再加上落库与通知的余量。
func actionSettleContext(ctx context.Context, effort string) (context.Context, context.CancelFunc) {
	budget := leadInvocationBudget(headlessLeadCall{Effort: leadEffortFor(effort, true)})
	return context.WithTimeout(context.WithoutCancel(ctx), budget+settleHeadroom)
}

// writeCloseoutReportDigest 把每一步交回过的报告要点摆进收口上下文。
//
// 只取要点，不搬全文：结论要的是「做成了什么」，而 summary 动辄数千字，
// 整篇灌进去会把真正的判断材料淹掉。
func (a *App) writeCloseoutReportDigest(
	ctx context.Context,
	b *strings.Builder,
	owner string,
	nodes []ActionPlanNode,
) {
	if a.actionRuntime == nil {
		return
	}
	wrote := false
	for _, node := range nodes {
		orderID := strings.TrimSpace(node.WorkOrderID)
		if orderID == "" {
			continue
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, orderID)
		if err != nil || !found || order.Attempt == 0 {
			continue
		}
		report, reportFound, err := a.actionRuntime.GetLatestWorkReport(ctx, owner, orderID, order.Attempt)
		if err != nil || !reportFound {
			continue
		}
		if !wrote {
			b.WriteString("\n## 每一步交回来的东西\n\n")
			wrote = true
		}
		fmt.Fprintf(b, "- `%s`（%s）：自评 %s\n", node.ID, node.Title, report.CompletionState)
		if summary := strings.TrimSpace(report.Summary); summary != "" {
			b.WriteString("  - 它说：" + truncateRunes(summary, closeoutSummaryRunes) + "\n")
		}
		for _, change := range report.Changes {
			ref := strings.TrimSpace(change.Ref)
			if ref == "" {
				continue
			}
			b.WriteString("  - 落到了：" + ref)
			if summary := strings.TrimSpace(change.Summary); summary != "" {
				b.WriteString("（" + truncateRunes(summary, 200) + "）")
			}
			b.WriteString("\n")
		}
		for _, evidence := range report.EvidenceRefs {
			if ref := strings.TrimSpace(evidence); ref != "" {
				b.WriteString("  - 证据：" + truncateRunes(ref, 300) + "\n")
			}
		}
	}
}

// closeoutSummaryRunes 是收口上下文里每一份报告 summary 的取用上限。
const closeoutSummaryRunes = 1200
