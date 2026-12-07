package relay

import (
	"context"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// unattendedUpstreamReport 是**这一步依赖的那一步**交回并已被接受的产出。
type unattendedUpstreamReport struct {
	NodeID       string
	Title        string
	Summary      string
	EvidenceRefs []string
	// WorkOrderID / Attempt 让下游在正文被截时知道去哪里取全文。
	WorkOrderID string
	Attempt     uint32
	// Truncated 说明正文在这里被截短过：它是事实，要让读的人知道自己读的不是全部。
	Truncated bool
	// DroppedEvidenceRefs 是证据引用里没带上的条数。
	//
	// 证据引用此前**完全不截**：一份逐条记录几十条的报告能把这一节撑到任务书的一半，
	// 而没人拦。给它预算就必然会有带不下的时候，那时要说出「少了几条」——
	// 说「这里是全部」而实际不是，比截短本身糟得多。
	DroppedEvidenceRefs int
}

// maxUpstreamReportRunes 是**普通下游**单份上游产出正文的上限。
//
// 与 maxWorkerPreviousOutputRunes 同一个道理：一份验收报告可能上万字，整段塞进任务书
// 会把这一次的预算吃掉一大块。3072 字够看清上一步交了什么、做成了什么样。
const maxUpstreamReportRunes = 3072

// maxUpstreamReviewReportRunes 是**独立审查**这一档单份正文的上限。
//
// 🔴 一个固定值配不了两种形状。独立审查的合同就是「拿着上一步的报告逐条核对」，
// 而 3072 字恰好切在逐条清单的中间：2026-09-04 实际运行验证（ap_3616312c），上游报告
// **8010 字**（9626 字节，大半是 sha 与命令这类 ASCII），正文在 3072 字处截断——
// 六成二的内容没进任务书：kite 那两条在正文里，docs app 后半、key vault、mail app 的
// 删前 sha 与删除结果全在截掉的那一段。那一场没断，只因为执行体恰好把 20 条 push
// 记录逐条写进了 evidence_refs（而它当时不截），加上领队在 objective 里指了执行体
// 自建的证据目录——两件都不是系统给的保证。
//
// 取值要**盖得住一份完整的报告**：报告正文本身有上限（maxWorkReportSummaryRunes），
// 而独立审查的合同就是「逐条核对上一步交了什么」——预算比那个上限小，等于在设计上
// 承认「有些报告它只能读到一半」。这条关系由 TestReviewBudgetCoversAWholeReport 钉住：
// 哪天有人调大报告上限，它会在那天变红，而不是悄悄开始截断。
// 独立评审的正文预算按**全文**给：此前 12288 只盖得住落库的摘录（8192），
// 而摘录本身已经把 13401 字的报告切在第 23 条 release 记录上。全文现在留着（SummaryFull），
// 评审这一档就该整份带上；超过这一档才指路去 get_work_report。
const maxUpstreamReviewReportRunes = 32768

// maxUpstreamEvidenceRunes / maxUpstreamReviewEvidenceRunes 是单份证据引用的上限。
//
// 证据引用是逐条核对真正的载体：`cmd:… → exit 0` 这种一行一条的记录，几十条就是几千字。
// 独立审查那一档给得更宽，理由与正文同一条。
const (
	maxUpstreamEvidenceRunes       = 6144
	maxUpstreamReviewEvidenceRunes = 8192
)

// maxUpstreamReportCount 是最多带几份。
//
// 依赖多步时逐份全带会挤掉任务书本身。按计划顺序取前几份，其余如实说明。
const maxUpstreamReportCount = 4

// maxUpstreamSectionRunes 是这一节的**总预算**。
//
// 🔴 几个常量配对时必须绑一条不变量，否则调大其中一个的人不会发现自己撑爆了任务书
// （两层超时那次的同款病：外层要大于里层，而没人写下来）。
// 这里的不变量是：**任何一种档位、任何份数下，各份预算之和都不越过它**——
// 由 upstreamPerReportBudget 按份数平分来保证，TestUpstreamSectionStaysWithinBudget 钉住。
const maxUpstreamSectionRunes = 65536

// upstreamRenderOverheadRunes 是每一份产出在这一节里的**固定开销**：
// 标题行、证据引用抬头、代码围栏、截短与缺失说明。
//
// 它必须从预算里先扣掉。预算算的是内容，不变量守的是渲染结果，两者差的正是这一块。
const upstreamRenderOverheadRunes = 512

// upstreamPerReportBudget 算这一次每份上游产出能占多少字（正文与证据引用各自的上限）。
//
// 两件事一起做，缺一条都不成立：
//
//   - **按档位给**：独立审查要逐条核对，给它更宽的正文与证据；普通下游只要知道
//     上一步交了什么，维持原来的额度。判定只认 `independentReview` 这个**结构化字段**——
//     不去 objective 里匹配「逐条」「核对」之类的词。靠关键词猜意图正是
//     刚拆掉的那种病，不能在这里重新长出来。
//   - **按份数平分总预算**：份数是运行时才知道的，把上限写死成常量就守不住总预算。
//     依赖四步时每份都拿满，这一节会是单份的四倍——任务书里最不该无界的就是它。
func upstreamPerReportBudget(independentReview bool, count int) (summary, evidence int) {
	if count <= 0 {
		return 0, 0
	}
	// 🔴 预算是给**内容**的，而不变量要守的是**渲染出来的整节**。
	// 不把每份的固定开销（标题行、围栏、截短说明）算进来，断言就会在总预算边缘上
	// 差那么两百字——第一版正是这样红的：算术上不越界，渲染出来 65748 字。
	share := maxUpstreamSectionRunes/count - upstreamRenderOverheadRunes
	if share <= 0 {
		return 0, 0
	}
	summaryCap, evidenceCap := maxUpstreamReportRunes, maxUpstreamEvidenceRunes
	if independentReview {
		summaryCap, evidenceCap = maxUpstreamReviewReportRunes, maxUpstreamReviewEvidenceRunes
	}
	// 正文优先，但不许把一份的额度全吃掉：证据引用才是逐条核对的载体。
	summary = min(summaryCap, share*3/4)
	evidence = min(evidenceCap, share-summary)
	return summary, evidence
}

// truncateUpstreamEvidence 按预算取前几条证据引用，并报出没带上的条数。
//
// 逐条取而不是整段截：证据引用是**一条一件事**，从中间切断会留下半条命令、半个路径，
// 那种残句比没有更糟——读的人会拿它去核对，然后核对不上。
func truncateUpstreamEvidence(refs []string, budget int) ([]string, int) {
	if len(refs) == 0 {
		return nil, 0
	}
	if budget <= 0 {
		return nil, len(refs)
	}
	kept := make([]string, 0, len(refs))
	used := 0
	for i, ref := range refs {
		cost := len([]rune(ref)) + 1 // 加一个分隔符
		// 🔴 装不下就停，哪怕一条都没带上。给半条命令、半个路径比不给更糟：
		// 读的人会拿它去核对，然后核对不上，而它看起来是完整的。
		if used+cost > budget {
			return kept, len(refs) - i
		}
		kept = append(kept, ref)
		used += cost
	}
	return kept, 0
}

// upstreamAcceptedReports 取这张工单所属节点 depends_on 的各步**已被接受**的报告。
//
// 依赖是一条数据通道，不只是先后顺序。
//
// 领队把「独立复核」这类步骤写成「读取前一步的结构化报告并核对」，系统的依赖语义也说
// 「后一步要拿前一步的结论才能动手」——但此前任务书里**没有一个字**来自上游的报告。
// 2026-09-04 实际运行验证（ap_a350fe65）：下游执行体在工作目录里 rg / find 找报告、
// 翻到了别的里程碑的验收文档、查 .kite-uploads、在工具清单里找「取报告」的工具，
// 全都没有，最后只能调 request_review 问用户要路径——而那份报告只在云鸢里，
// 用户手上根本没有。为此整场多停一次、评审误判、领队打回返工、下游重跑一遍：
// 约 40 分钟与三次模型调用，全花在「把上一步的报告递给下一步」这件系统本该做的事上。
//
// 与 previousAttemptOutput（把执行体**自己上一轮**的产出还给它）
// 是同一种病的两个位置：它需要一份东西才能干活，我们不给，它就自己去找。
//
// 只取**已接受**的：还没过验收的报告不是事实，把它当输入会让下游基于一份可能被打回的
// 东西往下做。取不到就返回空，由渲染那一层如实说「这里没有」——不编，也不让它去找。
// 第二个返回值是这一步声明的全部前置标识：一份报告都取不到时要靠它说清缺的是哪几步。
// 两者一次查询取回——分成两个函数各读一遍计划，是为同一件事查两次库。
func (a *App) upstreamAcceptedReports(
	ctx context.Context,
	owner, projectID string,
	order WorkOrder,
) ([]unattendedUpstreamReport, []string) {
	if a.actionRuntime == nil || projectID == "" || order.PlanNodeID == "" {
		return nil, nil
	}
	_, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, owner, projectID, 0)
	if err != nil || !found {
		// 🔴 读不到计划时**保持沉默**，但要留一行：这一刻我们不知道它有没有依赖，
		// 说「上游产出这里没有」可能是错的（它也许根本没有前置）。沉默是对的，
		// 悄无声息不是——排查时「任务书里为什么没有那一节」得答得上来。
		if err != nil {
			a.log.Warn("relay: 读不到计划，这一次派发不带上游产出",
				zap.String("project", projectID),
				zap.String("workOrder", order.ID), zap.Error(err))
		}
		return nil, nil
	}
	byID := make(map[string]ActionPlanNode, len(nodes))
	for _, node := range nodes {
		byID[node.ID] = node
	}
	self, ok := byID[order.PlanNodeID]
	if !ok || len(self.DependsOn) == 0 {
		return nil, nil
	}
	// 先把能取回来的原样收齐，**再**按份数分预算。
	//
	// 预算要按「这一次真的带得动几份」算，不能按声明数。
	// 依赖里常有几步还没过验收，真取回来的往往比声明的少；拿声明数去分，
	// 只带一份时也只给四分之一，把宽出来的额度白白让掉——而下游正是靠那一份干活。
	// 先收后截多占一点内存（单份正文上限 8192 字 × 4），换的是预算真的花在带回来的那几份上。
	out := make([]unattendedUpstreamReport, 0, len(self.DependsOn))
	for _, dependencyID := range self.DependsOn {
		if len(out) >= maxUpstreamReportCount {
			break
		}
		dependency, ok := byID[dependencyID]
		if !ok || dependency.WorkOrderID == "" {
			continue
		}
		upstreamOrder, foundOrder, orderErr := a.actionRuntime.GetWorkOrder(
			ctx, owner, dependency.WorkOrderID,
		)
		if orderErr != nil || !foundOrder || upstreamOrder.State != WorkOrderAccepted {
			continue
		}
		report, foundReport, reportErr := a.actionRuntime.GetLatestWorkReport(
			ctx, owner, upstreamOrder.ID, upstreamOrder.Attempt,
		)
		if reportErr != nil || !foundReport {
			continue
		}
		// 落库前被截过的报告另存了全文：下游拿到的从全文起算，不再从摘录起算。
		summary := strings.TrimSpace(report.SummaryFull)
		if summary == "" {
			summary = strings.TrimSpace(report.Summary)
		}
		if summary == "" {
			continue
		}
		out = append(out, unattendedUpstreamReport{
			NodeID:       dependency.ID,
			Title:        strings.TrimSpace(dependency.Title),
			Summary:      summary,
			EvidenceRefs: report.EvidenceRefs,
			WorkOrderID:  upstreamOrder.ID,
			Attempt:      upstreamOrder.Attempt,
		})
	}
	summaryBudget, evidenceBudget := upstreamPerReportBudget(self.IndependentReview, len(out))
	for i := range out {
		trimmed := truncateLeadText(out[i].Summary, summaryBudget)
		refs, dropped := truncateUpstreamEvidence(out[i].EvidenceRefs, evidenceBudget)
		out[i].Truncated = trimmed != out[i].Summary
		out[i].Summary = trimmed
		out[i].EvidenceRefs = refs
		out[i].DroppedEvidenceRefs = dropped
	}
	return out, self.DependsOn
}

// renderUpstreamReportSection 把上游产出写进任务书。
//
// 位置在目标与验收之后、结果契约之前：它是**做这件事的输入材料**，读完要做什么之后紧接着读。
//
// 两种情形都要说话：
//   - 拿到了 → 原文照录，并明说「不要去机器上找它」；
//   - 有依赖却一份都拿不到 → 明说这里没有、不要去文件系统里找、也不要为此向用户索要，
//     用自己能观察到的事实做，并在报告里如实写明这一条证据缺失。
//
// 🔴 第二种情形不能省。2026-09-04 实际运行验证：下游执行体拿不到上游报告时，先翻文件系统、
// 再问用户；用户答「没有」之后它把「证据缺失」写成了「整体目标未达成」，领队又花 861 秒
// 纠正它。缺口本身不可怕，可怕的是没人告诉它这个缺口该怎么处理。
func renderUpstreamReportSection(
	reports []unattendedUpstreamReport,
	dependencyIDs []string,
) string {
	if len(reports) == 0 {
		if len(dependencyIDs) == 0 {
			return ""
		}
		return "📥 **上游产出：这里没有**。这一步在计划里依赖 " +
			strings.Join(dependencyIDs, "、") +
			"，但它们已被接受的报告此刻取不到（可能还没过验收，也可能没有留下正文）。\n" +
			"⚠ 不要去工作目录或机器上找那份报告——它不在文件系统里；" +
			"也**不要为此向用户索要**：那份东西在云鸢里，用户手上没有路径可给，问了只会白等一轮。\n" +
			"按你**自己能观察到的事实**把这件活做完，并在报告里如实写明「上一步的报告没有拿到」" +
			"这一条证据缺失——它只影响「能不能逐条对照上一步的记录」，" +
			"不等于上一步没做成，更不要据此推断整件事未达成。\n\n"
	}
	var b strings.Builder
	b.WriteString("📥 **上游产出**（这几步是你的前置，它们的报告已经过验收，" +
		"原文照录在下面——**不要**去机器上翻文件、日志或会话记录找它们）：\n\n")
	carried := make(map[string]bool, len(reports))
	for _, report := range reports {
		carried[report.NodeID] = true
		title := report.Title
		if title == "" {
			title = report.NodeID
		}
		b.WriteString("### 来自「" + title + "」（计划标识 " + report.NodeID + "）\n\n")
		if len(report.EvidenceRefs) > 0 {
			b.WriteString("证据引用：" + strings.Join(report.EvidenceRefs, "；") + "\n\n")
		}
		if report.DroppedEvidenceRefs > 0 {
			// 少了几条要说出来。带一部分却不说，读的人会把手上这些
			// 当成全部，然后拿「清单只有这么多」去下结论。
			b.WriteString("⚠ 上面这份证据引用**不是全部**，还有 " +
				strconv.Itoa(report.DroppedEvidenceRefs) +
				" 条太长没带上。缺的那些不要去机器上找，按拿到的这些做，" +
				"并在报告里写明「上游证据引用只拿到一部分」。\n\n")
		}
		b.WriteString("```\n" + report.Summary + "\n```\n")
		if report.Truncated {
			// 截短时要指路。2026-09-04 实际运行验证：正文在逐条清单中间
			// 被切断，而下游的合同正是「逐条核对」——它读到的是半份清单，却不知道
			// 完整的那份就在上面的证据引用里（那一场靠执行体恰好把逐条记录写进了证据引用）。
			b.WriteString("（以上正文过长，这里只带了开头一段。" +
				"**逐条明细优先看上面的「证据引用」**——命令、退出码、路径、提交都在那里；" +
				agenttext.T(agenttext.ZH, "ecomcp.prompt.a41cbb9526", map[string]any{"tool_get_work_report": sessiontools.DisplayName("get_work_report")}) + report.WorkOrderID +
				"，attempt=" + strconv.FormatUint(uint64(report.Attempt), 10) + "）——它在云鸢里，" +
				"不在机器上，别去文件系统找；也不必为此向用户索要。）\n")
		}
		b.WriteString("\n")
	}
	// 拿到一部分**也要说清缺了哪几步**。
	//
	// 上一稿只在「一份都没拿到」时说话：依赖三步、只拿到一份时，另外两步的缺失
	// 一个字都不提——下游读完仍然会去找那两份，而这正是这一版要根治的行为。
	// 全有与全无之间那一档，恰恰是最容易漏掉、也最容易让人去找的一档。
	var missing []string
	for _, id := range dependencyIDs {
		if !carried[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		b.WriteString("⚠ 另外这几步的产出**这里没有**：" + strings.Join(missing, "、") +
			"（可能还没过验收，也可能没有留下正文）。同样不要去机器上找、" +
			"也不要为此向用户索要——按拿到的这些做，缺的那部分在报告里如实说明。\n\n")
	}
	return b.String()
}
