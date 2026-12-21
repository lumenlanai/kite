package relay

// 领队提示词的渲染。
//
// 🔴 这些函数此前与状态机同在 orchestrator_harness.go 里，约一千行提示词文本夹在派发、对账、评估之间。
// 提示词是给模型读的话，状态机是给机器跑的规则；两者放在一个文件里，改一句话要翻四千行。
// 这里只搬家不改语义：每一段文本一字未动。真正把行动状态机从 package main 里拆出去登记为后续调整。

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/leadplan"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// harnessTaskKindVocabulary 收集这份快照里用户写过的全部类别词，去重后按出现顺序排好。
//
// 这份词表是领队标类别时**唯一**能选的取值集合。不给它，领队就会自己
// 编一个近义词（用户写「长周期完整规划」，它写「规划类」），编出来的词与用户的词对不上，
// 匹配一次都不会命中——看起来标了，实际等于没标。
func harnessTaskKindVocabulary(snapshot ActionResourceSnapshot) []string {
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, target := range snapshot.Targets {
		for _, list := range [][]string{target.SuitedFor, target.AvoidFor} {
			for _, kind := range list {
				word := strings.TrimSpace(kind)
				if word == "" {
					continue
				}
				if !looksLikeTaskKindWord(word) {
					// 整句话不是类别词。
					//
					// 用户常常把「说明」写进「擅长」栏（生产实况：「只要不是太复杂的任务
					// 都能胜任」）。把它列进词表，领队就会照着契约「原样挑一个」，
					// 于是那句话被存进这一步的任务类别里——库里那一列从此不是类别，是原话。
					// 它照旧参与「擅长 / 避免」的匹配（taskKindListed 不受影响），
					// 只是不作为可选的类别词摊给领队。
					continue
				}
				key := strings.ToLower(word)
				if _, duplicate := seen[key]; duplicate {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, word)
			}
		}
	}
	return out
}

// looksLikeTaskKindWord 判断一条「擅长 / 避免」是不是**一个类别词**。
//
// 只看形状：太长的、带句读的，是用户写给自己看的一句话，不是一个可选项。
func normalizeActionTaskKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" || !looksLikeTaskKindWord(kind) {
		return ""
	}
	return kind
}

func looksLikeTaskKindWord(word string) bool {
	if utf8.RuneCountInString(word) > maxTaskKindWordRunes {
		return false
	}
	return !strings.ContainsAny(word, "。，；！？.;!?\n")
}

// renderHarnessTaskKindVocabulary 把词表写成给领队看的那一段。
//
// 用户一个词都没写时**什么都不说**：凭空要求领队标类别，只会得到它自己编的词——
// 而没有任何一台机器配了「擅长 / 避免」时，那个词标了也没有用武之地。
func renderHarnessTaskKindVocabulary(snapshot ActionResourceSnapshot) string {
	words := harnessTaskKindVocabulary(snapshot)
	if len(words) == 0 {
		return ""
	}
	return "这些机器上写过的任务类别：" + strings.Join(words, "、") + "。\n" +
		"给每一步标 taskKind 时**只能从这几个词里原样挑一个**（这是用户自己的说法），" +
		"不要自己发明近义词；没有合适的就留空——留空不影响这一步被派出去。\n"
}

// renderHarnessFieldNotes 把上一轮的现场速记摆给这一轮的领队。
//
// 🔴 措辞很重要：它是**起点**不是**结论**。写成「这些已经确认过了」会让领队不再核实，
// 而现场是会变的；写成「仅供参考」它又会全部重查一遍，等于没记。
// 所以说清楚两件事：这是你自己上一轮写的、会变的东西仍要现场看。
func renderHarnessFieldNotes(project ActionProject) string {
	notes := strings.TrimSpace(project.FieldNotes)
	if notes == "" {
		// 还没有速记（第一轮）：这一段整个不出现，不摆一个空壳。
		return ""
	}
	return "\n上一轮你给自己留的现场速记（你自己写的，作为起点而不是结论——" +
		"会变的东西（分支 HEAD、文件内容、谁在忙）这一轮仍要现场看；" +
		"发现哪条不对就在这一轮的 fieldNotes 里改掉它）：\n" + notes + "\n"
}

func (a *App) renderInitialPlanPrompt(
	ctx context.Context,
	owner string,
	project ActionProject,
	userMessages []DecisionInboxEvent,
) (string, error) {
	opNotes, err := a.persistedPlanOpNotes(ctx, owner, project.ID)
	if err != nil {
		return "", err
	}
	var builder strings.Builder
	// 这里原先写着「不要自己动手做事」——那是在**阉割领队**。
	//
	// 那句话的实际后果是领队**不去看现场**：不读目录、不查文件、不核实目标机上有什么，
	// 全凭这份提示词里的几行字拟计划。2026-08-23 实际运行验证：它把工作区 /home/you/Projects
	// 的节点派给了一台 macOS，那台机器上根本没有这个路径。它不是选错了，是没有被允许去看。
	// 信息面不全还不让它调研，等于要求它编——编出来的计划就是垃圾计划。
	//
	// 顺带的第二个后果：不跑命令就没有 command_execution 事件，界面上那行进度
	// 从第 1 秒到第 180 秒一个字都不会变（真机核实见）。
	//
	// 现在只保留那条真正的红线：**不许自己派活**（relay 是唯一派发者，架构基线），
	// 而它由「不给任何派发工具」兜住，不靠提示词。
	builder.WriteString("你是这次行动的领队，任务是**把目标拆成一份可执行的计划**。\n\n")
	builder.WriteString("拟计划之前，**该看的先看清楚**：读代码、翻目录、查文件、跑命令，")
	builder.WriteString("要用什么手段自己判断。一份靠猜写出来的计划会让后面每一步都跑偏，")
	builder.WriteString("宁可多花一分钟把现场核实清楚。\n\n")
	// 但要有个尽头——2026-09-03 生产实拍：领队在规划期把两个仓库的
	// 代码通读了一遍（一次 411 秒、另一场 869 秒，rollout 里全是逐段读源码），
	// 而每一步的执行体随后还要在自己那个目录里从头看一遍。一场 10 分钟的活跑了 1 小时，
	// 领队调用占掉一半以上的时间。
	builder.WriteString("🔴 但**核实到「拆得出计划」为止就够了**：每一步要做的调研是" +
		"那一步执行体的活，它会在自己的工作目录里从头看一遍。你先替它做一遍，" +
		"这场行动就为同一件事付两次钱，而且你的结论到不了它手上——它拿到的是任务书，" +
		"不是你的笔记。\n" +
		"判据只有一条：你现在缺的这条信息，是**决定怎么拆**要用的，" +
		"还是**做那一步**要用的？前者现在去查；后者写进那一步的 objective，让它自己查。\n\n")
	builder.WriteString("唯一不要做的是**替系统把活派出去**：你只产出计划，")
	builder.WriteString("具体由谁执行、什么时候执行，云鸢按你的计划安排。\n\n")
	builder.WriteString(harnessLeadToolsLine(project))
	fmt.Fprintf(&builder, "行动名称：%s\n目标：%s\n", project.Title, project.Objective)
	builder.WriteString(harnessWorkspaceLine(project))
	builder.WriteString(renderHistoricalCallerSkill(project.CallerSkill))
	builder.WriteString(harnessContractLine(project))
	builder.WriteString("\n")
	// 还没开工时说的话也要读到：那时候一个字都还没跑，它该直接影响首版计划。
	// 结清放在调用成功之后（见 requestInitialActionPlan）——渲染一次提示词不等于领队真的读到了。
	builder.WriteString(renderHarnessUserMessages(userMessages))
	// 用户此前定下的口径一直算数。重拆走的也是这份提示词，
	// 而重拆恰恰是「上一轮的约束最容易丢」的那一刻。
	builder.WriteString(renderHarnessStandingConstraints(
		a.standingActionUserMessages(ctx, owner, project), userMessages,
	))
	builder.WriteString(renderHarnessFieldNotes(project))
	builder.WriteString(renderHarnessIgnoredOps(opNotes))
	builder.WriteString(a.renderHarnessTargets(ctx, owner, project))
	builder.WriteString(a.renderHarnessMethodology(project))
	builder.WriteString(leadplan.OutputInstructions(leadInitialPlanSchema))
	builder.WriteString("\n\n几条要求：\n")
	// 不用派活也是一种成立的安排，而且它必须能就地收尾。
	// 不写这一条，领队会为了凑出「至少一个节点」而派一件本不必派的活。
	// 顶层 title 是**这场行动的名字**，与每一步的名字是两回事：
	// 不写这一条，领队多半会照抄用户原话的开头，那正是这一版要修掉的样子。
	builder.WriteString("- 顶层 title 是这场行动的名字：16 字以内、一眼认得出这是哪件事" +
		"（例：「修记忆整理没反应」）。它是名字不是摘要，别写背景与路径，也别照抄用户原话；\n")
	builder.WriteString("- summary 是给用户看的那段话：先说这件事要几步、大概用几台机器，再说为什么这么安排；\n")
	// 「不派活」要它**显式声明**，不能只看 summary 有没有字。
	// 领队连着几次形状失败后会退化成一句开场白（实拍：「正在读取适用规程并核实…」），
	// 那时 nodes=[] + summary 非空同样成立，于是一场什么都没做的行动被判「完成」并推送给用户。
	builder.WriteString("- 如果这件事根本不需要派活（你自己已经把答案给全了），nodes 给空数组 []，" +
		"同时把 noWorkNeeded 置为 true、把完整答复写进 answer——" +
		"这场行动会就此结束，不会再有任何一步被执行，answer 就是交给用户的全部产出；\n")
	// 调研阶段就已经得出结论时，不要再为了走流程派活。
	//
	// 2026-08-28 生产实拍：领队在规划阶段就已经查到那条缺陷 17 天前被 154e21b 修掉了，
	// 却仍然派了 3 个节点、跑了 43 分钟，三份报告说的都是同一件它早就知道的事。
	builder.WriteString("- 你在拟计划时查到的东西是**算数的**：如果调研已经把答案定死了" +
		"（比如「这件事早就做完了」「这个前提不成立」），就照上一条收尾，" +
		"不要为了让计划看起来完整而派几步去重新确认一遍你已经知道的事；\n")
	builder.WriteString("- 反过来说：只要这件事还需要有人去做，就**不要**置 noWorkNeeded，" +
		"哪怕你此刻还没看完——把它拆成节点派出去。" +
		"「我正在读…」「我将按规程…」这类还没有结论的话不是答复，不能拿它收尾；\n")
	builder.WriteString("- 每个节点是一件能独立交付的事，写清它做完是什么样（acceptanceCriteria）；\n")
	// 并发能力一直都在，领队从来不知道。
	//
	// 2026-08-28 生产实拍（行动 ap_4bfc3dd7）：八步排成一条完美的线性链
	// n1←n2←…←n8，concurrencySafe 全部 false，并发额度 4 整整闲置 1 小时 23 分。
	// 调度器本身是对的（actionPlanBatch 会把就绪且都标 true 的步骤成批派出去）——
	// schema 里这两个字段此前一个字的说明都没有，领队只好按最保守的方式排。
	builder.WriteString("- **能同时跑的步骤不要串成一条直线**：dependsOn 只填真的有先后的" +
		"（后一步要读前一步的产出、基于它的提交、拿它的结论），互不相干的步骤留空数组让它们一起跑；" +
		"彼此不碰同一批文件的，把 concurrencySafe 标 true。" +
		"用户给了并发额度，一条直线会让它整个闲置——同样的活要多花几倍时间；\n")
	builder.WriteString(harnessWorkspaceConcurrencyLine())
	// 阶段 ≠ 节点。
	//
	// 方法论的六个阶段是**必须走到的检查项**，不是必须拆开的节点边界。此前没说这句话，
	// 领队照着阶段一一对应地拆——2026-08-26 行动 ap_852718c8 实测：一件「建分支、commit、
	// push、开 PR」的机械活被拆成 5 步、起了 11 次调用、97 分钟，真正干活约 24 分钟。
	// 其余花在编排、复核，以及**每个节点各自重新读一遍现场**上。
	builder.WriteString("- 方法论的阶段是必须走到的**检查项**，不是必须拆开的节点边界：" +
		"多个阶段可以落在同一个节点里，由一个执行体在同一份上下文里一口气做完；\n")
	builder.WriteString("- 机械、可逆、事实明确的活（建分支、提交、推分支、开 PR 这类）" +
		"**就拆一个节点**——每多拆一步，就多一次会话启动和一次现场重读，" +
		"而它们读到的是同一份现场；\n")
	// 「一步能有多大」有硬上界，得让领队知道。
	//
	// 2026-08-28 生产实拍：一步「补界面与真人交接」要改 6 个文件、新增 4 个，
	// 执行体撞满 30 分钟被收割、**一份报告都没交**，30 分钟的活全丢。领队不是拆错了，
	// 是它从来不知道有这个预算——上面那几句还一直在劝它「别拆太细」。
	builder.WriteString(harnessWorkerBudgetLine())
	builder.WriteString("- 该拆的时候照拆：不同工作区、必须换执行方、" +
		"前一步的产出决定后一步该做什么、或者其中一步会动到 " +
		"release / production / credentials / destructive——这些都是真的要分开；\n")
	// 名字与正文分开写：把限定语写进名字，八步计划在界面上会长得一模一样。
	builder.WriteString("- title 是这一步的名字：16 字以内、一眼认得出（例：「复现回执缺陷」「独立验证修复」）；" +
		"背景、条件、路径写进 objective，别写进名字；\n")
	builder.WriteString("- 能同时做的节点标 concurrencySafe=true；必须排队做的标 false；\n")
	builder.WriteString(harnessDelegationJudgementLines())
	// 动作面要照实标。领队标漏了这一步会在派发前被拒（并说清缺哪一项），
	// 那仍然比派出去跑完一小时才发现做不成便宜——但它更该在这里就标对。
	builder.WriteString(harnessScopeRequirementLines(a.textOverlay))
	builder.WriteString("- dependsOn 只能指向同一份计划里的节点，且不能成环；\n")
	builder.WriteString(harnessTargetRequirementLines())
	return builder.String(), nil
}

// harnessWorkspaceConcurrencyLine 把并发的**物理约束**说给领队听。
//
// 🔴 E1 告诉了领队「你有多少并发额度」，没告诉它「并发在物理上受什么约束」——
// 于是它签的并发是一张兑不了现的空头支票。2026-08-29 生产实况：三个
// `concurrencySafe=1 / deps=[]` 的节点排成串行，额度 4、实际吞吐 1，
// 因为它们的工作区都是同一个目录，而工作区是 capacity=1 的独占资源。
//
// 调度那一头已经改成「撞上就排队、不再每 20 秒建一张单又作废」（B1/B2），
// 但排队仍然是排队：领队要知道这件事，才拟得出真的能并行的计划。
func harnessWorkspaceConcurrencyLine() string {
	return "- **同一台机器上的同一个目录，一次只允许一步在动**：这是物理约束，" +
		"标了 concurrencySafe=true 也不会让两步在同一个目录里同时跑——它们会排队，" +
		"**不要为了让同目录工作排队而给互不依赖的节点添加 dependsOn**，工作区锁会自己排队；" +
		"dependsOn 只表示后一步确实要读取前一步的产出或结论。" +
		"用户的并发额度在那段时间里闲着。所以想让几步真的并行，" +
		"要么把它们派到**不同机器**上，要么在它们各自的 objective 里写清" +
		"**各用哪个独立工作目录**（例如从当前仓库 `git worktree add` 各开一个，用完自己收）；" +
		"要独占 git 索引的（提交、切分支、rebase）标 concurrencySafe=false；\n"
}

// harnessDelegationJudgementLines 是「这一步该不该派出去」的两条判断。
//
// 两份提示词都要带（首版安排与中途评估），由 TestEveryPlanPromptCarriesDelegationJudgement 钉死。
//
// 🔴 A6 的判据是**写不写文件**，不是任务大不大。用户 2026-08-29 提的是「小任务让领队直接做完，
// 杀鸡用牛刀」——方向成立，但「小」是模糊的，而改代码的小任务领队做不了（它没有写权限，
// 这个档不能松）。写不写文件这条线是硬的，且正好压在领队既有的能力边界上。
//
// 🔴 A5 说的是另一件事：**这活现在做不了**。那一场里 `attachment-implement` 用最贵的一档
// （opus[1m]·xhigh）派出去，执行体到现场才发现仓内零对象存储契约——它的处置是对的
// （拒绝交一个点了会失败的上传 UI，把该拍板的问题原样交回来），但这次撞墙用掉了一次
// 最贵的调用，而结论是「这活现在不能做」。这种活该在拟计划时就识别出来，排成问人。
func harnessDelegationJudgementLines() string {
	return "- **只读的活你自己这一轮做完，别排成节点**：每个节点都要如实填 writesFiles" +
		"（这一步会不会新建 / 修改 / 删除文件，提交、切分支、打 tag 也算）。" +
		"纯读代码、翻目录、跑只读命令、只是核实一件事、只产出结论的，填 false——" +
		"而填 false 的步骤不该出现在计划里：你有读代码、翻目录、跑只读命令的权限，" +
		"拟这份计划时本来就在读同一个仓库。为它派一个执行体，等于让另一个人从零重新" +
		"认识一遍现场再把结论讲给你听，那一次调用的钱、时间和「它看到的和你看到的不一样」" +
		"的风险全是白付的。把结论直接写进 summary（或 answer）。" +
		"唯一的例外是**独立审查**：它只读，但独立性就是它的目的，把它并回你自己" +
		"等于写计划的人给自己打分——那种步骤把 independentReview 置为 true，照常派出去；\n" +
		"- **前提不在的活不要派出去撞墙**：一件事如果缺的是「有人先拍板」" +
		"（仓里根本没有那条契约 / 没有那个通道 / 要用户先选一个方向 / 要先拿到凭据），" +
		"派谁去都做不成——执行体会花掉一整份预算，然后把同一个问题原样交回来。" +
		"这种情况用 request_user_decision 直接把该拍板的问题交给用户，" +
		"并且这一版计划里**不要**为它排执行节点；等用户答复了再排。" +
		"判据不是这件事大不大，而是**它依赖的东西在不在**；\n"
}

// harnessWorkerBudgetLine 告诉领队一步活的时间上界。
//
// 两份提示词都要带（首版安排与中途评估），由 TestEveryPlanPromptCarriesWorkerBudget 钉死：
// 只挂一处的话，重拆出来的那一版又会写出超预算的步骤—— A2 刚在动作面那一段
// 踩过同一个坑。
func harnessWorkerBudgetLine() string {
	return "- 每一步有 " + harnessWorkerBudgetText() + " 的执行预算" +
		"（要求思考深度 high 的步骤是 " + unattendedBudgetText("high") +
		"，xhigh 是 " + unattendedBudgetText("xhigh") + "），超了会被当场收割：" +
		"它被收割前最后说的那段话会原样收成报告交给你（正文最前面钉着「这是被收割时留下的」），" +
		"**但没说出来的进展、没提交的改动都不会被回收**。" +
		"所以要按「一个执行体能在这个预算内做完并交回报告」来定一步的体量：" +
		"要改十来个文件、要跑长测试、要边查边写的活，拆成几步；" +
		"拿不准时宁可让这一步小一点——小一步做完了是进展，大一步超时了是零。\n"
}

// harnessScopeRequirementLines 是**动作面怎么标**这一段的提示词。
//
// 单独拎出来是为了能被钉住：这几句话的取舍是 A1/E3 花了两场真行动才换来的，
// 改动它等于改动「什么活能无人值守地跑」，不该在一大段 builder 里被顺手改掉。
func harnessScopeRequirementLines(o sessiontools.TextOverlay) string {
	var b strings.Builder
	b.WriteString("- 每一步都要在 actionScopes 里照实说明它会动到什么" +
		"（readOnly / workspaceWrite / vcsPush / release / production / credentials / destructive）；" +
		"后四项是要人拍板的事，标了这一步就不会无人值守地跑；\n")
	// 只讲漏标的代价会把领队推向「宁可多标」，而多标同样有代价。
	// 两边的代价都要讲，并把最容易标错的那条边界直接给出来。
	b.WriteString("- 标这四项要准，两个方向都有代价：漏标会让这一步派出去之后撞墙；" +
		"多标会让这一步停下来等人，而人不一定在；\n")
	// 这一段在 A6 的基础上**改了口径**：关键变更不再是死路。
	//
	// 那时后四项任一被标上就是派发前硬拒，所以提示词只能说「别把它排成执行节点」。
	// 2026-09-03 owner 撞到了这条规则的反面：「如果我想让 AI 帮我发布呢？那咋整？」
	// 现在它是一条**授权流程**——停下来问用户，批准之后由领队亲自做。
	//
	// 依赖链那条警告仍然成立、也仍然重要（2026-08-28 实拍：n1 标了 destructive，
	// n3…n13 顺次依赖它，第一步停住 13 个节点一个都动不了），只是原因从「被硬拒」
	// 变成了「在等人点头」。
	b.WriteString("- 标了后四项的那一步**不会无人值守地跑**：云鸢会停下来向用户请求授权。" +
		"用户批准之后，那一步由**你自己**去做（不会派给执行体，因为执行体那一档是你临时挑的，" +
		"而你是用户在设置里定下来的）；用户拒绝，那一步就算没做成，你要重新安排或收口；\n")
	b.WriteString("- 所以它挡住的是**这一步**，而依赖它的每一步都会跟着等：" +
		"千万别把它标在链条的头几步上。除非用户明确要求「帮我发布 / 帮我上生产」这类事，" +
		"否则优先走这两条出路——① 把这一步拆成不需要关键动作面的做法；" +
		"② 把它写成一份交接说明作为前一步的产出交给用户（要他做什么、按什么顺序、怎么验），" +
		"计划里剩下的步骤安排成不依赖它也能推进；\n")
	b.WriteString("- 最容易标错的是 credentials，记住这条界：" +
		"用这台机器上**已经配好**的凭据干活（用现成 git/SSH 凭据 push、用已登录的 gh 开 PR）" +
		"算 vcsPush，**不算 credentials**；只有要去**获取、更换、写入**凭据，" +
		"或者要用户当场提供新凭据，才算 credentials；\n")
	// 生态连接（文档应用 / 项目管理应用 / 验收应用…）的工具面**只给领队**，执行体没有。
	// 那是刻意的取舍（调研属于规划），但前提是领队自己把读到的事实写进工单——
	// 2026-08-27 ap_63b8855f 实证：领队把「先重读这 5 篇文档核对版本」写进了节点任务书，
	// 执行体没有那个工具面，卡在这条前置门上停手，整件活一步没做。
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.harness.read_access", agenttext.P{
		"detail": o.Unit("eco.rt.harness.eco_reads", nil),
	}) +
		"要它照着某份文档干活，就把文档里的事实（含 documentId@version 和判据原文）" +
		"直接写进那一步的 objective，不要让它自己去读——它没有那个工具，只会卡在那里；\n")
	return b.String()
}

// harnessWorkerBudgetText 把单步执行预算说成人话。两处提示词共用同一个说法，
// 免得一处改了另一处还在说旧的数。
func harnessWorkerBudgetText() string {
	return unattendedBudgetText("")
}

// harnessTargetRequirementLines 是两份提示词共用的「这一步交给谁」那几条要求。
//
// 每个节点都要有推荐目标。留空此前是允许的，代价在生产上兑现过一次：
// 领队因为清单当时是空的而把八个节点的目标全留空，第一步派发时无从选起，当场判「未完成」。
// 现在云鸢会在派发时补齐留空的目标，但「谁来做」本就是计划的一部分——
// 用户要能在计划里就看见这一步打算交给谁，而不是等派完了才知道。
func harnessTargetRequirementLines() string {
	return "- 每个节点都要在 recommendedTargets 里写上打算交给谁（至少一个），" +
		"可以再给 fallbackTargets 作备选；两者都只能从上面列出的目标里选；\n" +
		"- 只能从“当前有效的执行目标”中选择；不在清单里的机器或智能体不得写入计划。" +
		"云鸢会在真正派发前再次检查，并只按计划中声明的 fallback 降级。\n" +
		// 用户在机器上写的那句自然语言（「要求调用模型：opus」「这台只适合完整
		// 的任务实现」）就在上面的目标清单里，用（说明：…）标着。云鸢**不认识**各家的模型标识，
		// 所以这一步只能由领队做：读懂那句话，把结论填进这个节点的 model / effort。
		"- 目标清单里的（擅长：…）（避免：…）（说明：…）是用户对那台机器的交代，请照着挑目标；" +
		"说明里写了该用哪个模型、想多深时，把它填进这一步的 model / effort（照原话写，不要改写成别家的叫法）；" +
		"没写要求就留空，留空表示按那台机器的默认跑。\n" +
		// 允许升配，但把「什么时候该换」说死。
		//
		// 🔴 2026-08-25 生产实况：一件要读六篇文档、核对整仓的活被整块派给一台设成
		// gpt-5.6-luna（快模型）的 codex，连着两轮被同一个理由打回。领队不是选错了——
		// 此前这份提示词只让它「转译用户那句话」，清单里也看不到还有 sol 可换。
		//
		// 🔴 「只能从清单里挑」是硬约束：模型标识各家互不通用，猜一个近似写法会被目标 CLI
		// 当场拒掉（真机推翻过一次）。所以给的是真实清单，不是让它发挥。
		"- 上一版里被你打回过的那一步，或者这一步明显重于目标机的默认档位时，" +
		"可以在 model / effort 里为它升配：**只能从该目标那一行列出的可换清单里原样挑一个**，" +
		"清单里没列出来的写法一律不要写；换了要在 summary 里说明为什么换。\n" +
		agenttext.T(agenttext.ZH, "runtime.harness.model_refill", nil) +
		"- 这些活默认没有人在旁边看着：不要指望中途有人回答问题或点确认。" +
		"确实需要真人守在终端边上的那一步（只有这种时候）才把 attended 设成 true。\n" +
		// 工作区在目标机上不存在 = 派过去当场作废（2026-08-23 实际运行验证：
		// Linux 路径派给 macOS）。这条要说在前面，具体怎么核实由 harnessLeadToolsLine
		// 按「这一家有没有工具面」分别交代——没有工具的家绝不催它去用工具。
		"- 目标机上没有本行动工作区的那一台，派过去会当场作废：路径在不同机器上未必存在，" +
		"拿不准就先核实再选。\n"
}

// renderHarnessUserMessages 把用户中途说的话带给领队。
func renderHarnessUserMessages(messages []DecisionInboxEvent) string {
	if len(messages) == 0 {
		return ""
	}
	var builder strings.Builder
	builder.WriteString("用户中途说的话（请在这一版计划里回应它，或说明为什么不采纳）：\n")
	for _, event := range messages {
		fmt.Fprintf(&builder, "- %s\n", strings.TrimSpace(event.Payload.Text))
	}
	builder.WriteString("\n")
	return builder.String()
}

// renderHarnessStandingConstraints 把用户此前定下的口径原样摆给领队。
//
// 与 renderHarnessUserMessages 分成两段是刻意的：那一段是「这一轮新说的，请回应它」，
// 这一段是「之前说过、一直算数的」。合成一段会让领队分不出哪句是新指令，
// 每一轮都去重新回应一遍旧话。已经在上一段里出现的不重复列。
func renderHarnessStandingConstraints(standing, fresh []DecisionInboxEvent) string {
	if len(standing) == 0 {
		return ""
	}
	skip := make(map[uint64]struct{}, len(fresh))
	for _, event := range fresh {
		skip[event.Seq] = struct{}{}
	}
	var builder strings.Builder
	for _, event := range standing {
		if _, dup := skip[event.Seq]; dup {
			continue
		}
		if builder.Len() == 0 {
			builder.WriteString("用户此前对这场行动定下的交代（**一直算数**，" +
				"这一版计划同样要守住；确实做不到就在 summary 里说明为什么）：\n")
		}
		fmt.Fprintf(&builder, "- %s\n", strings.TrimSpace(event.Payload.Text))
	}
	if builder.Len() > 0 {
		builder.WriteString("\n")
	}
	return builder.String()
}

// renderHarnessTargets 把当前真的能用的目标列给领队。
//
// 🔴 机器与智能体的当前占用是**硬边界**：领队不能选一个已经满额或离线的目标。
// 与其让它选完再被拒，不如一开始就只给它能选的。
// renderHarnessTargets 告诉领队这件事可以派给谁。
//
// 「此刻在忙」不等于「这个目标不行」。此前这里一刀切按 `Reason != ""` 过滤，
// 而 Reason 里混着两类完全不同的事：机器上没装这一家、被调度策略禁用（这个目标真的不行），
// 与并发已满、额度到阈值、起动冷却、刚掉线（此刻不行、待会儿就行）。
//
// 后者足以让整张清单当场变空——而清单空了之后没有任何东西接住它。2026-08-20 生产实测：
// 账号并发额度正满着时，领队收到一份空清单，于是在第一版计划里写下「当前可用执行目标清单为空，
// 因此所有节点暂不预绑机器，云鸢需在派发时补齐目标」；七个节点一个候选都没有，
// 第一步派发时无从选起、当场被判「未完成」，一张工单都没产生。而用户同一时刻在界面上看到的是
// 「3 台在线 · 可用智能体 5 项」——两边说的不是同一件事。
//
// 计划是对**接下来**的安排，不是对此刻的快照：在忙的目标照列，注明它得排队。
func (a *App) renderHarnessTargets(
	ctx context.Context,
	owner string,
	project ActionProject,
) string {
	snapshot, err := a.buildActionResourceSnapshot(ctx, owner, project)
	if err != nil {
		// 读不到快照是暂时状况，不是「没有目标」。说清楚这一点，
		// 否则领队会据此把每个节点的目标留空——那正是上面那场事故的开头。
		return "执行目标清单此刻读不出来（暂时状况，不代表没有机器可用）。" +
			"请照常按「这一步该谁做」写 recommendedTargets，云鸢会在派发时按当时的在线与名额情况决议。\n"
	}
	return renderHarnessTargetLines(snapshot) + a.renderHarnessWorkspaces(ctx, owner, project)
}

// renderHarnessWorkspaces 告诉领队**这一步可以在哪个目录里干活**。
//
// 仅在 objective 写一个目录不会改变工单的工作区。不同电脑上的本地路径也不一定相同，
// 因此这里列出可选择的工作区，让领队在计划中用代码项目标识指定目标。
//
// 与目标清单同一条「发现 vs 核实」的判据：领队不知道这个字段能填什么，就永远不会去查。
func (a *App) renderHarnessWorkspaces(
	ctx context.Context,
	owner string,
	project ActionProject,
) string {
	var builder strings.Builder
	defaultWorkspace := strings.TrimSpace(project.OrchestratorSnapshot.Workspace)
	if defaultWorkspace != "" {
		fmt.Fprintf(&builder,
			"\n这场行动默认的工作目录：%s（在 %s 上）。步骤不填 codeProjectId 就用它。\n",
			defaultWorkspace, project.OrchestratorSnapshot.MachineID)
	}
	if a.codeProjects == nil {
		return builder.String()
	}
	projects, err := a.codeProjects.ListProjects(ctx, owner)
	if err != nil || len(projects) == 0 {
		return builder.String()
	}
	lines := make([]string, 0, len(projects))
	for _, codeProject := range projects {
		if len(lines) >= maxHarnessWorkspaceEntries {
			break
		}
		workspaces, wsErr := a.codeProjects.ListWorkspaces(ctx, owner, codeProject.ID)
		if wsErr != nil || len(workspaces) == 0 {
			// 一个还没在任何机器上登记过路径的项目，填了它这一步也派不出去。
			continue
		}
		places := make([]string, 0, len(workspaces))
		for _, ws := range workspaces {
			if len(places) >= maxHarnessWorkspaceMachines {
				break
			}
			places = append(places, ws.MachineID+" 上 "+ws.Path)
		}
		lines = append(lines, "- "+codeProject.ID+" · "+codeProject.DisplayName+"："+
			strings.Join(places, "；"))
	}
	if len(lines) == 0 {
		return builder.String()
	}
	builder.WriteString("这个账号登记过的工作目录（codeProjectId · 项目 → 各机器上的路径）：\n")
	builder.WriteString(strings.Join(lines, "\n"))
	builder.WriteString("\n要让某一步在**别的仓库**里干活，就给那一步填上它的 codeProjectId——" +
		"写在 objective 里没有任何效果，执行体照旧会被放进默认目录。" +
		"同一个 id 在每台机器上各自对应它本地的路径，跨机的步骤也照填不误。" +
		"清单里没有你要的那个仓库，说明这些设备上还没登记过它：**不要硬写一个 id**" +
		"（那一步会派不出去），在 objective 里说清需要用户先登记。\n")
	return builder.String()
}

// renderHarnessTargetLines 把一份资源快照写成给领队看的目标清单。
//
// 与取快照分开，是为了让「哪些目标该出现在清单里」能被直接断言——那正是出过事的那一处。
func renderHarnessTargetLines(snapshot ActionResourceSnapshot) string {
	// **此刻在忙不等于这个目标不行**——这条纪律 就立过，
	// 却被这一行 effectiveActionScope 抵消了：它把带原因的目标整个剔除，
	// 于是「额度到阈值」「并发满了」这类临时状况会让一个目标从清单上凭空消失。
	//
	// 2026-09-03 生产实撞：同一场行动规划期看到 3 个目标，评估期只剩 1 个，
	// 领队据此写下「旧笔记中的 macOS 机器当前不在有效目标清单内，不得选用」，
	// 改派、降配——而那台机器好好的，只是那一刻在忙。
	//
	// 现在分三类：能派的照列；**等一等就行**的照列并注明在等什么；
	// 真的不行的（被策略挡着、没装、交不回结果）不列——列了它也选不了。
	var ready []string
	for _, target := range snapshot.Targets {
		if !target.Online || !target.Installed {
			continue
		}
		if target.Reason != "" && !harnessListableWhenBusy(target.Reason) {
			continue
		}
		line := harnessTargetLine(target)
		if target.Reason != "" {
			line = strings.TrimSuffix(line, "\n") +
				"（此刻在排队：" + harnessTransientReasonText(target.Reason) + "，可以照常选，云鸢会等）\n"
		}
		ready = append(ready, line)
	}
	if len(ready) == 0 {
		return "当前没有符合全部行动硬门的执行目标；云鸢会在排班、在线、额度或名额变化后重新评估。\n"
	}
	var builder strings.Builder
	builder.WriteString("当前有效的执行目标（machineId / agent）：\n")
	builder.WriteString(strings.Join(ready, ""))
	// 用户写过的类别词表接在清单后面：领队标 taskKind 时只能从这里挑。
	builder.WriteString(renderHarnessTaskKindVocabulary(snapshot))
	return builder.String()
}

// harnessTransientReasonText 把「等一等就行」的原因说成领队看得懂的一句话。
//
// 🔴 它给的是**领队**看的话，不是用户界面的文案（那一层按码查表，见 relay 只回码的红线）。
func harnessTransientReasonText(reason string) string {
	if dispatchConcurrencyReason(reason) {
		return "并发名额此刻占满"
	}
	switch reason {
	case ActionDispatchQuotaThreshold:
		return "用量到了用户设的阈值"
	case ActionDispatchQuotaStale, ActionDispatchQuotaUnavailable:
		return "用量读不到"
	case ActionDispatchCooldown:
		return "刚起过一个，在冷却"
	case ActionDispatchOutsideSchedule:
		return "不在用户设的时段内"
	case ActionDispatchMachineOffline:
		return "刚掉线"
	case ActionDispatchWorkspaceBusy:
		return "目录被这场行动的另一步占着"
	}
	return "暂时不可派"
}

// harnessTargetLine 把一个目标写成清单里的一行。
//
// 这一行**刻意只有寻址位与用户自己写的话**：machineId / agent 是派发
// 认目标用的，擅长 / 避免 / 说明是用户对那台机器的交代。主机名、平台、目录里有什么、
// 装了哪些家——那些是**领队要用时自己去查的**（list_machines / check_workspace），
// 不预先摊在这里。
//
// 为什么不摊开：清单是每一次拟计划都要读一遍的东西，把机群的全部事实塞进去，等于让领队
// 每次都为它并不需要的信息付上下文；而真正需要核实的那一台，一次查询就问到了、还是最新的。
func harnessTargetLine(target ActionResourceTargetSnapshot) string {
	var line strings.Builder
	fmt.Fprintf(&line, "- %s / %s", target.MachineID, target.Agent)
	if len(target.SuitedFor) > 0 {
		fmt.Fprintf(&line, "（擅长：%s）", strings.Join(target.SuitedFor, "、"))
	}
	if len(target.AvoidFor) > 0 {
		fmt.Fprintf(&line, "（避免：%s）", strings.Join(target.AvoidFor, "、"))
	}
	if strings.TrimSpace(target.RoutingNotes) != "" {
		fmt.Fprintf(&line, "（说明：%s）", strings.TrimSpace(target.RoutingNotes))
	}
	// 这台机器上这一家**默认按什么跑**也要写出来。
	//
	// 它不是「机群事实」那一类可以按需去查的东西——领队查不到它（没有工具能问），
	// 而它直接决定这一步会由什么样的模型来做。2026-08-25 实况：用户把 ubuntu/codex 设成
	// gpt-5.6-luna（快模型）并在说明里写「需要拆的够细」，领队看不见前半句，
	// 于是把一件要读六篇文档、核对整仓的活整块派了过去。
	//
	// 只报事实、不替它决定：拆细、改派、还是在节点上覆盖，是领队的判断。
	model := strings.TrimSpace(target.Model)
	effort := strings.TrimSpace(target.Effort)
	modelText := harnessModelText(target, model)
	switch {
	case model != "" && effort != "":
		fmt.Fprintf(&line, "（默认按 %s 跑 · 思考深度 %s）", modelText, effort)
	case model != "":
		fmt.Fprintf(&line, "（默认按 %s 跑）", modelText)
	case effort != "":
		fmt.Fprintf(&line, "（默认思考深度 %s）", effort)
	}
	// agent 参数矩阵：这台机器上这一家**还能换成什么**。
	//
	// 为什么这一份要摊开，而机群事实可以按需查（那条纪律）：
	// 差别在**核实 vs 发现**。工作区在不在那台机器上，是核实——领队心里已经有这个问题，
	// 给它工具就够；这台上的 codex 除了 luna 还能不能用 sol，是**发现**——不摊开，
	// 它根本不会想到「还有得换」这件事存在，也就永远不会去查。
	// 指定不了模型的那几家**不列可换清单**。
	//
	// 2026-09-03 生产实撞：opencode 那时没有已核实的 `--model` 写法，daemon 一个参数都不传，
	// 而这份清单照样给领队列了 8 个「可换模型」——它换了一个，实跑还是那家自己的默认。
	// 列一个换了不生效的选项，比不列更糟：领队据它做判断，用户据它读账。
	//
	// 那一家现在有写法了（本机核实进表），但这条纪律是通用的：能力表说没有，就别列。
	if wire.HeadlessModelSupported(target.Agent) {
		writeHarnessOptionList(&line, "模型", model, target.AvailableModels, func(value string) string { return harnessModelText(target, value) })
	}
	writeHarnessOptionList(&line, "思考深度", effort, target.AvailableEfforts, nil)
	// 接不了只读的活，要在清单上就说。
	//
	// 同样是「发现 vs 核实」：领队不知道这条规则存在，就永远不会绕开它。2026-09-03 生产上
	// 一个只读审查节点被连着三轮派给同一家，每轮 3 秒失败、中间各垫一次几分钟的评估——
	// 它做的是同一个选择，因为没有任何地方告诉过它这一档接不了这种活。
	if !agentCanTakeReadOnlyWork(target.Agent, target.caps) {
		line.WriteString("（接不了只读的活：这一家在只读档下会拒掉每一条命令，" +
			"只读的步骤别派给它）")
	}
	line.WriteString("\n")
	return line.String()
}

// harnessModelText 把一个模型写成「原值（显示名）」：原值留给领队回填，显示名是转述给用户时用的名字。
// 显示名与原值相同（没有更好的名字）时只写一份。
func harnessModelText(target ActionResourceTargetSnapshot, model string) string {
	name := modelShownName(target.Agent, model, target.ModelLabels)
	if name == "" || name == model {
		return model
	}
	return model + "（" + name + "）"
}

// writeHarnessOptionList 写「可换 X：…」那一段：默认那个已经在上一句说过，这里只列它之外的。
// text 把一项写成清单里的样子（模型写成「原值（显示名）」）；为空时原样写。
func writeHarnessOptionList(line *strings.Builder, label, current string, available []string, text func(string) string) {
	rest := make([]string, 0, len(available))
	for _, value := range available {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || trimmed == current {
			continue
		}
		if text != nil {
			trimmed = text(trimmed)
		}
		rest = append(rest, trimmed)
	}
	if len(rest) == 0 {
		return
	}
	verb := "可换"
	if current == "" {
		// 没有默认值时，整份清单都是「可选」——说成「可换」等于暗示有个默认在。
		verb = "可选"
	}
	if len(rest) <= maxHarnessOptionListEntries {
		fmt.Fprintf(line, "（%s%s：%s）", verb, label, strings.Join(rest, "、"))
		return
	}
	fmt.Fprintf(line, "（%s%s：%s，另有 %d 个未列出）",
		verb, label, strings.Join(rest[:maxHarnessOptionListEntries], "、"),
		len(rest)-maxHarnessOptionListEntries)
}

// harnessLeadToolsLine 告诉领队它手上有哪些查询工具。
//
// 🔴 **有工具才提工具**。这一家的一次性调用挂不挂得上工具面，判据在 wire 那张共享表里，
// daemon 注入时读的是同一张——两边各写一张的下场是「提示词让它用工具、进程里根本没有工具」：
// 领队会去找一个不存在的东西，找不到就把「我没有这个工具」当成一次失败写进输出。
//
// 为什么是工具而不是把事实摊进提示词：机群里有哪些机器、那台是什么平台、某个目录在不在它上面，
// 全是**按需**才需要的。预先摊开，领队每拟一次计划都要为并不需要的信息付上下文，
// 而真要核实的那一台反而是过时快照；给它工具，它要用时问一句，答案还是最新的。
func harnessLeadToolsLine(project ActionProject) string {
	if !wire.HeadlessToolsSupported(project.OrchestratorSnapshot.Agent) {
		return ""
	}
	// 给的是**能直接调的那个名字**，不是简称。
	//
	// DisplayName 生成可直接调用的完整工具名，领队无需在每次唤醒时重新查找。
	return "手上有几件查的工具，按需要用（下面就是可以直接调用的名字，不必再去清单里找）：\n" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.e0c59ba020", map[string]any{"tool_list_machines": sessiontools.DisplayName("list_machines")}) +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.458e745882", map[string]any{"tool_check_workspace": sessiontools.DisplayName("check_workspace")}) +
		"选目标之前拿不准就问一句，目录不存在的机器派过去会当场作废；\n" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.ef99138c5f", map[string]any{"tool_lookup_workspace": sessiontools.DisplayName("lookup_workspace"), "tool_list_workspaces": sessiontools.DisplayName("list_workspaces")}) +
		"某个项目记在哪台机器的哪个目录，或者现场看设备上真实有哪些仓库；\n" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.f2224f7305", map[string]any{"tool_check_host": sessiontools.DisplayName("check_host")}) +
		"有哪些容器在跑」——你自己的命令跑在沙箱里，看不到宿主上的进程与端口；" +
		"凡是核实「残留进程 / 端口 / 容器」都用它，别把「沙箱里看不见」写成「不存在」。\n" +
		"这些都是只读的。派活不用你操心——你只出计划，云鸢按计划安排。\n\n"
}

// harnessWorkspaceLine 告诉领队这场行动在哪个目录里做事。
//
// 整段领队提示词里**从头到尾没出现过工作区**——领队既不知道它是什么，
// 也不知道有「这个路径必须在目标机上存在」这条约束。于是它按机器名挑目标，挑中一台
// 目录结构完全不同的机器，第一步就废掉。约束不写出来，就等于要求它猜。
func harnessWorkspaceLine(project ActionProject) string {
	workspace := strings.TrimSpace(project.OrchestratorSnapshot.Workspace)
	if workspace == "" {
		return ""
	}
	return "工作区：" + workspace + "（这场行动的每一步都在这个目录里做。" +
		"它在不同机器上未必存在——macOS 与 Linux 的目录结构本来就不一样，" +
		"所以选目标时要看清清单里那台机器的平台与标注。）\n"
}

// harnessContractLine 说明这次行动的上下文以哪一版为准。
//
// 🔴 措辞必须**中立**：契约引用可能来自任何一家走通用委托面的产品，写死某一家会把领队往
// 错误的信息源上带（去翻一个这次根本没参与的系统）。只说「以本次给出的引用为准」。
func harnessContractLine(project ActionProject) string {
	if emptyActionContextRef(project.ContractRef) {
		return "本行动由用户从云鸢直接发起；项目名称与目标正文是本次内置合同，没有外部契约文档引用。\n"
	}
	return fmt.Sprintf(
		"契约引用：%s/%s@%d（由发起本次行动的产品给出）。上下文一律以该引用的这一版本为准。\n",
		project.ContractRef.ProjectID, project.ContractRef.DocumentID, project.ContractRef.Version,
	)
}

// renderHarnessMethodology 把项目固定方法论**整包**交给领队。
//
// 🔴 只给一个引用号（provider/id@version）等于没给：headless 领队没有工具面可以去把它取回来，
// 拿到一串标识符它既读不到阶段划分，也读不到执行要求与升级判据——方法论就此在编排环节失效。
// 执行侧一直是给整包的（renderWorkerMethodologyPrompt），领队这边不该更少。
func (a *App) renderHarnessMethodology(project ActionProject) string {
	ref := project.OrchestratorSnapshot.MethodologyRef
	if ref.ID == "" {
		return ""
	}
	pack, err := a.resolveProjectMethodology(project)
	if err != nil {
		// 取不到就退回引用号：说少了好过说错了。
		return fmt.Sprintf("\n本次沿用的方法论：%s/%s@%s。\n", ref.Provider, ref.ID, ref.Version)
	}
	return "\n" + renderLeadMethodologyPrompt(ref, pack) + "\n"
}

func (a *App) persistedPlanOpNotes(ctx context.Context, owner, projectID string) ([]string, error) {
	plan, _, _, err := a.actionRuntime.GetActionPlan(ctx, owner, projectID, 0)
	if err != nil {
		return nil, err
	}
	return plan.OpNotes, nil
}

func renderHistoricalCallerSkill(skill string) string {
	skill = strings.TrimSpace(skill)
	if skill == "" {
		return ""
	}
	return agenttext.T(agenttext.ZH, "d1.caller_skill.start", nil) + skill +
		"\n</caller-skill>\n" + agenttext.T(agenttext.ZH, "d1.caller_skill.instructions", nil)
}
