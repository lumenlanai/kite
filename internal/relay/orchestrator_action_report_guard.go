package relay

import (
	"strings"
	"sync"

	"go.uber.org/zap"
)

// 报告守卫：字段与正文对不上时，别让它就这么落库。
//
// 2026-08-29 实际运行验证（行动 ap_11b2b4d4）：五个节点的 completion_state **全填 done**——
//
//	attachment-implement  PR 标题写「DRAFT 未完成: …本轮只提交…拒收」            → done
//	independent-review    正文写「结论：changes（不整体放行）」                    → done
//	stopdetail-regression 正文写「未创建新分支、未提交新 commit、未推送、未开 PR」 → done
//
// 问的是「加一个状态值，谁会读它」（partial / blocked 从此有人读了）。
// 这一版要反过来问：**加一个字段，谁来写它——如果没人写，会不会有人发现它没被写。**
//
// 🔴 守卫只认**强信号**，而且只拦两次里的第一次。理由是它拦的是自陈与正文的矛盾，
// 而判断「哪句话才是真的」不是 relay 该做的事：第一次退回去让执行体自己说清，
// 第二次仍然矛盾就收下它、但把 completion_state 纠正成 partial 并留痕——
// 让报告交不上去，比一个填错的字段更糟：那一步会一直挂在「在跑」上，谁都不知道它已经结束了。

// reportContradictionPhrases 是「这一步其实没做完」的强信号。
//
// 逐条都来自 2026-08-29 那一场的真实报告文本。挑的是**结论性**说法，不挑「可能」「建议」
// 这类描述——误判的代价是让一份好报告多走一个来回，所以宁可漏不可错。
var reportContradictionPhrases = []string{
	"未完成", "没做完", "未收口", "未推送", "未开 pr", "未开pr",
	"不整体放行", "不放行", "尚未完成", "无法完成",
	"draft 未完成", "not completed", "did not complete", "not pushed", "no pr was",
	// ⚠️ 「未提交」「未创建新分支」不在表里，虽然 2026-08-29 那份报告里也有这两句。
	// 它们在**只读的活**里是正常陈述（「未修改任何文件、未提交」正是那一步做对了的样子），
	// 收进来会把一批本来没问题的报告退回去重写。宁可漏不可错：
	// 这道守卫拦的是自相矛盾，不是文风。
}

// workReportContradictsDone 找出「字段说 done、正文说没做完」的那一句。
//
// 只看 summary 与 changes 的说明文字：evidence_refs 里常常是命令与退出码，
// 里头出现「未推送」多半是在陈述某一次命令的输出，不是这一步的结论。
func workReportContradictsDone(state, summary string, changes []WorkReportChange) (string, bool) {
	if strings.TrimSpace(state) != WorkReportDone {
		return "", false
	}
	text := strings.ToLower(summary)
	for _, change := range changes {
		text += "\n" + strings.ToLower(change.Summary)
	}
	for _, phrase := range reportContradictionPhrases {
		if strings.Contains(text, phrase) {
			return phrase, true
		}
	}
	return "", false
}

// reportGuardRegistry 记住「这张工单的这次尝试，因为哪条规矩被退回过几次」。
//
// 🔴 计数必须在内存里：被退回的提交不落库，报告修订号不会涨，
// 拿修订号当「第几次」会让第二次提交又被判成第一次——那就是一个死循环，
// 而死循环的终点是这一步永远交不出报告。relay 重启后计数归零，最多多退一次，无害。
type reportGuardRegistry struct {
	mu      sync.Mutex
	strikes map[string]map[string]int
}

func newReportGuardRegistry() *reportGuardRegistry {
	return &reportGuardRegistry{strikes: make(map[string]map[string]int)}
}

// strike 记一次退回，返回**这是第几次**（从 1 起）。
func (r *reportGuardRegistry) strike(attemptKey, rule string) int {
	if r == nil {
		return 1
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	byRule := r.strikes[attemptKey]
	if byRule == nil {
		byRule = make(map[string]int, 2)
		r.strikes[attemptKey] = byRule
	}
	byRule[rule]++
	return byRule[rule]
}

// clear 在报告真的落库之后把这次尝试的计数丢掉，别让它长在内存里。
func (r *reportGuardRegistry) clear(attemptKey string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.strikes, attemptKey)
}

const (
	reportGuardRuleContradiction = "contradiction"
	reportGuardRuleEvidence      = "evidence"
)

func reportGuardAttemptKey(orderID string, attempt uint32) string {
	return orderID + ":" + uint32String(attempt)
}

// guardActionWorkReport 在报告落库之前做三件事：必答、不自相矛盾、有证据。
//
// 🔴 只管**行动计划派出去的那些工单**（PlanNodeID 非空）。产品委托（验收应用、项目管理应用…）
// 用的是它们自己声明的 schema 与验收口径，云鸢不替它们加要求——
// 这条边界一旦破了，一次收紧就会同时打断三条产品链路。
func (a *App) guardActionWorkReport(identity actionIdentity, args *submitActionWorkReportArgs) error {
	if identity.order.PlanNodeID == "" {
		return nil
	}
	key := reportGuardAttemptKey(identity.order.ID, identity.order.Attempt)
	state := strings.TrimSpace(args.CompletionState)
	// ① 必答。省略它等于把「这一步做成什么样了」留给别人猜，
	// 而下游（自动裁决、给领队的第一行、界面）全都按它说话。
	if state == "" {
		if a.reportGuard.strike(key, reportGuardRuleContradiction) == 1 {
			return actionError(
				"completion_state_required",
				"completion_state 必填：done（做到了验收标准）/ partial（只做了一部分）/ "+
					"blocked（被挡住了，没做完）。这一项决定别人怎么看待你这份报告，别省略",
			)
		}
		// 第二次还是不给：按「没说清」收下，交给领队看，并留痕。
		args.CompletionState = WorkReportPartial
		a.log.Warn("relay: 报告没填 completion_state，按 partial 收下",
			zap.String("workOrder", identity.order.ID),
			zap.String("node", identity.order.PlanNodeID),
			zap.Uint32("attempt", identity.order.Attempt))
		state = WorkReportPartial
	}
	// ② 正文说没做完、字段说 done。
	if phrase, contradicts := workReportContradictsDone(state, args.Summary, args.Changes); contradicts {
		if a.reportGuard.strike(key, reportGuardRuleContradiction) == 1 {
			return actionError(
				"completion_state_contradiction",
				"你的报告正文里写着「"+phrase+"」，而 completion_state 填的是 done——"+
					"这两句话不可能同时成立，而后面的人只看字段。"+
					"如果这一步确实没做到验收标准，把 completion_state 改成 partial 或 blocked；"+
					"如果它其实做完了，那句话说的是别的事，就把它改写清楚",
			)
		}
		args.CompletionState = WorkReportPartial
		a.log.Warn("relay: 报告自陈与正文矛盾，completion_state 已纠正为 partial",
			zap.String("workOrder", identity.order.ID),
			zap.String("node", identity.order.PlanNodeID),
			zap.Uint32("attempt", identity.order.Attempt),
			zap.String("phrase", phrase))
	}
	// ③ 证据。
	//
	// 2026-08-29 生产实况：任务书要的「命令、退出码、原始输出」执行体**都给了**——
	// 全写在 summary 正文里（8000 / 3038 / 964 / 1332 / 6793 字符），
	// 而 evidence_refs_json 五个节点全是 `[]`。证据在，只是不可机检、不可追溯，
	// 审查也只能靠读中文。要么让它必答，要么承认它没用并撤掉——
	// 不要让它继续以空数组的形式假装存在。
	if len(args.EvidenceRefs) == 0 {
		if a.reportGuard.strike(key, reportGuardRuleEvidence) == 1 {
			return actionError(
				"evidence_refs_required",
				"evidence_refs 是空的。把这一步的证据逐条列进来：跑过的命令与它的退出码、"+
					"产出文件或日志的路径、提交与 PR 的链接。写在正文里不算——"+
					"那份东西没法被机器核对，下一个人只能靠读你写的文字来相信你",
			)
		}
		a.log.Warn("relay: 报告没有 evidence_refs，已放行并留痕",
			zap.String("workOrder", identity.order.ID),
			zap.String("node", identity.order.PlanNodeID),
			zap.Uint32("attempt", identity.order.Attempt))
	}
	return nil
}
