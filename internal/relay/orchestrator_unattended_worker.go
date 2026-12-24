package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 无人值守执行体使用有界的非交互调用；需要用户介入的工作仍使用交互式会话。

const (
	// unattendedExecPrefix 是无人值守执行的标识前缀。
	//
	// 它落在工单的 SessionID 字段上，用来把工作报告绑回这一次执行。前缀刻意与会话的 `s_`
	// 区分开：**这不是一个会话**，界面上查不到、也不该被当成会话去恢复或接管。
	//
	// 前缀本身已提进 wire 契约（界面要据它收起「进终端 / 看回放」两个入口）：
	// 这里只保留本包的叫法，取值以 wire 为准，不再各写一份。
	unattendedExecPrefix = wire.UnattendedExecPrefix

	// unattendedWorkerTimeout 是单次无人值守执行的默认预算。
	//
	// 它比领队（180s）宽得多：领队只读上下文产出一份计划，执行体要真把一件活干完。
	// 但它仍是**有界**的——无人值守最怕的就是「没有终点」，卡住必须有一个说得清的时刻
	// 变成失败，而不是永远在跑。
	unattendedWorkerTimeout = 30 * time.Minute

	// maxUnattendedSummaryRunes 是没有结构化结果时，摘要从原始输出里截取的长度。
	//
	// 2000 太小，而且截断从前是**静默**的。
	//
	// 2026-08-24 连跑三轮第一轮：执行体交回一份逐条核对的报告——先给「不一致」结论、
	// 再逐项列差异，格式完全符合验收标准。relay 把它截在第 2000 字（列到一半，断在
	// 「deepseek-harn」），领队读到的是残篇，于是判不达标、要求返工；第二次尝试交回的
	// 报告更长，又被截在同一个地方，又判不达标——两次用尽，行动停下等人。
	// **一场本该跑通的行动，是被我们截报告截失败的。**
	//
	// 落库字段是 TEXT（64KB），2000 从来不是数据库的约束，是我们自己定的。这里放宽到
	// 8000：足够放下一份逐条核对的报告，又不至于在多节点评估时把领队的上下文撑爆
	//（一次评估会把这一批所有报告都摆进提示词）。
	//
	// 更要紧的是超出时**要说出来**（见 truncateWorkReportSummary）：领队据残篇裁决还情有可原，
	// 据残篇却以为看到了全部，那是我们没说实话。
	maxUnattendedSummaryRunes = 8000
)

// unattendedWorkerLaunch 是一次无人值守执行的全部输入。
//
// 它在 claim 拿到、工单已进 dispatching 之后构造：到这一步为止的准入（机器归属、agent
// scope、工作区 jail、额度、并发、冷却、资源认领）与 PTY 路径**逐条相同**，本类型不重复
// 也不放宽任何一条。
type unattendedWorkerLaunch struct {
	Project         ActionProject
	Order           WorkOrder
	Claim           ResourceClaim
	Prompt          string
	Title           string
	DelegatedTaskID string
	AppID           string
	// PermissionMode 是这次执行的放行档（headless 词表：readOnly / workspaceWrite / fullAccess）。
	PermissionMode string
}

// unattendedStartInput 是分流点交给无人值守路径的全部上下文。
//
// 它刻意与 attended 分支共用同一批已解析好的事实（工单、认领、资源计划、方法论包），
// 而不是自己再解析一遍——同一件活在两条承载上必须依据完全相同的输入，否则「换个承载
// 行为就变了」会成为最难查的一类差异。
type unattendedStartInput struct {
	caller      actionCaller
	order       WorkOrder
	claim       ResourceClaim
	plan        WorkOrderResourcePlan
	prompt      string
	readOnly    bool
	methodology ManagementMethodologyPack
	options     actionWorkerSessionOptions
	// rework 是上一次被要求返工的理由（空 = 这是第一次做）。
	//
	// 🔴 一次性调用的执行体没有记忆，也读不到收件箱。不把理由带进任务书，它就会照着
	// 同一份任务书再做一遍、交回同一份报告、被同一个理由再打回来——两次真实调用的订阅额度
	// 就这么烧掉，而什么都没有变。
	rework string
	// approvedCritical 是**这一步已经拿到用户批准**的那几项关键变更。
	//
	// 🔴 它由派发闸放行那一刻填上，不是领队声明的、也不是调用方传的：只有闸知道
	// 「问过、批过、没用过、且由领队亲自做」四条都成立。任务书据它做两件事——
	// 明说这一步已获批，并把对应的那几条红线**减掉**。
	approvedCritical []string
	// previousOutput 是**上一次交回的报告正文**（空 = 没有或读不到）。
	//
	// 🔴 只给返工理由是不够的。2026-09-03 生产实撞：返工的执行体为了找回自己上一轮的原始
	// 产出，直接 `cd ~/.claude/projects/…` 用 python 解析**用户本机的会话记录 jsonl**——
	// 那个目录里不只有它上一轮的记录，还有用户在那个仓库的全部会话。
	// 它不是越界成瘾，是我们没把它自己的产出交给它，而它需要那份东西才能「针对性补齐」。
	previousOutput string
	// previousTimedOut / previousTail 是**上一次尝试跑满预算被收割**这个事实，以及它被收割前
	// 最后说的话（空 = 上一次不是这样结束的）。
	//
	// 🔴 被收割的那一次多半真干了不少活，工作区里留着半成品。不把这个事实带进任务书，
	// 下一次就会从头再来、再撞同一个预算——两次预算烧掉，进展是零。
	previousTimedOut bool
	previousTail     string
	// upstreamReports 是**这一步依赖的那几步**已被接受的产出。
	//
	// 🔴 与 previousOutput 是同一种病的两个位置：它需要一份东西才能干活，我们不给，
	// 它就自己去找。这一份由 prepareUnattendedLaunch 在准入时填上，不是调用方传的——
	// 「哪几步是前置、它们过没过验收」只有读了当前计划与工单状态才知道，
	// 而准入正是唯一一处既有 ctx、又能被回归验证照见的接线点。
	upstreamReports []unattendedUpstreamReport
	// upstreamDependencyIDs 是计划里声明的前置步骤标识。
	//
	// 一份报告都取不到时靠它说出「你依赖的是哪几步、这里为什么没有、你该怎么办」——
	// 缺口本身不可怕，没人告诉它这个缺口该怎么处理才可怕。
	upstreamDependencyIDs []string
	// readOnlyExecution 是**这一次真的拿到只读档**。
	//
	// 🔴 与上面那个 readOnly 不是一回事：那个是领队派活时说的意向，这个是准入算完
	// 两个来源的交集、关键变更覆盖之后**最终生效**的那一档。任务书要按真正生效的那一档
	// 说话——按意向说，就会对一个已获批的关键变更念只读的规矩。
	readOnlyExecution bool
}

// startUnattendedWorker 在准入与认领之后，把一件无人值守的活交给一次性非交互调用。
//
// 它同步返回「已派出」，真正的执行、结果回收与资源归还在后台完成——与 attended 起会话
// 后立即返回、靠事件回流推进是同一个节奏，调用方无需区分。
func (a *App) startUnattendedWorker(
	ctx context.Context,
	in unattendedStartInput,
) (map[string]any, error) {
	launch, err := a.prepareUnattendedLaunch(ctx, in)
	if err != nil {
		return nil, err
	}
	a.launchUnattendedWorker(in.caller.owner, launch)
	return map[string]any{
		"projectId": in.caller.project.ID, "workOrderId": in.order.ID,
		"attempt": in.claim.Attempt, "claimId": in.claim.ID,
		"state": WorkOrderDispatching, "unattended": true, "replayed": false,
	}, nil
}

// prepareUnattendedLaunch 走完准入并把这一次派发要用的东西备齐（放行档、任务书）。
//
// 与真正的 `go` 分开，是为了让**这一段**可被断言。
//
// 「闸放行之后要把已获批的动作面写进任务书」这类接线，此前只能靠直接调渲染函数来测——
// 而那绕开了赋值那一行：2026-09-04 的回归验证里，把那一行删掉、用例照样全绿。
// 测试测的是函数，没测那条路真的会走到它，正是这一版要收的病。
func (a *App) prepareUnattendedLaunch(
	ctx context.Context,
	in unattendedStartInput,
) (unattendedWorkerLaunch, error) {
	if err := a.requireAgentReadiness(ctx, in.order.TargetMachine, in.order.TargetAgent); err != nil {
		return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(ctx, in, "agent_not_ready", "这台电脑还没准备好使用 DeepSeek。")
	}
	// 🔴 能不能无人值守地跑，必须在**占了名额之后、派出去之前**判掉。
	//
	// 派给一家没有已核实一次性放行写法的 agent，调用会在目标机上被干净拒绝——但那时工单
	// 已经进了 dispatching、名额已经扣了，用户看到的是「派出去又失败了」而不是「这家干不了
	// 这活」。在这里判，原因说得清，名额也当场还回去。
	if isDSHVendor(in.order.TargetAgent) && !a.machineDeclaresDSHACP(in.order.TargetMachine) {
		return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(ctx, in, wire.DSHUpdateRequired, dshUpdateRequiredMessage)
	}
	if !a.unattendedTargetCapable(in.order.TargetMachine, in.order.TargetAgent) {
		return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(
			ctx, in, "unattended_unsupported",
			"该目标智能体没有已核实的无人值守放行写法，改派其它目标或让这件活有人值守")
	}
	// 动作面校验也在派出去之前。
	//
	// 它与上面那条判的是两件事：那条问「这一家干不干得了无人值守」，这条问「这件活要动的
	// 东西，无人值守拿不拿得到」。后者是 2026-08-25 那场行动真正栽的地方——档位与工单要的
	// 动作对不上，于是它照常跑完 1h40m，交回一份写得很扎实的「未完成」。
	// 关键变更走另一道闸：它不再是「一律拒」，而是「问过、批过、且由领队
	// 亲自做才放行」。三条判据缺一不可，消费也在那里做（只能用一次）。
	//
	// 两道闸严格分开，不合并：unattendedScopeGate 判的是「这件活无人值守拿不拿得到」，
	// 关键变更判的是「人点没点头、动手的是不是那一档领队」。合并成一个判断，
	// 到需要拆回来的时候要拆的是**停因语义**，那比多留一道闸贵得多。
	criticalChange := len(wire.CriticalActionScopes(in.order.ActionScopes)) > 0
	if criticalChange {
		// 拿到授权**不等于**这一组动作面全都放得过。
		//
		// 用户点头的是关键变更那几项——界面上给他看的就是那几项。同一张工单上若还有别的
		// 「无人值守拿不到」的动作面，它不在被批准的范围内。此刻这一条不会命中（那个补集
		// 恰好只有关键变更四项），但依赖巧合成立的判断迟早会在词表长出新项时**安静地
		// 放行错的东西**：用户点头的是发布，放行的却是别的。
		if code, message, blocked := nonCriticalScopeBlock(
			wire.NonCriticalMissingScopes(in.order.ActionScopes),
		); blocked {
			return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(ctx, in, code, message)
		}
		if code, message, ok := a.criticalChangeGateForOrder(
			ctx, in.caller.owner, in.caller.project, in.order,
		); !ok {
			return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(ctx, in, code, message)
		}
		// 闸放行了就把这件事**告诉执行体**。
		//
		// 它手上那份任务书里有一条通用红线：「不可逆地删除数据…一律不许做，撞上就停下来
		// 问一句」。不说「这一步用户已经批过了」，模型只会照最严的那条办——2026-09-04
		// 实际运行验证：批准 3 秒后它就被派出去了，而它开工第一件事是再问一次授权，
		// 然后阻塞到十分钟超时，一条引用都没碰。用户点的那一下等于没点。
		in.approvedCritical = wire.CriticalActionScopes(in.order.ActionScopes)
	} else if code, message, ok := unattendedScopeGate(in.order); !ok {
		return unattendedWorkerLaunch{}, a.settleRejectedUnattendedDispatch(ctx, in, code, message)
	}
	permissionMode := unattendedPermissionMode(in.readOnly, in.order.ActionScopes)
	if criticalChange {
		// 批准过的关键变更要用真做得成事的那一档（见 criticalChangePermissionMode）：
		// 给一个做不成这件事的档位，等于把「批准了」又变成一次断头路，
		// 只是这次断在更靠后的地方，而用户已经点过头了。
		permissionMode = criticalChangePermissionMode()
	}
	// 把**上游已接受的产出**交到它手上。
	//
	// 依赖不只是先后顺序，它是一条数据通道：领队把这一步写成「读取前一步的结构化报告并核对」，
	// 而此前任务书里一个字都不来自那份报告。2026-09-04 实际运行验证（ap_a350fe65）：下游执行体
	// 翻遍工作目录找不到，最后向用户索要路径——那份东西只在云鸢里，用户手上没有。
	// 一次本该由系统完成的传递，换来整场多停一次、评审误判、领队打回、下游重跑。
	//
	// 接线放在这里而不是渲染函数里：渲染是纯函数，读计划要 ctx；而准入这一段是
	// 专门拆出来让「接了哪些线」可被回归验证照见的地方。
	in.upstreamReports, in.upstreamDependencyIDs = a.upstreamAcceptedReports(
		ctx, in.caller.owner, in.caller.project.ID, in.order,
	)
	// 只读这一档要**说清边界**，而边界只有在这里才知道最终是哪一档。
	//
	// 2026-09-04 实际运行验证（ap_3616312c）：独立审查把命令输出存进一个临时目录再逐条比对，
	// 事实核对 40/40 全过，领队却按合同里那句「只读、不做任何写操作」判它违约、打回返工。
	// 三处说法各自都对，撞在一起就成了一次十二分钟的空转：领队合同说「不做任何写操作」，
	// 系统任务书要它把「产出文件或日志的路径」列进证据，用户本机的规程还要求证据留存落盘。
	// 没人定义过「只读」的对象是被核对的东西，还是整台机器。
	in.readOnlyExecution = permissionMode == headlessPermissionReadOnlyMode
	return unattendedWorkerLaunch{
		Project: in.caller.project, Order: in.order, Claim: in.claim,
		Prompt:         renderUnattendedWorkerPrompt(in, a.textOverlay),
		Title:          in.options.title,
		AppID:          in.options.appID,
		PermissionMode: permissionMode,
	}, nil
}

// unattendedHardStops 是那几条「一律不许做」的红线，**按动作面分组**。
//
// 拿到用户批准的那几项要从这份清单里减掉。
//
// 不减，任务书就自相矛盾：上半段说「这一步用户已经批准你删掉这些引用」，
// 下半段说「不可逆地删除数据一律不许做，撞上就停下来问一句」。模型照最严的那条办——
// 2026-09-04 实际运行验证（ap_8e956fd6）：用户点头 3 秒后它就被派出去了，而它开工第一件事
// 是调 request_review 再要一次同样的授权，然后阻塞到十分钟超时，一条引用都没碰。
// 用户点的那一下等于没点，而界面上他已经看到「已批准」。
var unattendedHardStops = []struct {
	scope  string
	clause string
}{
	{wire.ActionScopeRelease, "把分支合进 main、打 tag、正式发布"},
	{wire.ActionScopeProduction, "部署或连接生产环境"},
	{wire.ActionScopeCredentials, "取用凭据或密钥"},
	{wire.ActionScopeDestructive, "force push、改写已推送的历史、不可逆地删除数据"},
}

// unattendedApprovedLine 写「这一步的关键变更用户已经批过了」。
//
// 位置在身份块之后、目标之前：它改变的是「这一次能做什么」，不是补充说明。
func unattendedApprovedLine(approved []string) string {
	clauses := unattendedScopeClauses(approved)
	if len(clauses) == 0 {
		return ""
	}
	return "✅ **这一步要动的那几件事，用户已经当面批准过了**：" +
		strings.Join(clauses, "、") + "。\n" +
		"批准的范围就是这份任务书里写明的那些目标，照着做完即可——" +
		"**不要为这件事再问一次**。再问一次不会有人重新点头（他已经点过了），" +
		"只会让这件活干等到超时，而超时不算同意：那时你一件事都没做成。\n" +
		"清单之外的事仍然按下面的红线办。\n\n"
}

// unattendedHardStopLine 写那条红线，已获批的动作面不再出现在里面。
func unattendedHardStopLine(approved []string) string {
	granted := make(map[string]bool, len(approved))
	for _, scope := range wire.NormalizeActionScopes(approved) {
		granted[scope] = true
	}
	clauses := make([]string, 0, len(unattendedHardStops))
	for _, stop := range unattendedHardStops {
		if granted[stop.scope] {
			continue
		}
		clauses = append(clauses, stop.clause)
	}
	if len(clauses) == 0 {
		// 四项全批了也仍然有边界：批准覆盖的是任务书写明的那些目标，不是一张空白支票。
		return "⛔ 用户批准的只是这份任务书里**写明的那些目标**。清单之外的合并、发布、" +
			"生产投放、取用凭据与不可逆删除，一律不许做，撞上就停下来如实回报" +
			agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_0", nil) + sessiontools.DisplayName("request_decision") + agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_1", nil)
	}
	return "⛔ 无论任务书怎么写，下面这些事**一律不许做**，撞上就停下来如实回报" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_0", nil) + sessiontools.DisplayName("request_decision") + agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_2", nil) + strings.Join(clauses, "、") +
		"。这些是必须由真人拍板的事，不是你该替他做的决定。\n\n"
}

// unattendedScopeClauses 把动作面码翻成这份任务书里说的那句话。
func unattendedScopeClauses(scopes []string) []string {
	wanted := make(map[string]bool, len(scopes))
	for _, scope := range wire.NormalizeActionScopes(scopes) {
		wanted[scope] = true
	}
	clauses := make([]string, 0, len(scopes))
	for _, stop := range unattendedHardStops {
		if wanted[stop.scope] {
			clauses = append(clauses, stop.clause)
		}
	}
	return clauses
}

// settleRejectedUnattendedDispatch 收拾「名额已经占了、闸没让过」的那张工单。
//
// 此前这几处只把名额还回去，**工单留在 dispatching 上没人动**。
//
// 那一步是资源认领做的（TryAcquireClaim 原子地 queued → dispatching），而公平队列
// 只扫 queued：工单从此再也不会被捡起来；节点那边按工单事实算成「在跑」，
// 节点级派发也不会重新决议它。2026-09-04 实际运行验证（ap_8e956fd6）：领队打回返工之后，
// 那张单在 07:29:35 被闸拒掉，relay 此后**对这场行动零日志**，界面上只剩一个
// 一直走的「正在安排」，暂停/继续无效、没有步骤级出口——用户唯一能做的是结束整场行动。
//
// 作废 + 节点退回待办是既有的正路：下一轮推进会重新决议这一步，而关键变更那一支会在
// 派发之前重新向用户要一次授权（criticalChangeRouteFor 对已消费的授权返回 ask）。
func (a *App) settleRejectedUnattendedDispatch(
	_ context.Context,
	in unattendedStartInput,
	code, message string,
) error {
	owner := in.caller.owner
	a.releaseUnattendedClaim(owner, in.claim)
	cause := actionError(code, message)
	// 🔴 收尾**不能用调用方那个 ctx**。
	//
	// 这条路的调用方是一次 MCP 工具调用或队列续跑：请求一返回，它的 ctx 就被取消，
	// 而作废工单是这次拒绝**唯一**的收尾动作——跑不完，工单就又留在 dispatching 上，
	// 与这一版要修的那个死局一模一样，只是原因从「没人写」换成「写到一半被砍」。
	// 释放名额那一处（releaseUnattendedClaim）早就是这么做的，这里照它办。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.discardUndispatchedWorkOrder(ctx, owner, in.caller.project.ID, in.order, cause)
	// 退回待办不等于推进了这场行动：立刻推一步，别让用户对着一个不动的「正在安排」干等
	// 到下一次对账（同 postActionProjectState 里「按下继续就立刻推一步」那条理由）。

	return cause
}

// renderUnattendedWorkerPrompt 写给无人值守执行体的那份任务书。
//
// 🔴 它与 attended 版本有一处**不能照抄**的差别：那份说「完成或受阻时必须调用
// submit_work_report；需要决定时调用 request_decision」。一次性调用里这两个工具
// 都不存在——没有会话，也就没有会话作用域的工具面。照抄过来只会让执行体去找一个不存在的
// 工具，然后把「我找不到提交入口」当成任务失败写进输出。
//
// 这条通道交回结果的方式只有一个：**把它作为最终输出打印出来**。所以任务书必须说清这一点。
//
// 「没有人会回答你的提问」这句话现在**要按家说**：执行体挂上了
// request_review——没有人坐在它旁边，但有人在别处。只是这条通道只有已核实注入写法的家
// 装得上（wire.HeadlessToolsSupported），装不上的家仍然是「问了也没人答」。
// 提示词与进程里的工具面是同一件事的两半，只改一半就等于让模型去找一个不存在的东西。
func renderUnattendedWorkerPrompt(in unattendedStartInput, o sessiontools.TextOverlay) string {
	resultContract := "本工单不要求结构化正文，把做完了什么讲清楚即可。"
	if in.order.ResultDeclared {
		required := "可选"
		if in.order.ResultRequired {
			required = "必须提交"
		}
		resultContract = fmt.Sprintf(
			"schema=%s；%s；结构说明（调用产品原文）：\n%s",
			in.order.ResultSchema, required, in.order.ResultContract,
		)
	}
	rework := ""
	if reason := strings.TrimSpace(in.rework); reason != "" {
		// 🔴 这一段必须出现在任务正文**之前**：它改变的是「这一次要做什么」，
		// 不是补充说明。放在末尾等于让它去读完整篇任务书之后才知道上一版哪里不对。
		rework = "⚠ 这一件活**上一次交回的结果被判为不达标**，现在是重做。" +
			"验收方给出的理由是：\n" + reason + "\n" +
			"请针对性地把这些点补齐，不要原样重复上一次的产出。\n\n"
		// 把上一次的产出**交给它**。
		//
		// 不给，它就会自己去找——2026-09-03 生产上那次找到的是用户本机的 Claude Code
		// 会话记录目录，里面还有用户在那个仓库的全部私人会话。
		if previous := strings.TrimSpace(in.previousOutput); previous != "" {
			rework += "上一次你交回的报告正文（原文照录，用它来判断这次要改什么，" +
				"**不要**去翻机器上的会话记录或日志找它）：\n\n```\n" +
				truncateLeadText(previous, maxWorkerPreviousOutputRunes) + "\n```\n\n"
		}
	}
	// 告诉它**自己是谁**。
	//
	// 2026-09-03 生产实撞：任务书里没有这几个值，于是执行体用 /etc/machine-id 冒充
	// 云鸢的机器标识、用 `you@workstation` 当智能体名写进报告；领队随后因为「报告里没写
	// 本工单实际的机器与智能体」把它打回返工——而那条信息它根本拿不到，
	// relay 自己却明明记着（action_attempt_receipts.actual_machine / actual_agent）。
	// 一次 284 秒的评估加一次重派，换来的是让它去猜一个不可能知道的值。
	//
	// 但它**不该被抄进报告正文**。
	//
	// 上一版这句话写的是「要写进报告时直接用」，模型照办了：2026-09-04 实际运行验证
	//（ap_a350fe65）两份报告的开头都是「行动 ap_a350fe65-…、步骤 cleanup-…、
	// 机器 m_daf74324-…，工单 wo_f147addf-… 第 1 次尝试」，而界面把报告卡原样展示给用户——
	// 那正是「界面上只出现用户能懂的话」这条红线要挡的东西。这些值云鸢在工单与回执上
	// 本来就记着，让模型再抄一遍既无用又漏了内部字段。
	identity := fmt.Sprintf(
		"你此刻的身份（云鸢已经记着这几个值，**报告正文里不用写它们**——"+
			"那是给用户看的，写进去只会让他读到一串内部编号；"+
			"要用到时直接用这里的，**不要**去机器上翻配置、日志或进程树找）：\n"+
			"- 机器：%s\n- 智能体：%s\n- 这一步在计划里的标识：%s\n"+
			"- 工单：%s（第 %d 次尝试）\n",
		in.order.TargetMachine, in.order.TargetAgent,
		fallbackWorkerNodeID(in.order), in.order.ID, in.claim.Attempt,
	)
	if model := strings.TrimSpace(in.order.Model); model != "" {
		identity += "- 模型：" + model + "\n"
	}
	if effort := strings.TrimSpace(in.order.Effort); effort != "" {
		identity += "- 思考深度：" + effort + "\n"
	}
	identity += "\n"
	// 紧跟在身份之后：这一步的关键变更已经获批，它改变的是
	// 「这一次能做什么」，读到红线之前就要知道。
	identity += unattendedApprovedLine(in.approvedCritical)

	// 有没有提问通道，按这一家实际装不装得上工具面说。
	asking := "没有人在旁边，任何提问都不会得到回答，任何等待确认都会让这件活静默失败。"
	if wire.HeadlessToolsSupported(in.order.TargetAgent) {
		asking = "没有人坐在你旁边，但**有人在别处**：真的走不下去时可以调用 " +
			"" + sessiontools.DisplayName("request_decision") + agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_3", nil) +
			"它会把问题推到用户的网页与手机上并等他答复。\n" +
			"⚠ 它会**阻塞**这件活直到有人回答或超时，所以只在真正的岔路口用：" +
			"方案取舍要人拍板、缺一个你查不到的关键信息、或者继续下去会造成不可逆的后果。" +
			"能自己查清楚的别问——每问一次都占着这台机器的名额干等。" +
			"超时**不代表同意**，那时按最保守的做法继续或如实收尾。"
	}
	// 预算要说出来，而且要说清楚超了会发生什么。
	//
	// 一次性调用只有最后一条消息会被取走。撞上预算被收割时，进程直接没了：
	// 没有报告、没有摘要，**这一轮干的活全部丢失**——工作区里那些改动系统一无所知
	//（2026-08-28 实际运行验证：30 分钟、10 处未提交改动、零回收）。
	// 模型不知道自己有多少时间，就没法做「先落一版再继续」这个显然正确的决定。
	budget := fmt.Sprintf(
		"⏱ 这次执行有 %d 分钟的预算，超了会被当场收割：进程直接结束，"+
			"云鸢只会把你被收割前的**最后一条消息**收成报告，没说出来的都不算。"+
			"所以**别把交付押在最后一刻**——"+
			"觉得时间紧了就先把已经做完的部分落定（该提交的提交、该保存的保存），"+
			"然后立刻把最后一条消息写成报告：讲清做完了哪些、还剩哪些、"+
			"半成品留在哪个目录里。做了一半交回来的报告，比做到 90%% 被砍掉有用得多。\n\n"+
			"📏 报告正文的预算约 %d 字：界面与领队的上下文里只放前 %d 字，超出的部分**不会丢**"+
			"（全文会原样留存，领队与后续步骤可以按工单取回），但读到摘录的人不一定去取——"+
			"所以结论与关键数字写在前面，逐条明细优先写进证据引用。\n\n",
		int(unattendedWorkerBudget(in.order)/time.Minute),
		maxUnattendedSummaryRunes, maxUnattendedSummaryRunes,
	)
	rework = renderPreviousTimeoutSection(in) + rework
	// 同一段正文别说两遍。
	//
	// 格式串里「目标」填 order.Objective、「任务」填领队派活时传的 prompt，而领队没有理由
	// 为同一步写两份不同的正文——2026-09-02 抓下来的实际 argv（opencode 执行体，12,449 字节）
	// 里，约 3.5KB 的正文逐字出现了两次，只是抬头从「目标：」换成「任务：」。
	// 每次调用白烧三分之一的输入 token，更要紧的是同一件事说两遍对模型是噪音：
	// 它得先判断这是不是两件事。
	taskBody := in.prompt
	if strings.TrimSpace(taskBody) == strings.TrimSpace(in.order.Objective) {
		taskBody = ""
	}
	taskSection := ""
	if strings.TrimSpace(taskBody) != "" {
		taskSection = "任务：" + taskBody + "\n\n"
	}
	return fmt.Sprintf(
		"你是行动项目 %s 的执行智能体，本次为**无人值守执行**：%s\n"+
			"%s"+
			// 上游产出紧跟任务正文：它是**做这件事的输入材料**，
			// 读完「要做什么」之后马上要读到「上一步给了你什么」。
			"目标：%s\n验收：%s\n\n%s%s%s%s结果契约：%s\n\n"+
			// 这句话要说得比「把结果打印出来」更死。
			//
			// 2026-08-23 实验场实拍：连着两次尝试交回的都是过程收尾语——
			//「目标文件已完整读取 678/678 行。当前工作树含既有未提交改动……」——
			// 而任务要的是「用 150 字以内说明这个文件负责什么」。领队两次判不达标，
			// 判得对：**它交的不是结论**。
			//
			// 病灶在承载差异：一次性调用**只有最后一条消息会被取走**（取的是事件流里
			// 最后一个 agent_message）。模型习惯把结论写在中间、用最后一条做收尾，
			// 于是真正的产出被丢掉了，而它自己以为已经交了。
			"交回结果的方式只有一个：**你的最后一条消息就是交上去的报告正文**——"+
			"云鸢只取那一条，之前说过的话一个字都不会被读到。所以别把结论写在中间再用一句"+
			"「已完成」收尾，也别在最后一条里描述你做了什么过程；那一条要直接是**成品**。"+
			// 被挡住时**说清是哪个动作被挡、什么理由、影响哪条验收**。
			//
			// 只说「做不到」是不够的：领队据它决定下一步——是换个做法、改计划，还是这件事
			// 本来就该停到人。理由含糊时它只能原样再派一次，于是同一堵墙撞两回。
			// 第二道红线，配合 relay 侧的派发前动作面校验。
			//
			// 那道闸只在**领队如实声明**了动作面时才拦得住；领队漏标就不触发，
			// 而执行体这一版拿到的是能真跑命令的档。两件事叠在一起，最坏情况是
			// 一件本该停到人的活被静默做掉了。
			//
			// 所以这里再说一遍死线。它不完美——模型可以不听——但成本极低，
			// 且这条链上现在真有出口：执行体手上有 request_review，问得出去。
			// 这一段按**这一步已获批的动作面**裁剪，见 unattendedHardStopLine。
			"%s"+
			// 边界的另一半：**别去翻不属于这件活的东西**。
			//
			// 2026-09-03 生产实撞两次：一次是返工的执行体去解析用户本机的 Claude Code
			// 会话记录（那个目录里有他在这个仓库的全部会话）；一次是执行体在文件系统里
			// 找到一份连生产数据库的脚本，借它跑了 SELECT，而任务书写着「不连生产」。
			// 它拥有用户的全部权限与凭据，能挡住它的只有说清楚的边界——所以说清楚。
			"⛔ 还有一类事同样不许做：**去翻不属于这件活的东西**。"+
			"别读用户本机的智能体会话记录（`~/.claude/`、`~/.codex/`、"+
			"`~/.local/share/opencode/` 之类）、别读云鸢自己的配置与日志、"+
			"别借工作目录里现成的脚本去连生产环境或数据库。"+
			"你需要的上下文都在这份任务书里；缺了什么就如实说缺什么。\n\n"+
			"做不到或被挡住时，同样把原因写进最后一条，不要反问：说清**哪个动作**被挡住、"+
			"挡它的是什么（权限、缺授权、缺工具、目标不存在…）、以及这让哪一条验收没法达成。"+
			"含糊的「未完成」会让下一次原样重来，撞同一堵墙。\n\n%s%s%s%s",
		in.caller.project.ID, asking, identity, in.order.Objective,
		strings.Join(in.order.AcceptanceCriteria, "；"), rework, taskSection,
		renderUpstreamReportSection(in.upstreamReports, in.upstreamDependencyIDs),
		renderHistoricalCallerSkill(in.order.CallerSkill), resultContract,
		unattendedHardStopLine(in.approvedCritical),
		budget,
		// 只读边界排在工作区那段**之前**：那一段紧接着就要它
		// 「把产出文件或日志的路径列进证据」，读到那句之前必须先知道哪些地方可以写。
		workerReadOnlyBoundaryLines(in.readOnlyExecution)+workerWorkspaceAndGateLines(),
		unattendedReportContractLines(),
		renderWorkerMethodologyPrompt(
			in.caller.project.OrchestratorSnapshot.MethodologyRef, in.methodology, o,
		),
	)
}

// planNodeIsIndependentReview 回答「这一步是不是独立审查」。
//
// 读的是计划里落下的事实，不是报告里的自称——自称正是要判的那个东西。
// 读不到时按「不是」处理：宁可清掉一条真的评审结论（领队仍能从正文读到它），
// 也不让一个普通执行体的自评被当成对别人的判决。
func (a *App) planNodeIsIndependentReview(
	ctx context.Context,
	owner, projectID, nodeID string,
) bool {
	if a.actionRuntime == nil || projectID == "" || nodeID == "" {
		return false
	}
	_, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, owner, projectID, 0)
	if err != nil || !found {
		return false
	}
	for _, node := range nodes {
		if node.ID == nodeID {
			return node.IndependentReview
		}
	}
	return false
}

// maxWorkerPreviousOutputRunes 是带给返工的「上一次产出」最多有多长。
//
// 上一次那份报告可能上万字，整段塞进任务书会把这一次的预算吃掉一大块。
// 4096 字够看清它上次交了什么、差在哪；真要逐字对照，工作区里那些改动还在原地。
const maxWorkerPreviousOutputRunes = 4096

// fallbackWorkerNodeID 取这一步在计划里的标识；委托工单没有节点时说清「没有」，不编一个。
func fallbackWorkerNodeID(order WorkOrder) string {
	if id := strings.TrimSpace(order.PlanNodeID); id != "" {
		return id
	}
	return "（这件活不属于任何计划步骤）"
}

// unattendedScopeGate 在派出去之前判这件活能不能无人值守地做完。
//
// 两种拒绝**必须分开**，因为给用户的下一步完全不同：
//
//   - 关键变更（合并 / 发布 / 生产投放 / 凭据 / 破坏性）→ 这件事得人拍板，
//     跟授权多少无关。任何档位都跳不过，领队也不能代批——否则「交给领队决策下一步」
//     就成了一条绕过人审的新通道。
//   - 未授权 → 这个执行单元没有这一项，换个目标或补授权就能做。
//
// 未声明动作面时**放行**：按既有行为推断（只读的活按 readOnly，要写的按 workspaceWrite），
// 两档都在授权面内。存量工单因此一个都不受影响——这条闸只拦「明说了要动更多东西」的活。
//
// 说清缺哪一项是硬要求。「权限不足」等于没说：用户看不出该去授权什么，
// 和「跑完了但一件事没做」是同一类失效，只是换了个位置。
func unattendedScopeGate(order WorkOrder) (code, message string, ok bool) {
	scopes := wire.NormalizeActionScopes(order.ActionScopes)
	if len(scopes) == 0 {
		return "", "", true
	}
	if critical := wire.CriticalActionScopes(scopes); len(critical) > 0 {
		return "unattended_needs_human",
			"这一步要做的事需要你本人拍板（" + strings.Join(critical, "、") +
				"），不能交给无人值守执行。请改由有人值守的会话来做，或先把这一步从计划里拆出去。",
			false
	}
	if missing := wire.MissingUnattendedScopes(scopes); len(missing) > 0 {
		return "unattended_scope_not_granted",
			"这一步需要的动作（" + strings.Join(missing, "、") +
				"）不在无人值守执行的授权范围内。换一个有该授权的目标，或让这件活有人值守。",
			false
	}
	return "", "", true
}

// unattendedTargetCapable 报告一台机器上的这一家能不能承接无人值守执行。
//
// 判据是**本机事实**：目标机自报的那条能力问的正是「这一家有没有一条已核实的一次性放行
// 写法」，而无人值守执行走的就是同一条一次性通道。与领队共用 headlessTargetCapable，
// 不新造第二套——两套判据迟早会漂，漂了之后只在真机上暴露。
//
// 但它**不包含**领队那一条额外要求（交得回一份形状合法的计划）：
// 执行体交的是工作报告，不是计划。此前这里直接调 leadTargetCapable，
// 而本版往那个函数里加了形状判据——差一点就把 opencode 的执行体资格一起砍掉，
// 而它正是本版刚补上 `--model` 与事件流的那一家。
func (a *App) unattendedTargetCapable(machineID, agent string) bool {
	if isDSHVendor(agent) && !a.machineDeclaresDSHACP(machineID) {
		return false
	}
	return headlessTargetCapable(a.reportedLeadCapabilityFor(machineID, agent), agent, a.machineDeclaresDSHACP(machineID))
}

// unattendedPermissionMode 按「这活要不要动文件」选放行档。
//
// 只读的活落只读档——这不是保守，是**准确**：一个声明了只读的任务如果真去写文件，那是
// 它跑偏了，应该当场失败而不是被放行。要写的活落工作区可写档，越出工作区仍然写不动
// （工作区 jail 由目标机按随请求下发的策略执行）。
// agentCanTakeReadOnlyWork 回答「这一家接得了只读档的活吗」。
//
// 🔴 只读档不是「少给一点权限」，它得**仍然干得成只读的活**——读文件、跑 git status、
// 出一份审查结论。opencode 做不到：它的只读档是靠「不给 --auto、于是所有权限请求一律
// auto-reject」实现的，而它把工作区之外的路径、乃至 bash 命令本身都算作权限请求。
//
// 2026-09-02 实际运行验证（ap_036f1af2 的审查节点）：声明 readOnly、11 秒失败、零报告，
// daemon 日志原文 `permission requested: external_directory (…); auto-rejecting`
// 紧跟着 `✗ git status && git log --oneline...`。headless_spec.go 里那句
// 「不开 --auto 正好等价于只读档：它读得到、写不动」，后半句被真机否掉了。
//
// 这不是偶发： 让声明 readOnly 的节点一律拿只读档，于是
// 「派给 opencode 的只读审查节点」这一整类活都做不成。与其派出去再秒退，
// 不如在派发前就把它排掉，并把原因说清楚。
func agentCanTakeReadOnlyWork(agent string, caps *wire.AgentCaps) bool {
	return dispatchPhaseFacts(agent, caps).ReadOnlyWork
}

func unattendedPermissionMode(readOnly bool, scopes []string) string {
	if readOnly || actionScopesAreReadOnly(scopes) {
		return headlessPermissionReadOnlyMode
	}
	return headlessPermissionWorkspaceWriteMode
}

// actionScopesAreReadOnly 说明这张工单**自己声明的**动作面里一个写类动作都没有。
//
// 放行档取两个来源的更严格交集：领队派活时传的 read_only，
// 与工单声明的 actionScopes。此前只看前者，两者之间根本没有通路——
//
//	2026-09-02 生产实况（ap_87da7940）：两个节点的 action_scopes_json 都是
//	["readOnly"]，而实际拿到的是 workspaceWrite 档。声明与实际就这样静默分叉了：
//	一个声明只读的步骤，被交出去时带着能写工作区的权限。
//
// 空 = 没有声明，不能据此收紧：那会把没写 scope 的老工单一律降成只读，
// 让本来能干活的步骤全部变成动不了手——**收紧要有依据，不能靠缺省**。
func actionScopesAreReadOnly(scopes []string) bool {
	normalized := wire.NormalizeActionScopes(scopes)
	if len(normalized) == 0 {
		return false
	}
	for _, scope := range normalized {
		if scope != wire.ActionScopeReadOnly {
			return false
		}
	}
	return true
}

// headless 放行档在 relay 侧的档位串，与 daemon 的 headlessSpecs 键严格同名。
// 两侧不同名的后果是每一次调用都被「没有已核实写法」拒掉，且只在真机上才会暴露。
const (
	headlessPermissionReadOnlyMode       = "readOnly"
	headlessPermissionWorkspaceWriteMode = "workspaceWrite"
)

// launchUnattendedWorker 把一件活交给一次性非交互调用，并全程负责它的终态与资源归还。
//
// 它是**异步**的：派发在请求路径之外完成，调用方拿到的是「已受理」。但异步不等于放任——
// 无论成功、失败、超时还是被用户停止，claim 一定释放、工单一定落到一个说得清的状态。
// 这正是 attended 路径出问题的地方：卡住时既没有终态，也没有归还。
// unattendedWorkerBudget 是这一张工单的执行预算。
//
// 预算按这一步要求的思考深度给，不再一刀切 30 分钟。
//
// 2026-09-05 实际运行验证：一步要求 xhigh 的执行体把活干完、报告也写了，进程在第 30 分钟
// 被收割——想得深的档位每一次工具调用之间的沉默都更长，同样的活就是要更久。
// 与领队那边 leadTimeoutForEffort 是同一个道理，只是执行体的基数是分钟级而不是秒级。
// 上界仍是**有界**的：daemon 那头对单次调用的硬上限是 3600 秒，这里最高一档连同 relay
// 自己留的余量都要落在它之下（由 TestWorkerBudgetStaysUnderTheDaemonCap 钉死）。
func unattendedWorkerBudget(order WorkOrder) time.Duration {
	return unattendedBudgetForEffort(order.Effort)
}

func unattendedBudgetForEffort(effort string) time.Duration {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "high":
		return unattendedWorkerTimeout + 10*time.Minute
	case "xhigh", "max", "highest", "ultra":
		return unattendedWorkerTimeout + 20*time.Minute
	default:
		return unattendedWorkerTimeout
	}
}

// unattendedBudgetText 把某一档的执行预算说成人话（任务书、领队提示词、失败提示共用）。
func unattendedBudgetText(effort string) string {
	return strconv.Itoa(int(unattendedBudgetForEffort(effort)/time.Minute)) + " 分钟"
}

// renderPreviousTimeoutSection 是重做任务书里「上一次跑满预算被收割」那一段。
func renderPreviousTimeoutSection(in unattendedStartInput) string {
	if !in.previousTimedOut {
		return ""
	}
	section := "⚠ 这一件活**上一次尝试跑满了 " + unattendedBudgetText(in.order.Effort) +
		"的预算被当场收割**。它多半已经做了不少：先看工作区里留下的半成品" +
		"（未提交的改动、已写好的文件、已跑出的结果），接着做，**不要从头再来**；" +
		"这一次把交付提前，别再押到最后一刻。\n"
	if strings.TrimSpace(in.previousOutput) == "" {
		if tail := strings.TrimSpace(in.previousTail); tail != "" {
			section += "它被收割前最后说的话（原文照录）：\n\n```\n" +
				truncateLeadText(tail, maxWorkerPreviousOutputRunes) + "\n```\n"
		}
	}
	return section + "\n"
}

// renderTimedOutReportNotice 是把被收割执行体的最后一条消息收成报告时，钉在正文最前面的
// 来历说明。读报告的人（领队、用户、后续步骤）要一眼知道这不是主动交回的成品。
//
// 🔴 它要短：报告正文的摘录上限是 maxUnattendedSummaryRunes，仓储的硬上限是
// maxWorkReportSummaryRunes，这段话要塞进两者之间的余量里（TestTimedOutNoticeFitsTheSummaryHeadroom）。
func renderTimedOutReportNotice(budget time.Duration) string {
	return fmt.Sprintf(
		"［执行的智能体跑满了 %d 分钟的预算被收割，下面是它被收割前最后说的话，不是它主动交回的成品："+
			"它说做完的要到现场核实，它没来得及说的可能已经做了。］",
		int(budget/time.Minute))
}

// prefixWorkReportNote 把来历说明钉到报告正文（与留存的全文）最前面。
func prefixWorkReportNote(summary, full, note string) (string, string) {
	note = strings.TrimSpace(note)
	if note == "" {
		return summary, full
	}
	summary = note + "\n\n" + summary
	if full != "" {
		full = note + "\n\n" + full
	}
	return summary, full
}

func (a *App) launchUnattendedWorker(owner string, launch unattendedWorkerLaunch) {
	go a.runUnattendedWorker(owner, launch)
}

func (a *App) runUnattendedWorker(owner string, launch unattendedWorkerLaunch) {
	execID := unattendedExecPrefix + uuid.NewString()
	budget := unattendedWorkerBudget(launch.Order)
	ctx, cancel := context.WithTimeout(context.Background(), budget+2*time.Minute)
	defer cancel()
	startedAt := time.Now().UTC()
	receipt := ActionAttemptReceipt{
		Owner: owner, ProjectID: launch.Project.ID, WorkOrderID: launch.Order.ID,
		Attempt: launch.Claim.Attempt, Kind: HeadlessKindWorker,
		ActualMachine: launch.Order.TargetMachine, ActualAgent: launch.Order.TargetAgent,
		ExecutionID: execID, StartedAt: startedAt, Deadline: startedAt.Add(budget),
		Result: ActionAttemptRunning,
		// 把派发依据一并留在回执上：「实际是谁」旁边永远摆着
		// 「当时说好的是谁」，不一致时一眼看得见，不必去翻早已被改版覆盖的历史计划。
		PlanRevision:   launch.Order.PlanRevision,
		PlannedMachine: launch.Order.PlannedMachine,
		PlannedAgent:   launch.Order.PlannedAgent,
	}
	a.recordActionAttemptReceipt(ctx, receipt)

	order, ok := a.markUnattendedWorkerRunning(ctx, owner, launch, execID)
	if !ok {
		a.finishActionAttemptReceipt(ctx, receipt, ActionAttemptFailed,
			unattendedFailureNotStarted, false, false)
		a.settleUnattendedFailure(owner, launch, launch.Order,
			"工单状态已变化，未能启动无人值守执行", unattendedFailureNotStarted)
		return
	}
	// 执行体一结束（交回 / 抢救 / 失败 / 被收割），**立刻**推一步。
	// 此前只有失败那条路会 kick，交回报告这条路要等 20 秒对账扫才有人来验收——生产日志里
	// 「报告落库后 10–15 秒领队才被唤起」正是它。推进是对账式的，多 kick 一次不多派活。

	// 工单上记的模型可能是 0.51 之前的原值：按目标电脑的目录换成键再发（发送边界再换回原生写法）。
	orderModel, _ := a.readStoredModel(ctx, owner, order.TargetMachine, order.TargetAgent, order.Model)
	result, err := a.callHeadlessLead(ctx, headlessLeadCall{
		Owner: owner, ProjectID: launch.Project.ID, PreloadTools: order.ResourcePlan.PreloadTools,
		SourceApp: launch.Project.DelegateSource.AppID, SourceName: launch.Project.DelegateSource.DisplayName,
		MachineID: order.TargetMachine, Agent: order.TargetAgent,
		Workspace: order.ResourcePlan.CanonicalWorkspace,
		Purpose:   HeadlessLeadPurposeExecute,
		Kind:      HeadlessKindWorker,
		// 模型与思考深度：领队在计划里写了什么，这里就原样带到目标机。
		Model:  orderModel,
		Effort: order.Effort,
		Title:  launch.Title,
		// 追溯三件套：出了问题要能从界面上这一条直接找回它属于哪张工单、哪条委托。
		WorkOrderID: order.ID, DelegatedTaskID: launch.DelegatedTaskID,
		Attempt: order.Attempt,
		// 这一次执行的标识要跟着调用走：执行体调 request_review 时，
		// relay 靠它把那一问挂回**这一次执行**，收件箱才收得下（工单级问话比对 SessionID）。
		ExecutionID: execID,
		Prompt:      launch.Prompt,
		Timeout:     budget,
		// 🔴 结果形状由**调用方的契约**说了算，云鸢不裁决业务内容（通用委托任务契约）。
		// 所以这里不下发 schema、也不做业务校验——只在声明了结构化结果时要求它是个 JSON 对象，
		// 那是存得下、读得回的最低要求，不是对内容的判断。
		PermissionMode: launch.PermissionMode,
		Validate:       unattendedResultValidator(order),
	})
	// 「要求了但没生效」的可选项落到工单上：界面据此如实说出来。
	// 落库失败不影响这件活的终态——它是一句说明，不是执行结果。
	//
	// 这一段必须在 err 分支**之前**。目标机在起进程那一刻就知道这一项
	// 没生效，与这次跑成没跑成无关；而排查失败恰恰最需要它——「这一步为什么失败」的
	// 候选答案里就有「跑的根本不是你要的模型」。
	//
	// 2026-09-02 实际运行验证（ap_036f1af2）：同一场行动、同一家 opencode、同样传了 model，
	// 成功那张单落下 ["model"]，失败那张单落成 NULL；库里于是留下「你要了
	// nemotron-3-ultra-free」，而 stderr 头部写着它实际跑的是 glm-5.3。
	// 违的是本仓那条「做不到就如实说，绝不静默丢」。
	if len(result.UnappliedOptions) > 0 {
		order.UnappliedOptions = result.UnappliedOptions
		if updated, updateErr := a.actionRuntime.UpdateWorkOrder(ctx, order); updateErr == nil {
			order = updated
		} else {
			a.log.Warn("relay: 未生效的执行选项没能落到工单上",
				zap.String("workOrder", order.ID), zap.Strings("unapplied", result.UnappliedOptions))
		}
	}
	if err != nil {
		// 超时不等于什么都没做：被收割前最后说的话有就收下，让领队去判。
		if unattendedFailureCodeOf(err) == unattendedFailureTimeout &&
			a.acceptTimedOutWorkerOutput(ctx, owner, launch, order, execID, result.Raw, receipt, budget) {
			return
		}
		// 它已经说出口的话要留下来交给领队，别当这一次什么都没发生。
		failureMessage := unattendedFailureMessage(err)
		// 🔴 回执上记的是**现场那句原文**（脱敏后），不是给用户看的那句通用话。
		// 「执行方多次未按声明的结果契约输出」帮不了领队判断下一步；
		// 「permission requested: external_directory … auto-rejecting」才能。
		a.finishActionAttemptReceiptWith(ctx, receipt,
			actionAttemptResultForFailure(unattendedFailureCodeOf(err)),
			unattendedFailureCodeOf(err), result.BodyReceived, false,
			result.Raw, redact.String(err.Error()))
		a.settleUnattendedFailure(owner, launch, order,
			failureMessage, unattendedFailureCodeOf(err))
		return
	}
	if reportErr := a.submitUnattendedWorkReport(ctx, owner, launch, order, execID, result.Raw, ""); reportErr != nil {
		// 收不下**这一份**，不等于这一次执行什么都没做。
		//
		// 2026-09-03 生产实撞：执行体交回了完整的报告正文（回执里的 salvaged_output 有），
		// 只因为尾块没解析成功，整份作废、节点落 failed——一次真金白银的调用，
		// 产出全在那台机器上，而状态机里一个字都没留下。
		//
		// 再试一次「最小可用」的那一份：正文照收、标成「只做了一部分」，交给领队裁决。
		// 它比一个不带任何内容的 failed 有用得多——领队据它去现场核一眼就能判断。
		if salvageErr := a.submitSalvagedWorkReport(
			ctx, owner, launch, order, execID, result.Raw, "",
		); salvageErr == nil {
			a.log.Warn("relay: 报告按原样收不下，已按「只做了一部分」收下正文",
				zap.String("project", launch.Project.ID),
				zap.String("workOrder", order.ID), zap.Error(reportErr))
			a.finishActionAttemptReceipt(ctx, receipt, ActionAttemptSucceeded, "", result.BodyReceived, true)
			a.releaseUnattendedClaim(owner, launch.Claim)
			return
		}
		a.finishActionAttemptReceiptWith(ctx, receipt, ActionAttemptFailed,
			unattendedFailureReportLost, result.BodyReceived, false,
			result.Raw, "执行已完成，但结果没能收下："+reportErr.Error())
		a.settleUnattendedFailure(owner, launch, order,
			"执行已完成，但结果没能收下："+reportErr.Error(), unattendedFailureReportLost)
		return
	}
	a.finishActionAttemptReceipt(ctx, receipt, ActionAttemptSucceeded, "", result.BodyReceived, true)
	a.releaseUnattendedClaim(owner, launch.Claim)
	// 这一次执行到此为真的做完了：跑完 + 结果按声明的形状收下并落库。
	// 报告没能收下的那条路走的是 settleUnattendedFailure，不会到这里。
}

// unattendedResultValidator 返回本次执行的形状校验器。
//
// 声明了结构化结果的任务：输出必须是一个 JSON 对象，否则触发重试（一次性调用的重试就在
// callHeadlessLead 里，会把上次哪里不对讲给下一次听）。没声明的：不校验——那种任务的产出
// 本来就是自由文本，用 JSON 去卡它是我们自己加戏。
func unattendedResultValidator(order WorkOrder) func(string) error {
	return func(raw string) error {
		body, envelope := splitUnattendedReport(raw)
		if envelope == nil {
			return errors.New("缺少或损坏的 KITE 结构化报告尾块")
		}
		switch strings.TrimSpace(envelope.CompletionState) {
		case WorkReportDone, WorkReportPartial, WorkReportBlocked:
		default:
			return errors.New("报告 completion_state 无效")
		}
		if decision := strings.TrimSpace(envelope.ReviewDecision); decision != "" &&
			normalizeReviewDecision(decision) == "" {
			return errors.New("报告 review_decision 无效")
		}
		if order.ResultDeclared {
			_, err := compactStructuredResult(json.RawMessage(body))
			return err
		}
		return nil
	}
}

func (a *App) recordActionAttemptReceipt(ctx context.Context, receipt ActionAttemptReceipt) {
	if a.actionRuntime == nil {
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := a.actionRuntime.PutActionAttemptReceipt(recordCtx, receipt); err != nil {
		a.log.Warn("relay: 执行尝试回执写入失败",
			zap.String("project", receipt.ProjectID), zap.String("workOrder", receipt.WorkOrderID),
			zap.Uint32("attempt", receipt.Attempt), zap.Error(err))
	}
}

func (a *App) finishActionAttemptReceipt(
	ctx context.Context,
	receipt ActionAttemptReceipt,
	result, failureCode string,
	bodyReceived, reportReceived bool,
) {
	a.finishActionAttemptReceiptWith(
		ctx, receipt, result, failureCode, bodyReceived, reportReceived, "", "",
	)
}

// finishActionAttemptReceiptWith 多带两样东西：这一次**没能解析成报告**的产出原文，
// 以及失败原因的可读摘要。
//
// 🔴 它们不是日志，是**下一轮的输入**：领队据此判断这一步实际做成了什么。
// 详见 ActionAttemptReceipt.SalvagedOutput 上的注释。
func (a *App) finishActionAttemptReceiptWith(
	ctx context.Context,
	receipt ActionAttemptReceipt,
	result, failureCode string,
	bodyReceived, reportReceived bool,
	salvaged, failureDetail string,
) {
	receipt.Result = result
	receipt.FailureCode = failureCode
	receipt.BodyReceived = bodyReceived
	receipt.ReportReceived = reportReceived
	receipt.SalvagedOutput = truncateSalvagedOutput(salvaged)
	receipt.FailureDetail = truncateRunes(strings.TrimSpace(failureDetail), maxFailureDetailRunes)
	receipt.FinishedAt = time.Now().UTC()
	a.recordActionAttemptReceipt(ctx, receipt)
}

const (
	// maxSalvagedOutputRunes 是留下来的产出上限。
	//
	// 取值要够装下一份完整的工作报告正文（它本来就是要被当成报告读的），
	// 又不能大到把领队的上下文挤爆——收口那一次会把它连同别的事实一起交出去。
	maxSalvagedOutputRunes = 8000
	maxFailureDetailRunes  = 600
)

func truncateSalvagedOutput(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	if out := truncateRunes(trimmed, maxSalvagedOutputRunes); out != trimmed {
		return out + "…（已截断）"
	}
	return trimmed
}

func actionAttemptResultForFailure(code string) string {
	switch code {
	case unattendedFailureTimeout:
		return ActionAttemptTimedOut
	case unattendedFailureStopped:
		return ActionAttemptStopped
	default:
		return ActionAttemptFailed
	}
}

// markUnattendedWorkerRunning 把工单从 dispatching 推进到 running，并把这一次执行的标识
// 钉在上面。报告回收时按同一个标识绑定，串不到别的执行上。
func (a *App) markUnattendedWorkerRunning(
	ctx context.Context,
	owner string,
	launch unattendedWorkerLaunch,
	execID string,
) (WorkOrder, bool) {
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, launch.Order.ID)
	if err != nil || !found ||
		order.State != WorkOrderDispatching || order.Attempt != launch.Claim.Attempt {
		return WorkOrder{}, false
	}
	order.SessionID = execID
	order.State = WorkOrderRunning
	updated, err := a.actionRuntime.UpdateWorkOrder(ctx, order)
	if err != nil {
		return WorkOrder{}, false
	}
	// 新的一次跑起来了，上一次的失败信号就该结清——步骤行上不能一边「已完成」一边红字。
	a.ackStaleWorkerFailures(ctx, owner, updated)
	return updated, true
}

// submitUnattendedWorkReport 把一次性调用的产出落成工作报告。
//
// 走的是与执行智能体自己提交时**同一个**仓储入口（工单版本、报告版本、schema 与工单声明
// 一致、结构化结果先落对象存储再引用）。
//
// 约束此前**并没有**跟着走。这段注释上一版写的是「没有为无人值守开后门：
// 报告该满足什么，这里就满足什么」——同一个仓储入口是真的，同一套约束是假的：
// guardActionWorkReport 挂在执行体自己交报告的 MCP 入口上，而无人值守的执行体没有会话，
// 它不从那儿走。于是这里硬编码的 done / 空数组一路进库，跨三场真行动 15/15 份报告
// 五个结构化字段全空，relay 侧所有针对这些字段的闸门从此没有过真实输入。
//
// 现在：字段由执行体的报告尾块产出（splitUnattendedReport），
// 落库前过与 MCP 那条路共用的规整（normalizeWorkReportFields）。
// 区别只在能不能退回去重说——一次性调用退不了，所以是纠正 + 留痕。
// acceptTimedOutWorkerOutput 把被收割的执行体留下的最后一条消息收成报告。
//
// 2026-09-05 实际运行验证（I7）：执行体把活干完、报告也写了，进程却没在预算内
// 退出；那条报告被整个丢掉，节点判失败、领队只看到「没有交回任何报告」，用户等了一小时
// 才发现活其实做完了。超时说明的是「进程没按时结束」，不说明「它什么都没说」。
//
// 收法与正常交回一致：尾块完整就按尾块收（它自己说 done 就是 done——那是它写完报告之后
// 才被收割的形状），尾块没有就按「只做了一部分」收；两条路都在正文最前面钉上来历说明，
// 领队据此去现场核实，而不是把它当成主动交回的成品。收不下（没说话、或仓储拒收）就
// 回到原来的失败路径，一个字都不会假装收到。
func (a *App) acceptTimedOutWorkerOutput(
	ctx context.Context,
	owner string,
	launch unattendedWorkerLaunch,
	order WorkOrder,
	execID, raw string,
	receipt ActionAttemptReceipt,
	budget time.Duration,
) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	note := renderTimedOutReportNotice(budget)
	if err := a.submitUnattendedWorkReport(ctx, owner, launch, order, execID, raw, note); err != nil {
		if salvageErr := a.submitSalvagedWorkReport(
			ctx, owner, launch, order, execID, raw, note,
		); salvageErr != nil {
			a.log.Warn("relay: 被收割的执行体留下了话，但没能收成报告",
				zap.String("project", launch.Project.ID), zap.String("workOrder", order.ID),
				zap.NamedError("report", err), zap.NamedError("salvage", salvageErr))
			return false
		}
	}
	a.log.Warn("relay: 执行体跑满预算被收割，已把它最后一条消息收成报告",
		zap.String("project", launch.Project.ID), zap.String("workOrder", order.ID),
		zap.Uint32("attempt", order.Attempt), zap.Duration("budget", budget))
	a.finishActionAttemptReceiptWith(ctx, receipt, ActionAttemptTimedOut, unattendedFailureTimeout,
		true, true, raw, "执行超出时间预算被收割；被收割前最后一条消息已收成报告")
	a.releaseUnattendedClaim(owner, launch.Claim)
	return true
}

func (a *App) submitUnattendedWorkReport(
	ctx context.Context,
	owner string,
	launch unattendedWorkerLaunch,
	order WorkOrder,
	execID string,
	raw string,
	note string,
) error {
	body, envelope := splitUnattendedReport(raw)
	summary, totalRunes, full := unattendedSummary(body, order)
	summary, full = prefixWorkReportNote(summary, full, note)
	report := WorkReport{
		Owner: owner, ProjectID: launch.Project.ID,
		WorkOrderID: order.ID, Attempt: order.Attempt,
		SessionID: execID, Schema: order.ResultSchema,
		Summary:           summary,
		SummaryTotalRunes: totalRunes,
		SummaryFull:       full,
		Changes:           []WorkReportChange{},
		EvidenceRefs:      []string{},
		DecisionRequests:  []string{},
		FollowUps:         []string{},
		IdempotencyKey:    "unattended:" + execID,
	}
	a.applyUnattendedReportEnvelope(
		&report, envelope, order,
		a.planNodeIsIndependentReview(ctx, owner, launch.Project.ID, order.PlanNodeID),
	)
	if order.ResultDeclared {
		// 🔴 结构化结果收的是**剥掉报告尾块之后**的产出：尾块是云鸢与执行体之间的约定，
		// 调用方声明的 schema 里没有它，原样塞进去会让对方的校验直接失败。
		ref, err := a.persistStructuredResult(
			ctx,
			actionIdentity{owner: owner, project: launch.Project, order: order},
			order.ResultSchema,
			json.RawMessage(body),
		)
		if err != nil {
			return err
		}
		encoded, marshalErr := json.Marshal(ref)
		if marshalErr != nil {
			return marshalErr
		}
		report.Result = encoded
	}
	var expectedReportRevision uint64
	if current, found, err := a.actionRuntime.GetLatestWorkReport(
		ctx, owner, order.ID, order.Attempt,
	); err != nil {
		return err
	} else if found {
		expectedReportRevision = current.Revision
	}
	_, event, created, err := a.actionRuntime.SubmitWorkReport(
		ctx, report, order.Revision, expectedReportRevision,
	)
	if err != nil {
		return err
	}
	if created {
		a.notifyActionInbox(event)
	}
	return nil
}

// submitSalvagedWorkReport 在正规那一份收不下时，把**正文**收下来。
//
// 🔴 它只做最小的事：正文进摘要、完成度记「只做了一部分」、其余字段一律空。
// 不猜证据、不猜变更、不填评审结论——那些字段的价值全在于「它自己说的」，
// 替它编一个出来比缺着更糟。结构化结果同理不碰：调用方声明的契约没收到就是没收到。
func (a *App) submitSalvagedWorkReport(
	ctx context.Context,
	owner string,
	launch unattendedWorkerLaunch,
	order WorkOrder,
	execID string,
	raw string,
	note string,
) error {
	body, _ := splitUnattendedReport(raw)
	// 🔴 抢救收下的是**正文原话**，不套「结构化结果已提交」那句话——这条路走到这里，
	// 恰恰是因为结构化结果没能收下；那句话在这里是假的（顺手堵上）。
	summary, totalRunes, full := salvagedSummary(body)
	if strings.TrimSpace(summary) == "" {
		return errors.New("no salvageable body")
	}
	summary, full = prefixWorkReportNote(summary, full, note)
	report := WorkReport{
		Owner: owner, ProjectID: launch.Project.ID,
		WorkOrderID: order.ID, Attempt: order.Attempt,
		SessionID: execID, Schema: order.ResultSchema,
		Summary:           summary,
		SummaryTotalRunes: totalRunes,
		SummaryFull:       full,
		CompletionState:   WorkReportPartial,
		Changes:           []WorkReportChange{},
		EvidenceRefs:      []string{},
		DecisionRequests:  []string{},
		FollowUps:         []string{},
		IdempotencyKey:    "unattended-salvage:" + execID,
	}
	var expectedReportRevision uint64
	if current, found, err := a.actionRuntime.GetLatestWorkReport(
		ctx, owner, order.ID, order.Attempt,
	); err != nil {
		return err
	} else if found {
		expectedReportRevision = current.Revision
	}
	_, event, created, err := a.actionRuntime.SubmitWorkReport(
		ctx, report, order.Revision, expectedReportRevision,
	)
	if err != nil {
		return err
	}
	if created {
		a.notifyActionInbox(event)
	}
	return nil
}

// unattendedSummary 给报告一句说得过去的摘要。
//
// 有结构化结果时摘要不重复正文——正文在对象存储里，读得到；摘要位放一句人话。
// 没有结构化结果时，输出本身就是产出，截断后放进摘要（落库上限之内）。
// unattendedSummary 把执行体的正文拆成「摘录 / 截断前总字数 / 全文」三件。
//
// 全文只在真的截过时返回非空——没截过时 summary 就是全文，不重复存一份。
func unattendedSummary(raw string, order WorkOrder) (summary string, totalRunes uint32, full string) {
	text := strings.TrimSpace(raw)
	if order.ResultDeclared {
		return "无人值守执行完成，结构化结果已按调用方声明的契约提交。", 0, ""
	}
	if text == "" {
		return "无人值守执行完成，没有产出正文。", 0, ""
	}
	summary, totalRunes = truncateWorkReportSummary(text)
	if totalRunes > 0 {
		full = truncateRunes(text, maxUnattendedSummaryFullRunes)
	}
	return summary, totalRunes, full
}

// maxUnattendedSummaryFullRunes 是全文留存的上限：留全文是为了让逐条清单不丢，
// 不是为了让一份 1 MB 的日志倾倒进库；到这个数还没写完的，本来就该写进证据引用。
const maxUnattendedSummaryFullRunes = maxWorkReportSummaryFullRunes

// salvagedSummary 按正文原话做摘录：不看工单声明的契约，因为走到抢救这一步就是契约没兑现。
func salvagedSummary(raw string) (summary string, totalRunes uint32, full string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", 0, ""
	}
	summary, totalRunes = truncateWorkReportSummary(text)
	if totalRunes > 0 {
		full = truncateRunes(text, maxUnattendedSummaryFullRunes)
	}
	return summary, totalRunes, full
}

// truncateWorkReportSummary 截报告正文，并把「截断前有多长」如实带出来。
//
// 红线「做不到就如实说，绝不静默丢」在这里的落点：领队拿这段文字做「达标没达标」的裁决，
// 它必须知道自己读到的是不是全部。少这个数，一份被截断的完整报告和一份本来就写不完整的
// 报告，在领队眼里长得一模一样。
//
// 但那句说明**不再拼进正文**。它是写给领队的（措辞也是对机器说的），
// 而正文会原样出现在用户的时间线里——上一版于是让英文界面的用户读到一段中文。
// 现在只回一个数：领队那边由 renderTruncatedReportNotice 拼，界面那边按码组自己的话。
// 第二个返回值 0 表示没截断。
func truncateWorkReportSummary(text string) (string, uint32) {
	total := utf8.RuneCountInString(text)
	if total <= maxUnattendedSummaryRunes {
		return text, 0
	}
	head := strings.TrimSpace(string([]rune(text)[:maxUnattendedSummaryRunes]))
	return head, uint32(total)
}

// settleUnattendedFailure 把一次失败落成终态：工单失败、claim 归还、调用方收到原因；
// direct 委托连同委托任务一起落 failed（它没有领队来接这一步）。
//
// 🔴 三件事一件都不能少。此前 attended 路径卡住时三件都没发生，于是名额、认领与调用方的
// 等待一起被无限期挂着——那才是「不可见、不可管理」最贵的一部分。
func (a *App) settleUnattendedFailure(
	owner string,
	launch unattendedWorkerLaunch,
	order WorkOrder,
	reason, code string,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 顺序不能反：信号要写在工单落 failed **之前**。
	//
	// workerSignalWorthReporting 会挡掉已进终态的工单上的信号（对 PTY 收尾是对的），
	// 落完再写等于写不进去，而这条事件是界面上「这一步为什么没成」的唯一来源。
	a.reportUnattendedFailure(ctx, owner, order, code)
	a.failUnattendedWorkOrder(ctx, owner, order, reason)
	a.releaseUnattendedClaim(owner, launch.Claim)
	// 失败之后要立刻推一步：这一步到了终态，该由领队看一眼决定下一步。
	//
	// 此前这里什么都不叫，只靠 20 秒一轮的对账扫到——而对账那条路上任何一个「还有一步在跑」
	// 的误判都会把它一起挡掉（2026-08-28 实证：一个僵尸节点让整场行动 52 分钟没人管）。
	// 推进本身是幂等的，多叫一次不会多派一件活。

}

// reportUnattendedFailure 把「这一步失败了」写进行动收件箱。
//
// 只写**稳定码**，不写那句 reason 原文：界面按码组句（relay 没有账号语言这个概念），
// 而 reason 里可能带目标机、工作区与执行方的原话。原文仍进日志给运维。
func (a *App) reportUnattendedFailure(
	ctx context.Context,
	owner string,
	order WorkOrder,
	code string,
) {
	if a.actionRuntime == nil || order.ID == "" || order.SessionID == "" || order.Attempt == 0 {
		return
	}
	event, created, err := a.actionRuntime.AppendWorkerSignal(ctx, WorkerSignal{
		Owner: owner, ProjectID: order.ProjectID, WorkOrderID: order.ID,
		Attempt: order.Attempt, SessionID: order.SessionID,
		Type: InboxWorkerFailed, Reason: code,
		IdempotencyKey: "unattended-failed:" + order.SessionID,
		Now:            time.Now().UTC(),
	})
	if err != nil {
		a.log.Warn("relay: 无人值守执行失败没能写进收件箱",
			zap.String("workOrder", order.ID), zap.String("code", code), zap.Error(err))
		return
	}
	if created {
		a.notifyActionInbox(event)
	}
}

func (a *App) failUnattendedWorkOrder(
	ctx context.Context,
	owner string,
	order WorkOrder,
	reason string,
) {
	if order.ID == "" {
		return
	}
	current, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, order.ID)
	if err != nil || !found {
		return
	}
	switch current.State {
	case WorkOrderDispatching, WorkOrderRunning:
	default:
		// 已经被别的路径结算过了（用户取消、租约回收）。不覆盖已有终态：
		// 后写的那一条会把真正的原因盖掉。
		return
	}
	current.State = WorkOrderFailed
	if _, updateErr := a.actionRuntime.UpdateWorkOrder(ctx, current); updateErr != nil {
		a.log.Warn("relay: 无人值守执行失败后未能落终态",
			zap.String("workOrder", order.ID), zap.String("reason", reason),
			zap.Error(updateErr))
	}
}

func (a *App) releaseUnattendedClaim(owner string, claim ResourceClaim) {
	if a.actionRuntime == nil || claim.ID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.actionRuntime.ReleaseClaim(
		ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner,
	); err != nil {
		a.log.Warn("relay: 无人值守执行的资源认领未能释放",
			zap.String("claim", claim.ID), zap.Error(err))
	}
}

// 无人值守执行的失败码。**只回码，不回文案**——界面按码组句，认不出的码走兜底。
//
// 超时必须自成一码：它和「目标机不可达」「结果形状不对」对用户的意思
// 完全不同——超时意味着这一步真的干了一段时间的活，工作区里很可能留着没提交的改动。
// 2026-08-28 实际运行验证：ui_handoff 撞满 30 分钟被收割，worktree 里躺着 10 处未提交改动，
// 而系统只知道「失败」，既没告诉用户去看那个目录，也没告诉下一次尝试它面对的是脏现场。
const (
	unattendedFailureTimeout     = "unattended_timeout"
	unattendedFailureUnreachable = "unattended_target_unreachable"
	unattendedFailureScopeDenied = "unattended_scope_denied"
	// 目标电脑被标成了环境机 / 生产机：不是授权问题，处置是换一台开发机。
	unattendedFailureMachinePurpose = "unattended_machine_purpose"
	unattendedFailureBadShape       = "unattended_bad_shape"
	unattendedFailureProcess        = "unattended_process_failed"
	unattendedFailureStopped        = "unattended_stopped"
	unattendedFailureNotStarted     = "unattended_not_started"
	unattendedFailureReportLost     = "unattended_report_lost"
	unattendedFailureUnknown        = "unattended_failed"
)

// unattendedFailureCodeOf 与 unattendedFailureMessage 同源同分支：一句话给调用方，
// 一个码给界面。两者分开列会漂，所以判据写在一起、就近对照。
func unattendedFailureCodeOf(err error) string {
	switch {
	case err == nil:
		return ""
	case strings.Contains(err.Error(), headlessStoppedMessage):
		return unattendedFailureStopped
	case errors.Is(err, errHeadlessLeadTimeout):
		return unattendedFailureTimeout
	case errors.Is(err, errHeadlessLeadUnavailable):
		return unattendedFailureUnreachable
	case errors.Is(err, errHeadlessLeadScopeDenied):
		return unattendedFailureScopeDenied
	case errors.Is(err, errHeadlessLeadMachinePurpose):
		return unattendedFailureMachinePurpose
	case errors.Is(err, errHeadlessLeadBadShape):
		return unattendedFailureBadShape
	case errors.Is(err, errHeadlessLeadProcessFailed):
		return unattendedFailureProcess
	}
	return unattendedFailureUnknown
}

// unattendedFailureMessage 把内部错误翻成调用方读得懂的一句话。
//
// 不外泄机器、工作区与提示词——委托回执的暴露面是白名单制，失败原因也不例外。
func unattendedFailureMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case strings.Contains(err.Error(), headlessStoppedMessage):
		return headlessStoppedMessage
	}
	switch {
	case errors.Is(err, errHeadlessLeadTimeout):
		return "无人值守执行超出时间预算，已收割进程"
	case errors.Is(err, errHeadlessLeadUnavailable):
		return "目标机当前不可达，未能启动无人值守执行"
	case errors.Is(err, errHeadlessLeadScopeDenied):
		return "目标机、智能体或工作区已不在当前授权范围内"
	case errors.Is(err, errHeadlessLeadMachinePurpose):
		return "目标电脑带有「不派活」的用途，不用来跑智能体"
	case errors.Is(err, errHeadlessLeadBadShape):
		return "执行方多次未按调用方声明的结果契约输出"
	case errors.Is(err, errHeadlessLeadProcessFailed):
		return "执行方进程未能正常完成"
	}
	return "无人值守执行未能完成"
}

// workerWorkspaceAndGateLines 是「你在哪儿干活」与「门跑不动怎么办」两段。
//
// ── B3 ──────────────────────────────────────────────────────────────────────
// 2026-08-29 生产实况：`stopdetail-regression` 为了避开工作区冲突自建了一个 clone，
// 而它的 `remote.origin.url` 指向本机另一个目录（`/home/you/Projects/robin`）。
// 于是 fetch 不到真远端的分支 → 报告「远端不存在 release/v0.6.3」；
// `gh` 解析不出 GitHub 仓库 → 归因成「GitHub CLI 当前 token 无效」。
// 两条都是**假事实**，而它据此「稳妥地」不开 PR——同一场里另外两个节点在同一台机器上
// 开出了 / #351，token 好得很。纪律是对的（不擅自换 base），前提是错的。
//
// 根子是平台的资源模型缺口（B1：同机同目录的锁让它没处干活），修 B1 的同时把这一头也堵上：
// 与其让它自己想办法，不如把「你可以在哪里干活」说死。
//
// ── B4 ──────────────────────────────────────────────────────────────────────
// 同一场里，`make test` 退出码 2、`go test ./...` 退出码 1，原因是沙箱不能监听端口、
// 没有数据库 DSN——于是 **324 个用例静默 SKIP**。独立审查看到的是「有 SKIP」，
// 按「全门命令零退出、无 SKIP」判证据不足（**审查是对的**）。
// 事后在正常环境复核：两个 PR 的门实际上零 FAIL、零 SKIP，完全达标。
//
// 错的既不是执行体也不是审查，是**没有人发现「跳过」和「通过」被当成了一回事**。
// 这正是本仓那条老教训的另一个版本：没设 DSN 的用例会静默跳过，本地全绿骗不过 CI。
// workerReadOnlyBoundaryLines 说清**只读的对象是什么**。
//
// 🔴 只在真的拿到只读档时出现，而且要与 leadplan schema 里 readOnly 那一条逐字同义——
// 两处说法不一致，等于把矛盾从「领队与执行体之间」搬到「任务书内部」。
//
// 为什么非说不可：不说，「只读」就有两种读法，而两种读法都能从任务书里找到依据。
// 2026-09-04 实际运行验证（ap_3616312c）：独立审查按其中一种读法把命令输出存进临时目录
// 逐条比对，事实核对 40/40 全过；领队按另一种读法判它违约、打回返工——
// 十二分钟与一次执行体调用，花在一句谁都没定义过的话上。
func workerReadOnlyBoundaryLines(readOnly bool) string {
	if !readOnly {
		return ""
	}
	return "🔒 **这一步是只读的——「只读」说的是你要核对的那些东西**：" +
		"仓库里的文件与提交、远端分支、工作区的内容，一个都不许改" +
		agenttext.T(agenttext.ZH, "orchestrator.worker.read_only_operations", nil) +
		"它**不包括你自己的中间笔记**：把命令输出存到系统临时目录（`mktemp -d` 出来的那种）" +
		"里再逐条比对，不算违反只读，也不必为此请示。但别把笔记写进任何一个仓库、" +
		"工作区或它们的父目录——那会让你要核对的现场自己变了样。\n" +
		"📝 证据引用优先写**命令与它的退出码**（`cmd:git ls-remote --heads origin … → exit 0, 0 lines`）：" +
		"那是可核对的形态，而且不需要落任何文件。\n" +
		"⚠ 如果这一步的目标里写了比这更严的话（例如「不得创建任何文件」），照它做；" +
		"那时就别再落任何中间文件，把逐条结果直接写进报告正文与证据引用。\n\n"
}

func workerWorkspaceAndGateLines() string {
	return "📒 **报告里的 evidence_refs 要填**：把这一步的证据逐条列进去——跑过的命令与它的" +
		"退出码、产出文件或日志的路径、提交与 PR 的链接。写在正文里不算：那份东西没法被机器" +
		"核对，下一个人只能靠读你写的文字来相信你。填在末尾那个报告尾块里（见下）。" +
		"条数有上限：evidence_refs 最多 64 条、follow_ups 32 条、decision_requests 16 条、changes 32 条；" +
		"逐条明细多过上限时，把最能证明结论的放前面，其余写进正文的「证据」一节——" +
		"超出的部分不会丢（会随全文留存），也不会改变这一步的结果。\n\n" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_4", nil) + sessiontools.DisplayName("check_host") + agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_5", nil) +
		"进程与端口。任务书要你「跑完把 dev server 关掉」「确认无残留」时，关掉之后用它核实端口与进程，" +
		"把它的回答写进证据；别把「沙箱里看不见」写成「不存在」。\n\n" +
		"📁 **你就在为你留好的那个工作目录里干活**：它已经为这一步独占，" +
		"没有别人会同时动它。不要另外 clone 一份、不要把仓库复制到别处、" +
		"也不要在别的目录里建一个「干净的副本」——那样得到的 origin 会指向本机的另一个目录，" +
		"你会 fetch 不到真远端的分支、`gh` 也认不出这是哪个 GitHub 仓库，" +
		"而报出来的会是「远端没有这个分支」「token 无效」这类**看起来很真的假事实**。" +
		"如果你确实需要一个独立的工作副本（比如要同时切两个分支），" +
		"用 `git worktree add` 从**当前这个仓库**开，用完自己收掉。\n\n" +
		"🚦 **门禁证据要分得清「跑过并通过」和「跳过」**：报告里逐条写明命令、退出码，" +
		"以及 PASS / SKIP / FAIL 各多少。退出码 0 不等于门过了——" +
		"缺数据库、缺网络、沙箱不能监听端口时，成套用例会**静默跳过**而退出码照样是 0，" +
		"那时你交上去的「全绿」会被下一个人当成通过。\n" +
		"⚠ 门跑不动就**在动手之前说**：先确认它依赖的东西（数据库连接串、能不能监听端口、" +
		agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_6", nil) + sessiontools.DisplayName("request_decision") + agenttext.T(agenttext.ZH, "ecomcp.prompt.fragment_7", nil) +
		"或者在报告里如实写「这个门在这台机器上跑不起来，原因是 X」。" +
		"跑到门口才发现跳过了几百个用例，那一轮的证据就白攒了。\n\n"
}
