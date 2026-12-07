package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	kitids "github.com/lumenlanai/kite/kit/ids"
)

// 计划是一等对象。
//
// 在此之前代码里没有任何计划对象：`kite_update_action_plan` 只是「往项目里加一张工单」，
// 「计划」两个字在那里不是实体。于是一次调用造一个工单，目标与验收当场钉死不可改——
// 领队想调整就只能再造一张，改了什么、为什么改，没有任何地方说得出来。
//
// 现在：
//   - 计划有**修订链**。每次领队评估后的调整产生一个新修订，旧修订原样留着可读；
//   - 节点带「是否可并发 / 推荐智能体 / 降级智能体 / 依赖 / 验收标准」；
//   - 工单降为「计划节点的一次执行实例」：一个节点可以有多次执行（重试、换降级目标各是一张新工单），
//     工单本身仍然不可改派——改派的语义是「为同一节点新建一张工单」。
//
// 🔴 验收标准在本版**只作提示文本与领队评估判据**，不做成可机验的证据义务（拍板事项 3）：
// 机验证据属质检面，跨产品契约尚未就绪，现在硬做等于替别人定契约。

var errActionPlanInvalid = errors.New("invalid action plan")

// 计划修订的由来。它决定界面怎么讲这一版是怎么来的，也让「改了什么」有地方落。
const (
	ActionPlanOriginInitial    = "initial"
	ActionPlanOriginEvaluation = "evaluation"
	ActionPlanOriginUser       = "user"
)

// 计划节点的生命周期。它与工单状态是两件事：节点是「计划里的这一步」，
// 工单是「这一步的某一次执行」。一步失败重试，节点仍是同一个节点。
const (
	ActionPlanNodePending     = "pending"
	ActionPlanNodeDispatching = "dispatching"
	ActionPlanNodeRunning     = "running"
	ActionPlanNodeDone        = "done"
	ActionPlanNodeFailed      = "failed"
	ActionPlanNodeSkipped     = "skipped"
)

// ActionPlanTarget 是节点的一个候选执行目标。
//
// 🔴 目标从**建单时钉死**改为**派发时决议**：节点持有推荐与降级候选，工单在创建那一刻
// 才从候选里定下唯一目标并写死。工单不可改派这条不变量一个字没动——变的是「决议发生在哪一步」。
type ActionPlanTarget = ext.ActionPlanTarget

type ActionPlan = ext.ActionPlan

const (
	// ActionPlanNoWorkNotNeeded：领队看完认为这件事**不用派活**，答案就在它那段话里。
	// 这是一份成立的安排，只是零个节点——按「跑完了」结算。
	ActionPlanNoWorkNotNeeded = "not_needed"
	// ActionPlanNoWorkCannotPlan：领队**规划不出可派发的节点**——没有合法目标、
	// 硬约束把候选全排除掉、要动的东西无人值守拿不到。活一件都没做，
	// 必须落一个用户一眼看得出「没做成」的终态。
	ActionPlanNoWorkCannotPlan = "cannot_plan"
)

// validActionPlanNoWorkReason 报告这是不是词表里认得出的零节点来由。
// 空串合法：那是「这份计划有节点」的常态，存量计划全部如此。
func validActionPlanNoWorkReason(reason string) bool {
	switch reason {
	case "", ActionPlanNoWorkNotNeeded, ActionPlanNoWorkCannotPlan:
		return true
	}
	return false
}

type ActionPlanNode = ext.ActionPlanNode

// ActionPlanRepo 是计划与节点的持久化边界。
type ActionPlanRepo interface {
	// SaveActionPlanRevision 原子写入一个新修订（计划头 + 全部节点）。
	// expectedRevision 是调用方读到的当前修订号，0 表示「这是第一版」——并发修订因此不会互相覆盖。
	SaveActionPlanRevision(
		ctx context.Context,
		plan ActionPlan,
		nodes []ActionPlanNode,
		expectedRevision uint64,
	) (ActionPlan, []ActionPlanNode, error)
	// GetActionPlan 读某一版；revision=0 读最新。
	GetActionPlan(
		ctx context.Context,
		owner, projectID string,
		revision uint64,
	) (ActionPlan, []ActionPlanNode, bool, error)
	// ListActionPlansPresence 报出**这几场行动**里哪些已经有安排了。
	//
	// 🔴 列表要能如实区分「已经在跑某几步」和「还在安排」，而这一条不能靠逐个项目各查一次计划——
	// 一个账号有上百场行动时那就是上百次查询。一次查回全部，调用方自己取差集。
	//
	// projectIDs 是**候选集**，不是全部：只有「在跑、还没有安排」才可能被标上那三个字，
	// 而一个用了很久的账号里，绝大多数行动早已进历史。不收窄的话，这一次查询要把几百场
	// 已经结束的行动的计划一并读回来，只为了判断眼下这两三场——扫的行数与账号年龄成正比，
	// 而答案与它无关。空候选集直接回空表，一次查询都不发。
	ListActionPlansPresence(
		ctx context.Context,
		owner string,
		projectIDs []string,
	) (map[string]bool, error)
	// ListActionPlanRevisions 按修订号倒序列出修订链（不含节点）。
	ListActionPlanRevisions(
		ctx context.Context,
		owner, projectID string,
		limit int,
	) ([]ActionPlan, error)
	// UpdateActionPlanNodeState 只改**最新修订**上那一行的执行状态。
	//
	// 按节点迁移表（actionPlanNodeTransitionAllowed）把关：不合法的迁移回 errActionPlanInvalid。
	// workOrderID 非空时把节点指向那张单；空串**不解绑**（历史指针留着），要解绑用 ResetActionPlanNode。
	UpdateActionPlanNodeState(
		ctx context.Context,
		owner, projectID, nodeID, state, workOrderID string,
		now time.Time,
	) (ActionPlanNode, error)
	// ResetActionPlanNode 把最新修订上的这一步放回待办并**解绑**它的工单。
	//
	// 用户要求重试那一步、派发失败收回未派出的单，走的都是它：此前它们用 UpdateActionPlanNodeState
	// 传空串「解绑」，而两版仓储对空串的语义都是「保留原指针」——节点写着 pending 却仍指着一张
	// 终态旧单，下一轮对账就按旧单把它翻回去。
	ResetActionPlanNode(
		ctx context.Context,
		owner, projectID, nodeID string,
		now time.Time,
	) (ActionPlanNode, error)
}

func validActionPlanOrigin(origin string) bool {
	switch origin {
	case ActionPlanOriginInitial, ActionPlanOriginEvaluation, ActionPlanOriginUser:
		return true
	default:
		return false
	}
}

func validActionPlanNodeState(state string) bool {
	switch state {
	case ActionPlanNodePending, ActionPlanNodeDispatching, ActionPlanNodeRunning,
		ActionPlanNodeDone, ActionPlanNodeFailed, ActionPlanNodeSkipped:
		return true
	default:
		return false
	}
}

func actionPlanNodeTerminal(state string) bool {
	switch state {
	case ActionPlanNodeDone, ActionPlanNodeFailed, ActionPlanNodeSkipped:
		return true
	default:
		return false
	}
}

func normalizeActionPlanTargets(targets []ActionPlanTarget) ([]ActionPlanTarget, bool) {
	if len(targets) > 16 {
		return nil, false
	}
	out := make([]ActionPlanTarget, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		target.MachineID = strings.TrimSpace(target.MachineID)
		target.Agent = strings.TrimSpace(target.Agent)
		if !kitids.ValidOpaqueID(target.MachineID, 256) || !kitids.ValidOpaqueID(target.Agent, 128) {
			return nil, false
		}
		key := target.MachineID + "\x00" + target.Agent
		if _, duplicate := seen[key]; duplicate {
			return nil, false
		}
		seen[key] = struct{}{}
		out = append(out, target)
	}
	return out, true
}

func normalizeActionPlan(plan *ActionPlan) bool {
	plan.Owner = strings.TrimSpace(plan.Owner)
	plan.ProjectID = strings.TrimSpace(plan.ProjectID)
	plan.Objective = strings.TrimSpace(plan.Objective)
	plan.Origin = strings.TrimSpace(plan.Origin)
	plan.OriginDetail = strings.TrimSpace(plan.OriginDetail)
	plan.NoWorkReason = strings.TrimSpace(plan.NoWorkReason)
	return kitids.ValidOpaqueID(plan.Owner, 191) &&
		kitids.ValidOpaqueID(plan.ProjectID, 64) &&
		validActionText(plan.Objective, 8192, true) &&
		validActionPlanOrigin(plan.Origin) &&
		validActionPlanNoWorkReason(plan.NoWorkReason) &&
		validActionText(plan.OriginDetail, 4096, false)
}

func normalizeActionPlanNodes(
	owner, projectID string,
	nodes []ActionPlanNode,
) ([]ActionPlanNode, bool) {
	// 零个节点是一份合法的安排：领队看完之后认为不用派活、
	// 答案就在计划说明里，这场行动就此完成，一张工单都不产生。
	//
	// 「一份空计划会不会把在跑的活抹掉」那道门不在存储层，在领队产出的校验上：只有**第一版**
	// （以及用户点名要求的重拆）允许空，中途评估仍然必须给出节点——见 validateLeadPlan
	// 与 validateInitialLeadPlan。这里只管形状。
	if len(nodes) > 256 {
		return nil, false
	}
	ids := make(map[string]struct{}, len(nodes))
	out := make([]ActionPlanNode, 0, len(nodes))
	for _, node := range nodes {
		node.Owner = owner
		node.ProjectID = projectID
		node.ID = strings.TrimSpace(node.ID)
		node.Title = strings.TrimSpace(node.Title)
		node.Objective = strings.TrimSpace(node.Objective)
		node.State = strings.TrimSpace(node.State)
		node.WorkOrderID = strings.TrimSpace(node.WorkOrderID)
		if node.State == "" {
			node.State = ActionPlanNodePending
		}
		if node.Title == "" {
			node.Title = actionPlanNodeFallbackTitle(node.Objective)
		}
		// 任务类别与设置面共用同一把尺（normalizeTaskKind / validTaskKind）：
		// 设置里存得进去的词，派发时就该认得出，不能一边宽一边严。
		//
		// 不合法就**就地丢掉**，不把整份计划判无效。领队是个模型，
		// 它可能把两个词用逗号连起来写。为这个把整份计划拒收，等于让一场行动因为一个可有可无的
		// 调度提示而永远开不了工——而这个字段的语义本来就允许留空（= 不参与匹配）。
		node.TaskKind = normalizeTaskKind(node.TaskKind)
		if node.TaskKind != "" && !validTaskKind(node.TaskKind) {
			node.TaskKind = ""
		}
		if !kitids.ValidOpaqueID(node.ID, 64) ||
			!validActionText(node.Title, maxActionPlanNodeTitleRunes, true) ||
			!validActionText(node.Objective, 8192, true) ||
			!validActionPlanNodeState(node.State) ||
			(node.WorkOrderID != "" && !kitids.ValidOpaqueID(node.WorkOrderID, 64)) {
			return nil, false
		}
		if _, duplicate := ids[node.ID]; duplicate {
			return nil, false
		}
		ids[node.ID] = struct{}{}
		var ok bool
		// 验收标准在本版只作提示文本与领队评估判据，不做成可机验的证据义务（拍板事项 3）。
		if node.AcceptanceCriteria, ok = normalizeStringSet(node.AcceptanceCriteria, 32, 2048); !ok {
			return nil, false
		}
		if node.DependsOn, ok = normalizeStringSet(node.DependsOn, 32, 64); !ok {
			return nil, false
		}
		if node.RecommendedTargets, ok = normalizeActionPlanTargets(node.RecommendedTargets); !ok {
			return nil, false
		}
		if node.FallbackTargets, ok = normalizeActionPlanTargets(node.FallbackTargets); !ok {
			return nil, false
		}
		out = append(out, node)
	}
	// 依赖必须指向同一份计划里的节点，且不许自指——一条指向外面的依赖会让这一步永远等不到。
	for _, node := range out {
		for _, dependency := range node.DependsOn {
			if dependency == node.ID {
				return nil, false
			}
			if _, exists := ids[dependency]; !exists {
				return nil, false
			}
		}
	}
	if actionPlanHasCycle(out) {
		return nil, false
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, true
}

// actionPlanHasCycle 报告依赖里有没有环。有环的计划一步都跑不动，
// 而它看起来只是「大家都在等」——不在写入时拒掉，就要靠人去猜。
// maxActionPlanNodeTitleRunes 是步骤名的落库上界。
//
// 它比「一眼认得出」需要的长度宽一些：名字写长了要能存进去（存不进去 = 整份计划落不了库 =
// 行动停摆，见 truncateLeadText 那段），显示上的取舍交给界面。
const maxActionPlanNodeTitleRunes = 120

// actionPlanNodeFallbackTitle 在领队没起名时，从正文里截一句出来当名字。
//
// 只截**首行**：正文第二段起是背景与验收细节，截进来只会得到半句无关的话。
func actionPlanNodeFallbackTitle(objective string) string {
	line := strings.TrimSpace(objective)
	if index := strings.IndexAny(line, "\n\r"); index >= 0 {
		line = strings.TrimSpace(line[:index])
	}
	const fallbackRunes = 24
	runes := []rune(line)
	if len(runes) > fallbackRunes {
		line = strings.TrimSpace(string(runes[:fallbackRunes])) + "…"
	}
	if line == "" {
		return "这一步"
	}
	return line
}

func actionPlanHasCycle(nodes []ActionPlanNode) bool {
	dependencies := make(map[string][]string, len(nodes))
	for _, node := range nodes {
		dependencies[node.ID] = node.DependsOn
	}
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make(map[string]int, len(nodes))
	var walk func(id string) bool
	walk = func(id string) bool {
		switch state[id] {
		case visiting:
			return true
		case done:
			return false
		}
		state[id] = visiting
		for _, dependency := range dependencies[id] {
			if walk(dependency) {
				return true
			}
		}
		state[id] = done
		return false
	}
	for _, node := range nodes {
		if walk(node.ID) {
			return true
		}
	}
	return false
}

// actionPlanProgress 是完成度 n/N：n 只数真正做完的，失败与跳过不算做完。
func actionPlanProgress(nodes []ActionPlanNode) (done, total int) {
	for _, node := range nodes {
		total++
		if node.State == ActionPlanNodeDone {
			done++
		}
	}
	return done, total
}

// actionPlanNodeOrder 给每个节点算出它在界面上的步骤序号（从 1 起）。
//
// 规则与控制台完全一致（`ActionCenterView` 的 planBatches）：先按依赖深度分批——深度 0 是
// 不等任何人的那些，深度 k 是「要等深度 k-1 做完」的那些——批内保持计划里的原序。
//
// 序号必须与用户看到的那一份同源。调用方把「第 3 步开始了」转给
// 用户之后，用户回到云鸢网页上看到的也得是第 3 步；两处各排各的，等于给了两套编号。
func actionPlanNodeOrder(nodes []ActionPlanNode) map[string]int {
	byID := make(map[string]ActionPlanNode, len(nodes))
	for _, node := range nodes {
		byID[node.ID] = node
	}
	depth := make(map[string]int, len(nodes))
	var resolve func(id string, visiting map[string]bool) int
	resolve = func(id string, visiting map[string]bool) int {
		if value, cached := depth[id]; cached {
			return value
		}
		// 环在建计划时就被拒了；这里只是不让递归停不下来。
		if visiting[id] {
			return 0
		}
		visiting[id] = true
		value := 0
		for _, dependency := range byID[id].DependsOn {
			if _, known := byID[dependency]; !known {
				continue
			}
			if candidate := resolve(dependency, visiting) + 1; candidate > value {
				value = candidate
			}
		}
		delete(visiting, id)
		depth[id] = value
		return value
	}
	positions := make([]int, 0, len(nodes))
	for index, node := range nodes {
		resolve(node.ID, map[string]bool{})
		positions = append(positions, index)
	}
	sort.SliceStable(positions, func(a, b int) bool {
		return depth[nodes[positions[a]].ID] < depth[nodes[positions[b]].ID]
	})
	out := make(map[string]int, len(nodes))
	for rank, index := range positions {
		out[nodes[index].ID] = rank + 1
	}
	return out
}

// carryActionPlanNodeState 把上一版的执行状态继承到新修订的同名节点上。
//
// 🔴 不继承就等于每次修订把已经做完的事重做一遍。修订改的是**计划**，不是已经发生的事实。
// redo 是领队点名要重做的节点 id。它是「打回」这条指令的唯一载体——
// 领队改标题、改 objective、在 summary 里写「打回」都不算，只有这一份名单算。
// keepExistingTitles 说明这一版是不是**领队自己的又一轮评估**。
//
// 领队每一轮都会重新想一遍名字，而做的还是同一件事——那些改名对用户只是噪声，要挡住。
// 但用户点「换个方式办」时不一样：他明确要求换一种做法，这一版的步骤名理应跟着变，
// 锁住反而让界面显示一个过时的名字，看起来像没换。所以那条路传 false。
func carryActionPlanNodeState(
	previous, next []ActionPlanNode, redo map[string]bool, keepExistingTitles bool,
) []ActionPlanNode {
	before := make(map[string]ActionPlanNode, len(previous))
	listed := make(map[string]struct{}, len(next))
	for _, node := range next {
		listed[node.ID] = struct{}{}
	}
	byObjective := make(map[string]ActionPlanNode, len(previous))
	for _, node := range previous {
		before[node.ID] = node
		// 🔴 节点标识由领队自己起，改一次名就等于一个全新节点——已经做完的活会被重做一遍。
		// 目标文本是第二把锁：名字变了但要做的事没变时，仍然认得出这一步已经做过。
		//
		// 第二把锁只在**改名**时才开：旧节点自己还在这一版里的话，
		// 同一段目标文本对应的是另一个新节点，不是改名——此前它会把新节点直接判成「已做完」，
		// 还指向旧节点那张工单，于是一个节点绑着别的节点的单，仓储回写从此对不上它。
		if _, stillListed := listed[node.ID]; node.State == ActionPlanNodeDone && !stillListed {
			byObjective[strings.TrimSpace(node.Objective)] = node
		}
	}
	out := make([]ActionPlanNode, 0, len(next))
	for _, node := range next {
		old, found := before[node.ID]
		if !found {
			old, found = byObjective[strings.TrimSpace(node.Objective)]
		}
		if found {
			// 做完的事默认不重做——**除非领队点名要它重做**。
			//
			// 失败与跳过则**放开**：领队把这一步重新排进计划，那就是它要求重做的意思。
			// 无条件继承会让「重做」这条指令永远落不了地——节点从此定在失败上，
			// 而计划里明明还写着它。
			//
			// 🔴 done 曾经是「唯一无条件继承的状态」，理由是防止领队改个名字就把做完的活
			// 重跑一遍。但收尾轮的意义恰恰是**看完做完的结果再判定它合不合格**：
			// 2026-08-28 实际运行验证，领队写「本版打回 n4/n5/n7/n8」而八步全绿判完成。
			// 所以这里认的不是名字变没变，而是领队有没有**显式**把这一步列进 redo。
			switch {
			case redo[node.ID]:
				node.State = ActionPlanNodePending
				node.WorkOrderID = ""
			case old.State == ActionPlanNodeFailed || old.State == ActionPlanNodeSkipped:
				node.State = ActionPlanNodePending
				node.WorkOrderID = ""
			default:
				node.State = old.State
				node.WorkOrderID = old.WorkOrderID
			}
			node.CreatedAt = old.CreatedAt
			// 已经在计划里的那一步，**名字不跟着改**。
			//
			// 用户在界面上按名字认这几步。同一件事换个说法，对他没有任何新信息，
			// 只多出一行「第 N 步改为…」——2026-09-04 实际运行验证（ap_3616312c），
			// 两步在四版计划里各被改名三次（「逐条清理任务分支 → 清理已合并分支 →
			// 逐条清理任务分支」），每一版都在界面上多两行噪声，而做的始终是同一件事。
			//
			// 例外是 redo：那一步要推倒重做，objective 会写清这次补什么，
			// 名字跟着变才对得上。上一版的名字为空时也让新的进来（补上总比空着好）。
			if keepExistingTitles && !redo[node.ID] && strings.TrimSpace(old.Title) != "" {
				node.Title = old.Title
			}
			// 已经做完 / 跳过的步骤，合同**冻结**：动作面、依赖、目标、验收标准
			// 都按做的时候算。领队每一版重写一遍已完成节点的动作面（2026-09-05：给两个已完成
			// 节点加 destructive）改变不了任何已经发生的事，只会把它们推回待评估队列、
			// 让界面多出几行「改为」。要推倒重做的走 redo，那时才按新合同来。
			if !redo[node.ID] && (old.State == ActionPlanNodeDone || old.State == ActionPlanNodeSkipped) {
				node.ActionScopes = old.ActionScopes
				node.DependsOn = old.DependsOn
				node.Objective = old.Objective
				node.AcceptanceCriteria = old.AcceptanceCriteria
				if strings.TrimSpace(old.Title) != "" {
					node.Title = old.Title
				}
			}
		}
		out = append(out, node)
	}
	return out
}

// inFlightSkipOrders 列出「领队点名跳过、而此刻还在跑 / 派发中」的那些工单——
// 它们要被当成「取消这一步」收掉，否则节点写着已跳过、执行体还在机器上干活。
func inFlightSkipOrders(current []ActionPlanNode, skip map[string]bool) []string {
	if len(skip) == 0 {
		return nil
	}
	out := make([]string, 0, 2)
	for _, node := range current {
		if !skip[node.ID] || node.WorkOrderID == "" {
			continue
		}
		if node.State == ActionPlanNodeRunning || node.State == ActionPlanNodeDispatching {
			out = append(out, node.WorkOrderID)
		}
	}
	return out
}

// retainInFlightActionPlanNodes 把「已经派出去、还没到终态」的步骤接回新一版计划。
//
// 重拆允许领队交回一份空计划（它看完之后认为不用派活）。这在**一步都
// 还没派出去**时是成立的；可只要已经有节点在跑，把它们从计划里抹掉就是一次静默的吞：
// 新一版零个节点 → 推进那一步按「计划跑完了」就地结算成已完成，而执行体还在目标机上跑、
// 工单还挂着。界面上这场行动已经进了历史，活却没人再管，用户也永远等不到它的结论。
//
// 处理方式与「换个方式办」的其余部分同一条语义（见 action_arrangement_api.go 顶部）：
// **改判在执行开始之前是无损的，已经派出去的照旧**——不杀在跑的那一步，也不把它从计划里
// 抹掉。领队少排的是那些还没派出去的步骤，那正是「重新拆一次」该有的效果。
//
// 接回来的节点清掉 dependsOn：它已经派出去了，依赖早已不再决定它什么时候开始，而那些依赖
// 多半指向这一版已经不存在的节点——留着会让整份计划因为「依赖指向计划外的节点」存不进去。
func retainInFlightActionPlanNodes(previous, next []ActionPlanNode) []ActionPlanNode {
	if len(previous) == 0 {
		return next
	}
	planned := make(map[string]struct{}, len(next))
	for _, node := range next {
		planned[node.ID] = struct{}{}
	}
	out := next
	for _, node := range previous {
		if node.State != ActionPlanNodeDispatching && node.State != ActionPlanNodeRunning {
			continue
		}
		if _, found := planned[node.ID]; found {
			continue
		}
		node.DependsOn = nil
		out = append(out, node)
	}
	return out
}
