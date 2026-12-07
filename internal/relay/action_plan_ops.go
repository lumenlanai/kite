package relay

import (
	"sort"
	"strconv"
	"strings"
)

// 领队提案先落成**显式操作**。
//
// 🔴 领队交回的是一整份计划，relay 用 retainInFlight → applySkips → carry → redo 四层套用把它
// 与现状 diff 成后续调整节点。那四层各自是对的，合起来的语义却是隐式的：「失败的步骤原样留在计划里
// 等于再试一次」「对已完成节点的 skip 会被无视」「漏掉在跑的节点会被接回」「改已完成节点的合同
// 不生效」——这些纠正静默发生，领队下一轮不知道自己上一轮哪句没生效，于是一轮一轮重复同一个动作
//（2026-09-05 实际运行验证：领队连着两版给已完成节点加 destructive，每版都被冻结、每版都推它回待评估）。
//
// 这里把那份 diff 摊开成一张操作清单：每个节点一条（add / keep / modify / redo / skip / carryRetry /
// retainInFlight），每条操作对当前节点状态校验；不合法的**照旧被纠正**（结果一个字不改——形状问题
// 不改结果），但纠正事实写成人话进 notes，带进下一轮领队提示词。
//
// 操作清单是**显式模型 + 校验 + 反馈**；节点的最终形态仍由同一条流水线（nextPlanNodesFromProposal）算出，
// 二者的一致由 TestPlanOpsMatchLegacyDerivation 逐节点钉住——模型与执行漂开时先红的是测试，不是生产。

type planOpKind string

const (
	planOpAdd            planOpKind = "add"             // 新步骤
	planOpKeep           planOpKind = "keep"            // 已有步骤原样保留（状态继承）
	planOpModify         planOpKind = "modify"          // 已有步骤改了合同（目标 / 验收 / 动作面 / 依赖）
	planOpRedo           planOpKind = "redo"            // 点名推倒重做
	planOpSkip           planOpKind = "skip"            // 点名不做了
	planOpCarryRetry     planOpKind = "carry_retry"     // 失败 / 跳过的步骤原样留下 = 再试一次
	planOpRetainInFlight planOpKind = "retain_inflight" // 领队漏掉的在跑步骤，接回来
)

// planOp 是对一个节点的一条操作：它预期的落库状态（State）与被纠正时的说明（Note）。
type planOp struct {
	Kind   planOpKind
	NodeID string
	Title  string
	State  string
	Note   string
}

// derivePlanOps 把提案与现状对比成操作清单，并给出每一条被纠正的指令的人话说明。
//
// keepExistingTitles 与流水线同义：领队自己的又一轮评估锁住已有步骤的名字；用户「换个方式办」不锁。
func derivePlanOps(current []ActionPlanNode, proposal leadPlanProposal, keepExistingTitles bool) ([]planOp, []string) {
	before := make(map[string]ActionPlanNode, len(current))
	order := actionPlanNodeOrder(current)
	for _, node := range current {
		before[node.ID] = node
	}
	listed := make(map[string]struct{}, len(proposal.Nodes))
	for _, spec := range proposal.Nodes {
		listed[strings.TrimSpace(spec.ID)] = struct{}{}
	}
	byObjective := make(map[string]ActionPlanNode, len(current))
	for _, node := range current {
		// 与 carryActionPlanNodeState 同一条纪律：目标文本这把锁只在旧节点不在这一版里（改名）时才开。
		if _, stillListed := listed[node.ID]; node.State == ActionPlanNodeDone && !stillListed {
			byObjective[strings.TrimSpace(node.Objective)] = node
		}
	}
	ops := make([]planOp, 0, len(proposal.Nodes)+2)
	notes := make([]string, 0, 2)
	proposed := make(map[string]struct{}, len(proposal.Nodes))
	for _, spec := range proposal.Nodes {
		id := strings.TrimSpace(spec.ID)
		proposed[id] = struct{}{}
		old, found := before[id]
		if !found {
			old, found = byObjective[strings.TrimSpace(spec.Objective)]
		}
		label := stepLabel(order, old, spec)
		if !found {
			state := ActionPlanNodePending
			if spec.Skip {
				state = ActionPlanNodeSkipped
			}
			ops = append(ops, planOp{Kind: planOpAdd, NodeID: id, Title: spec.Title, State: state})
			continue
		}
		switch {
		case spec.Redo:
			ops = append(ops, planOp{Kind: planOpRedo, NodeID: id, Title: spec.Title, State: ActionPlanNodePending})
		case spec.Skip && old.State == ActionPlanNodeDone:
			// 做完的事不能跳过：它已经发生了。流水线无视这条 skip，节点保持 done。
			note := label + "已经做完，你标的 skip 没有生效——做完的事不能再「不做」；要推倒重做用 redo，不想让它出现在计划里就把它从 nodes 里去掉。"
			ops = append(ops, planOp{Kind: planOpSkip, NodeID: id, Title: spec.Title, State: ActionPlanNodeDone, Note: note})
			notes = append(notes, note)
		case spec.Skip:
			ops = append(ops, planOp{Kind: planOpSkip, NodeID: id, Title: spec.Title, State: ActionPlanNodeSkipped})
		case old.State == ActionPlanNodeFailed || old.State == ActionPlanNodeSkipped:
			ops = append(ops, planOp{Kind: planOpCarryRetry, NodeID: id, Title: spec.Title, State: ActionPlanNodePending})
		default:
			op := planOp{Kind: planOpKeep, NodeID: id, Title: spec.Title, State: old.State}
			if contractChanged(old, spec) {
				op.Kind = planOpModify
				if old.State == ActionPlanNodeDone || old.State == ActionPlanNodeSkipped {
					// 终态步骤的合同冻结：流水线原样保留旧合同。
					op.Note = label + "已经" + terminalStateWord(old.State) + "，合同冻结：你改的目标 / 验收标准 / 动作面 / 依赖没有生效。要按新合同重做就把它的 redo 置为 true。"
					notes = append(notes, op.Note)
				}
			}
			ops = append(ops, op)
		}
	}
	for _, node := range current {
		if _, listed := proposed[node.ID]; listed {
			continue
		}
		if node.State != ActionPlanNodeDispatching && node.State != ActionPlanNodeRunning {
			continue
		}
		note := stepLabel(order, node, leadPlanNodeSpec{}) + "还在跑，你这一版没有排进它，云鸢已把它原样接回计划（不能把一个在跑的步骤抹掉）。要停掉它就把它列进来并标 skip。"
		ops = append(ops, planOp{Kind: planOpRetainInFlight, NodeID: node.ID, Title: node.Title, State: node.State, Note: note})
		notes = append(notes, note)
	}
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].NodeID < ops[j].NodeID })
	_ = keepExistingTitles
	return ops, notes
}

func stepLabel(order map[string]int, old ActionPlanNode, spec leadPlanNodeSpec) string {
	title := strings.TrimSpace(old.Title)
	if title == "" {
		title = strings.TrimSpace(spec.Title)
	}
	if title == "" {
		title = strings.TrimSpace(old.ID)
	}
	if n, known := order[old.ID]; known && n > 0 {
		return "第 " + strconv.Itoa(n) + " 步「" + title + "」"
	}
	return "步骤「" + title + "」"
}

func terminalStateWord(state string) string {
	if state == ActionPlanNodeSkipped {
		return "跳过"
	}
	return "做完"
}

// contractChanged 回答领队有没有改这一步的合同（目标 / 验收标准 / 动作面 / 依赖）。
func contractChanged(old ActionPlanNode, spec leadPlanNodeSpec) bool {
	if strings.TrimSpace(old.Objective) != strings.TrimSpace(spec.Objective) {
		return true
	}
	if !stringSliceEqual(old.AcceptanceCriteria, spec.AcceptanceCriteria) ||
		!stringSliceEqual(old.DependsOn, spec.DependsOn) {
		return true
	}
	return !stringSliceEqual(old.ActionScopes, spec.ActionScopes)
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(a[i]) != strings.TrimSpace(b[i]) {
			return false
		}
	}
	return true
}

// renderHarnessIgnoredOps 把上一版被纠正的指令说给领队听，让它这一轮别再原样重复。
func renderHarnessIgnoredOps(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	var builder strings.Builder
	builder.WriteString("## 上一版安排里没有生效的指令\n\n")
	builder.WriteString("云鸢按规矩纠正了下面这几条；结果没有改，但你这一轮要知道它们为什么没生效，别原样再写一遍：\n")
	for _, note := range notes {
		builder.WriteString("- " + note + "\n")
	}
	builder.WriteString("\n")
	return builder.String()
}
