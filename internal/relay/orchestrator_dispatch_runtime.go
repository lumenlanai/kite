package relay

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	ActionQuotaFresh       = "fresh"
	ActionQuotaStale       = "stale"
	ActionQuotaUnsupported = "unsupported"
	ActionQuotaUnavailable = "unavailable"
)

const (
	ActionAccountDetected    = "detected"
	ActionAccountNotLoggedIn = "not_logged_in"
	ActionAccountUnsupported = "unsupported"
	ActionAccountUnavailable = "unavailable"
)

const (
	ActionDispatchMachineDenied    = "machine_denied"
	ActionDispatchAgentDenied      = "agent_denied"
	ActionDispatchMachineOffline   = "machine_offline"
	ActionDispatchAgentUnavailable = "agent_unavailable"
	// ActionDispatchNoReportChannel：这台机器上这一家交不回工作报告。
	// 与 agent_unavailable 分开是有意的：那条说的是「没装」，这条说的是「装了但交不回结果」，
	// 用户要做的事完全不同（前者去装，后者去改派）。
	ActionDispatchNoReportChannel = "no_report_channel"
	// ActionDispatchWorkspaceUnreachable：这台机器上没有这场行动的工作区。
	// 行动的工作区绑在发起它的那台机器上，跨机降级时目标机未必有同一条路径——
	// 此前这件事要等到派发那一刻向目标机确认工作区才暴露，而那时工单已经建出来了。
	// 它**不是**「待会儿就行」：换一台机器才可能成，等下去不会变。
	ActionDispatchWorkspaceUnreachable = "workspace_unreachable"
	// ActionDispatchNoEligibleTarget —— 计划声明的目标一个都不在此刻的候选清单里。
	//
	// 它与 workspace_unreachable / agent_denied 不同：那些说得出「差在哪」，
	// 而这一条说的是「你写的那个目标此刻根本不存在于清单中」。此前这种情形返回空串，
	// 调用方据此无声判死，排查者手上什么都没有。
	ActionDispatchNoEligibleTarget = "no_eligible_target"
	// ActionDispatchWorkspaceBusy：这一步要用的工作区**正被这场行动自己的另一步占着**
	//
	//
	// 🔴 它与 concurrency_limit 是两回事，混在一起会把人指向一个不存在的旋钮。
	// 2026-08-29 生产实况：额度 4、实际吞吐 1——三个 `concurrencySafe=1 / deps=[]` 的节点
	// 排成了串行，而界面上写着「等待可用名额」。用户照这句话去理解，会想到调大并发额度，
	// 而额度从 4 调到 40 也没有任何用：卡的是 `capacity=1` 的工作区独占锁
	// （同一台机器上的同一个目录，一次只允许一步在动）。
	//
	// 它是「待会儿就行」：占着它的那一步做完就轮到了。
	ActionDispatchWorkspaceBusy    = "workspace_busy"
	ActionDispatchOutsideSchedule  = "outside_schedule"
	ActionDispatchQuotaThreshold   = "quota_threshold"
	ActionDispatchQuotaStale       = "quota_stale"
	ActionDispatchQuotaUnavailable = "quota_unavailable"
	// ActionDispatchAccountUnconfirmed：daemon 声明支持账号识别、但这一轮无法确认身份。
	// 身份未知时不能假定“没有账号级排班/并发规则”，否则一次探测失败就会绕过账号硬门。
	ActionDispatchAccountUnconfirmed = "account_unconfirmed"
	ActionDispatchDecisionRequired   = "decision_required"
	ActionDispatchConcurrency        = "concurrency_limit"
	ActionDispatchProjectLimit       = "project_concurrency_limit"
	ActionDispatchMachineLimit       = "machine_concurrency_limit"
	ActionDispatchAgentLimit         = "agent_concurrency_limit"
	ActionDispatchAccountLimit       = "account_concurrency_limit"
	ActionDispatchCooldown           = "start_cooldown"

	// 以下两条此前没有自己的码：无人值守 scope 闸拒掉的工单
	// 一路掉进 dispatchWaitCodeFor 的默认分支，被说成「没有满足条件的执行目标」，
	// 界面再翻成「现在没有空闲的执行名额，会在腾出名额后自动接着做」。
	// 两句话都不成立——不是名额问题，也不会自动接着做。
	//
	// 它们和上面所有码有一条根本区别：**等下去不会变好**。
	// 名额、冷却、额度、离线都可能自己恢复；这两条只有人介入才会变。
	ActionDispatchNeedsHuman = "needs_human"
	// ActionDispatchMachinePurpose：目标电脑被用户标成了环境机 / 生产机（· S2-14）。
	// 不是授权问题，也不是名额问题；等下去不会变好，要用户换一台开发机或改电脑的用途。
	ActionDispatchMachinePurpose  = "machine_kind_not_dispatchable"
	ActionDispatchScopeNotGranted = "scope_not_granted"
	// ActionDispatchScopeDenied：用户**明确拒绝**了这一步的关键变更。
	//
	// 🔴 它与上面两条的区别是「问过了，答案是不」。领队据它重新安排或收口，
	// 而不是拿一个泛泛的「失败」继续瞎改派；推进也不再重复问同一件事——
	// 用户拒绝过的东西被反复端到面前，是最快耗尽信任的一种做法。
	ActionDispatchScopeDenied = "scope_denied"
	// ActionDispatchReadOnlyUnsupported：这一家在只读档下干不成只读的活。
	//
	// 🔴 它此前借用 no_report_channel（「交不回结果」），而那句话是假的：它交得回结果，
	// 只是只读档在它那儿是靠「所有权限请求一律拒绝」实现的，连 git status 都过不去。
	// 借来的码把领队引向错误的结论——2026-09-03 生产上，同一个只读审查节点被领队
	// 连着三轮派给同一家，每轮 3 秒失败，中间各垫一次 4–7 分钟的评估：
	// relay 回给它的原因根本不指向真正的约束，它从失败里学不到东西。
	//
	// 换一家就成，所以它不是「等一等」。
	ActionDispatchReadOnlyUnsupported = "read_only_unsupported"
	// ActionDispatchBlockedDependency：还有步骤没做完，却一步都开不了工——
	// 它们等的那一步没做成。等下去不会变好。
	ActionDispatchBlockedDependency = "blocked_dependency"
	// ActionDispatchAttemptLimit：这一步的自动重来已到上限，派发前就按失败收下。
	ActionDispatchAttemptLimit = "attempt_limit"
)

const (
	ActionCapacityOwner   = "owner"
	ActionCapacityProject = "project"
	ActionCapacityMachine = "machine"
	ActionCapacityAgent   = "agent"
	ActionCapacityAccount = "account"
)

// ActionCapacitySnapshot keeps every hard-limit dimension independently observable. A zero
// configured machine/agent/account limit is represented as Unlimited with Remaining=-1; zero is
// never silently converted into a denial for those optional policy layers.
type ActionCapacitySnapshot struct {
	Used      int  `json:"used"`
	Reserved  int  `json:"reserved"`
	Limit     int  `json:"limit"`
	Remaining int  `json:"remaining"`
	Unlimited bool `json:"unlimited,omitempty"`
}

type ActionCapacityBlocker struct {
	Scope     string `json:"scope"`
	Code      string `json:"code"`
	Used      int    `json:"used"`
	Reserved  int    `json:"reserved"`
	Limit     int    `json:"limit"`
	Remaining int    `json:"remaining"`
}

// ActionResourceTargetSnapshot is the owner-scoped, safe projection exposed to a project lead.
// It deliberately contains only Kite capability and normalized quota fields.
type ActionResourceTargetSnapshot struct {
	caps         *wire.AgentCaps
	MachineID    string `json:"machineId"`
	Agent        string `json:"agent"`
	Vendor       string `json:"vendor"`
	AccountID    string `json:"accountId,omitempty"`
	AccountLabel string `json:"accountLabel,omitempty"`
	// AccountDiscoveryStatus distinguishes a verified empty login state from probe failure. It is
	// a stable relay projection; provider messages and credential material never cross this wire.
	AccountDiscoveryStatus string `json:"accountDiscoveryStatus,omitempty"`
	AccountLimit           int    `json:"accountLimit,omitempty"`
	Online                 bool   `json:"online"`
	Installed              bool   `json:"installed"`
	Running                int    `json:"running"`
	// OtherRunning 是这台机器上这个智能体**不占执行名额**的在跑会话数（用户自己开的终端、
	// 领队自己的会话）。它们照常烧账号并发，但不参与执行名额仲裁——界面要如实展示两者的区别，
	// 否则用户会把「我自己开着一个终端」误读成「名额被工单占满了」。
	OtherRunning   int                     `json:"otherRunning"`
	Reserved       int                     `json:"reserved"`
	Available      int                     `json:"available"`
	EffectiveLimit int                     `json:"effectiveLimit"`
	QuotaStatus    string                  `json:"quotaStatus"`
	QuotaFetchedAt time.Time               `json:"quotaFetchedAt,omitempty"`
	QuotaBuckets   []wire.AgentQuotaBucket `json:"quotaBuckets,omitempty"`
	// Provider account identity is not currently available from every CLI. Until an irreversible
	// scope identifier exists, the relay must not pretend machine-local observations are global.
	QuotaScopeConfidence string   `json:"quotaScopeConfidence"`
	Priority             int      `json:"priority"`
	SuitedFor            []string `json:"suitedFor,omitempty"`
	AvoidFor             []string `json:"avoidFor,omitempty"`
	RoutingNotes         string   `json:"routingNotes,omitempty"`
	// Model / Effort 是用户在束策略里为这台机器上这一家选好的默认取值（可空）。
	//
	// **不下发 web**：行动页要显示的是「这一步实际按什么跑」，那个值在派发那一刻写进工单，
	// 从工单读才是事实；这里的是设置面的配置，混进资源快照只会让两处说法打架。
	Model  string `json:"-"`
	Effort string `json:"-"`
	// AvailableModels / AvailableEfforts 是这台机器上这一家**还能换成什么**
	// （来自设置页那次探测留下的缓存，可空 = 没探过或那一家列不出）。
	//
	// 🔴 同样**不下发 web**：设置页要的是这一刻现探的事实（那个按钮就是去推翻缓存的），
	// 这里的是给领队看的参考。混成一处只会让两边说法打架。
	AvailableModels  []string `json:"-"`
	AvailableEfforts []string `json:"-"`
	// ModelLabels 是上面默认与可换模型的「取值 → 显示名」，给领队提示词在原值后附上给人看的名字；不下发 web。
	ModelLabels map[string]string `json:"-"`
	Reason      string            `json:"reason,omitempty"`
	// ReportChannel 是 daemon 自报的「这一家在这台机器上交不交得回工作报告」
	// （wire.ReportChannel*，空 = 旧 daemon 没报）。**内部判据，不下发 web**——
	// 用户该看到的是 Reason 翻出来的那句人话。
	ReportChannel string `json:"-"`

	// DSHACP：这台机器声明了能以 ACP 承载 DSH（agent.dsh.acp.v1）。内部判据，不下发 web。
	DSHACP bool `json:"-"`

	Capacities map[string]ActionCapacitySnapshot `json:"capacities"`
	Blocker    *ActionCapacityBlocker            `json:"blocker,omitempty"`
}

type ActionExclusiveResourceSnapshot struct {
	Key         string    `json:"key"`
	ProjectID   string    `json:"projectId"`
	WorkOrderID string    `json:"workOrderId"`
	Attempt     uint32    `json:"attempt"`
	LeaseUntil  time.Time `json:"leaseUntil"`
}

type ActionResourceSnapshot struct {
	ProjectID         string `json:"projectId"`
	ProfileRevision   uint64 `json:"profileRevision"`
	AccountConcurrent int    `json:"accountConcurrent"`
	ProjectConcurrent int    `json:"projectConcurrent"`
	AccountRunning    int    `json:"accountRunning"`
	AccountReserved   int    `json:"accountReserved"`
	// OtherRunning 是该账号名下不占执行名额的在跑会话总数，与 AccountRunning（计费口径，统计全部
	// 在跑会话）并列上报，好让界面把「账号并发用了多少」和「工单名额用了多少」分开讲清楚。
	OtherRunning    int `json:"otherRunning"`
	ProjectRunning  int `json:"projectRunning"`
	ProjectReserved int `json:"projectReserved"`
	// ReservedSlots 是**这场行动**自己还占着的名额：启动时一次性预留，
	// 每起一个执行智能体就划扣一个。它对本行动不构成阻碍（自己的预留不挡自己），
	// 对其它行动才是「这些名额已经有人要了」。
	ReservedSlots      int                               `json:"reservedSlots,omitempty"`
	CapturedAt         time.Time                         `json:"capturedAt"`
	Targets            []ActionResourceTargetSnapshot    `json:"targets"`
	ExclusiveResources []ActionExclusiveResourceSnapshot `json:"exclusiveResources"`
	RoutingRules       []OrchestratorRoutingRule         `json:"routingRules,omitempty"`

	accountLimitCode           string
	liveClaimedAccount         int
	liveClaimedProject         int
	liveClaimedMachine         map[string]int
	liveClaimedTarget          map[string]int
	liveClaimedDetectedAccount map[string]int
	runningByMachine           map[string]int
	runningByDetectedAccount   map[string]int
}

// OrchestratorDispatchFacts is an immutable evaluation input. Callers must read the newest profile
// immediately before constructing it; ActionProject snapshots never carry a stale DispatchPolicy.
type OrchestratorDispatchFacts struct {
	Now              time.Time
	TaskKind         string
	AccountLimit     int
	AccountLimitCode string
	// AccountUnlimited：账号并发不限。AccountLimit 此时是折算出来的大数（只给容量运算用），领队看到的账号层标 Unlimited。
	AccountUnlimited        bool
	ProjectLimit            int
	AccountRunning          int
	AccountReserved         int
	ProjectRunning          int
	ProjectReserved         int
	MachineRunning          int
	MachineReserved         int
	AgentRunning            int
	AgentReserved           int
	DetectedAccountRunning  int
	DetectedAccountReserved int
	// LastAgentStartAt 是该机器 × 该智能体上**最近一次执行会话**的启动时刻，
	// 口径与执行名额一致：用户自己开的终端、领队自己的会话都不参与冷却计时。
	// 冷却是「云鸢派出去的活别扎堆」，不是「这台机器上这个智能体最近有没有被人用过」。
	LastAgentStartAt time.Time
	// LeadOwnHand 说明这一次求值问的是「**领队亲自动手**做用户批准过的那一步」，
	// 而不是「把活派给一个执行体」。
	//
	// 🔴 它只放开一件事：**接不接日常派单**这个开关（agentRule.Enabled）。理由是那个开关
	// 表达的是「别把行动的活派给它」，而领队这一档是用户在设置里亲自选的，它本来就在
	// 规划、评估——那两条路从来不看这个开关（evaluateActionLeadTarget）。批准过的关键变更
	// 由它亲自做，是同一件事的第三段，不该在这里被另一套判据拦下。
	//
	// 其余每一条照旧：机器要启用、要在线、要装了、交得回结果、账号确认、排班、额度、
	// 并发、冷却、工作区——一条都不少。放开的是「日常不接单」，不是「什么都不查」。
	//
	// 领队可以被禁用为委托执行目标。选择自领时也必须检查执行目标策略。
	LeadOwnHand bool `json:"leadOwnHand,omitempty"`
	Target      ActionResourceTargetSnapshot
}

type OrchestratorDispatchDecision struct {
	Allowed        bool                              `json:"allowed"`
	Reason         string                            `json:"reason,omitempty"`
	EffectiveLimit int                               `json:"effectiveLimit"`
	Available      int                               `json:"available"`
	Capacities     map[string]ActionCapacitySnapshot `json:"capacities"`
	Blocker        *ActionCapacityBlocker            `json:"blocker,omitempty"`
}

func evaluateOrchestratorDispatch(facts OrchestratorDispatchFacts) OrchestratorDispatchDecision {
	policy := defaultOrchestratorDispatchPolicy()
	machineRule, machineFound := orchestratorMachineRule(policy, facts.Target.MachineID)
	agentRule, agentFound := orchestratorAgentRule(policy, facts.Target.MachineID, facts.Target.Agent)
	capacities := map[string]ActionCapacitySnapshot{
		ActionCapacityOwner: ownerCapacity(facts),
		ActionCapacityProject: actionCapacitySnapshot(
			facts.ProjectRunning, facts.ProjectReserved, facts.ProjectLimit, false,
		),
		ActionCapacityMachine: actionCapacitySnapshot(
			facts.MachineRunning, facts.MachineReserved, machineRule.MaxParallelWorkers, true,
		),
		ActionCapacityAgent: actionCapacitySnapshot(
			facts.AgentRunning, facts.AgentReserved, agentRule.MaxParallelWorkers, true,
		),
	}
	accountRule, accountRuleFound := orchestratorAccountRule(policy, facts.Target.AccountID)
	capacities[ActionCapacityAccount] = actionCapacitySnapshot(
		facts.DetectedAccountRunning,
		facts.DetectedAccountReserved,
		facts.Target.AccountLimit,
		true,
	)
	// 领队亲自做那一次同样不看这台机器「接不接日常派单」。
	//
	// 理由与下面那条一样：领队此刻正在这台机器上规划、评估（那两条路从来不看这两个开关），
	// 用户批准的这一步是同一件事的第三段。开关表达的是「别把行动的活派到这里」，
	// 不是「用户亲口批准的这一步也不许做」。machineFound 仍是硬条件。
	if !machineFound || (!machineRule.Enabled && !facts.LeadOwnHand) {
		return denyActionDispatchWithCapacities(ActionDispatchMachineDenied, 0, capacities, nil)
	}
	// 领队亲自做那一次不看「接不接日常派单」这个开关，见 LeadOwnHand。
	// agentFound 仍是硬条件：策略里根本没有这一档时，它的能力与上限都无从谈起。
	if !agentFound || (!agentRule.Enabled && !facts.LeadOwnHand) {
		return denyActionDispatchWithCapacities(ActionDispatchAgentDenied, 0, capacities, nil)
	}
	if !facts.Target.Online {
		return denyActionDispatchWithCapacities(ActionDispatchMachineOffline, 0, capacities, nil)
	}
	if !facts.Target.Installed {
		return denyActionDispatchWithCapacities(ActionDispatchAgentUnavailable, 0, capacities, nil)
	}
	// 交不回工作报告的目标在这里就出局：让它进候选，等于让领队去挑一个注定收不到结果的目标。
	if !targetCanReportWork(facts.Target.ReportChannel, facts.Target.Agent, facts.Target.DSHACP) {
		return denyActionDispatchWithCapacities(ActionDispatchNoReportChannel, 0, capacities, nil)
	}
	if facts.Target.AccountDiscoveryStatus == ActionAccountUnavailable ||
		facts.Target.AccountDiscoveryStatus == ActionAccountNotLoggedIn ||
		(facts.Target.AccountDiscoveryStatus == ActionAccountDetected &&
			strings.TrimSpace(facts.Target.AccountID) == "") {
		return denyActionDispatchWithCapacities(ActionDispatchAccountUnconfirmed, 0, capacities, nil)
	}
	if accountRuleFound && !orchestratorScheduleAllows(accountRule.Schedule, facts.Now) {
		return denyActionDispatchWithCapacities(ActionDispatchOutsideSchedule, 0, capacities, nil)
	}
	if facts.AccountLimit <= 0 {
		return denyActionCapacity(ActionCapacityOwner, accountCode(facts.AccountLimitCode), capacities)
	}
	if facts.ProjectLimit <= 0 {
		return denyActionCapacity(ActionCapacityProject, ActionDispatchProjectLimit, capacities)
	}

	detectedAccountLimited := accountRuleFound && facts.Target.AccountLimit > 0
	limit := minPositive(
		facts.AccountLimit,
		facts.ProjectLimit,
		machineRule.MaxParallelWorkers,
		agentRule.MaxParallelWorkers,
	)
	if detectedAccountLimited {
		limit = minPositive(limit, facts.Target.AccountLimit)
	}
	if limit <= 0 {
		return denyActionCapacity(ActionCapacityProject, ActionDispatchProjectLimit, capacities)
	}

	if reason, conservativeLimit := evaluateActionQuota(
		facts.Target,
		agentRule.Quota,
		nil,
		facts.Now,
	); reason != "" {
		return denyActionDispatchWithCapacities(
			reason, minPositive(limit, conservativeLimit), capacities, nil,
		)
	} else if conservativeLimit > 0 {
		limit = minPositive(limit, conservativeLimit)
		agentCapacity := capacities[ActionCapacityAgent]
		agentLimit := conservativeLimit
		if !agentCapacity.Unlimited {
			agentLimit = minPositive(agentCapacity.Limit, conservativeLimit)
		}
		capacities[ActionCapacityAgent] = actionCapacitySnapshot(
			facts.AgentRunning, facts.AgentReserved, agentLimit, false,
		)
	}
	for _, check := range []struct {
		scope string
		code  string
	}{
		{ActionCapacityOwner, accountCode(facts.AccountLimitCode)},
		{ActionCapacityProject, ActionDispatchProjectLimit},
		{ActionCapacityMachine, ActionDispatchMachineLimit},
		{ActionCapacityAgent, ActionDispatchAgentLimit},
		{ActionCapacityAccount, ActionDispatchAccountLimit},
	} {
		capacity := capacities[check.scope]
		if !capacity.Unlimited && capacity.Remaining < 1 {
			return denyActionCapacity(check.scope, check.code, capacities)
		}
	}

	if agentRule.MinStartIntervalSeconds > 0 &&
		!facts.LastAgentStartAt.IsZero() &&
		facts.Now.Sub(facts.LastAgentStartAt) < time.Duration(agentRule.MinStartIntervalSeconds)*time.Second {
		return denyActionDispatchWithCapacities(ActionDispatchCooldown, limit, capacities, nil)
	}
	return OrchestratorDispatchDecision{
		Allowed: true, EffectiveLimit: limit,
		Available: actionCapacityRemaining(capacities), Capacities: capacities,
	}
}

// effectiveActionScope 是交给模型与无显式目标计划的唯一目标投影。
// 完整快照仍留在 relay 内部供等待、恢复与用户界面解释；被排除的目标及原因不跨进模型上下文。
func effectiveActionScope(snapshot ActionResourceSnapshot) ActionResourceSnapshot {
	allowed := make(map[string]struct{}, len(snapshot.Targets))
	targets := make([]ActionResourceTargetSnapshot, 0, len(snapshot.Targets))
	for _, target := range snapshot.Targets {
		if !target.Online || !target.Installed || target.Reason != "" {
			continue
		}
		target.Reason = ""
		target.Blocker = nil
		// 账号指纹只在 relay 内用于账号级排班/并发聚合；模型只需要知道这个目标已通过硬门。
		target.AccountID = ""
		target.AccountLabel = ""
		target.AccountDiscoveryStatus = ""
		targets = append(targets, target)
		allowed[target.MachineID+"\x00"+target.Agent] = struct{}{}
	}
	snapshot.Targets = targets
	// 路由规则同样可能带着已排除目标的寻址位；只保留仍在有效范围内的 preferredTargets。
	rules := make([]OrchestratorRoutingRule, 0, len(snapshot.RoutingRules))
	for _, rule := range snapshot.RoutingRules {
		preferred := make([]OrchestratorDispatchTarget, 0, len(rule.PreferredTargets))
		for _, target := range rule.PreferredTargets {
			if _, ok := allowed[target.MachineID+"\x00"+target.Agent]; ok {
				preferred = append(preferred, target)
			}
		}
		rule.PreferredTargets = preferred
		if len(preferred) > 0 {
			rules = append(rules, rule)
		}
	}
	snapshot.RoutingRules = rules
	return snapshot
}

func denyActionDispatchWithCapacities(
	reason string,
	limit int,
	capacities map[string]ActionCapacitySnapshot,
	blocker *ActionCapacityBlocker,
) OrchestratorDispatchDecision {
	return OrchestratorDispatchDecision{
		Reason: reason, EffectiveLimit: limit,
		Available: actionCapacityRemaining(capacities), Capacities: capacities, Blocker: blocker,
	}
}

func denyActionCapacity(
	scope string,
	code string,
	capacities map[string]ActionCapacitySnapshot,
) OrchestratorDispatchDecision {
	capacity := capacities[scope]
	blocker := capacityBlocker(scope, code, capacity)
	return denyActionDispatchWithCapacities(code, capacity.Limit, capacities, blocker)
}

func capacityBlocker(
	scope string,
	code string,
	capacity ActionCapacitySnapshot,
) *ActionCapacityBlocker {
	return &ActionCapacityBlocker{
		Scope: scope, Code: code, Used: capacity.Used, Reserved: capacity.Reserved,
		Limit: capacity.Limit, Remaining: capacity.Remaining,
	}
}

// ownerCapacity 是账号层的容量快照：不限时标 Unlimited（不把折算出来的大数暴露给领队）。
func ownerCapacity(facts OrchestratorDispatchFacts) ActionCapacitySnapshot {
	if facts.AccountUnlimited {
		return ActionCapacitySnapshot{Used: max(0, facts.AccountRunning), Reserved: max(0, facts.AccountReserved), Unlimited: true, Remaining: -1}
	}
	return actionCapacitySnapshot(facts.AccountRunning, facts.AccountReserved, facts.AccountLimit, false)
}

func actionCapacitySnapshot(used, reserved, limit int, zeroUnlimited bool) ActionCapacitySnapshot {
	capacity := ActionCapacitySnapshot{
		Used: max(0, used), Reserved: max(0, reserved), Limit: max(0, limit),
	}
	if zeroUnlimited && limit <= 0 {
		capacity.Unlimited = true
		capacity.Remaining = -1
		return capacity
	}
	capacity.Remaining = max(0, capacity.Limit-capacity.Used-capacity.Reserved)
	return capacity
}

func actionCapacityRemaining(capacities map[string]ActionCapacitySnapshot) int {
	remaining := math.MaxInt
	for _, capacity := range capacities {
		if capacity.Unlimited {
			continue
		}
		remaining = min(remaining, capacity.Remaining)
	}
	if remaining == math.MaxInt {
		return -1
	}
	return remaining
}

func evaluateActionQuota(
	target ActionResourceTargetSnapshot,
	agentPolicy OrchestratorQuotaPolicy,
	providerPolicy *OrchestratorQuotaPolicy,
	now time.Time,
) (reason string, conservativeLimit int) {
	policies := []OrchestratorQuotaPolicy{agentPolicy}
	if providerPolicy != nil {
		policies = append(policies, *providerPolicy)
	}

	status := target.QuotaStatus
	// 「这家不导出额度」与「这次没读到额度」是两件事。
	//
	// opencode / codebuddy / trae / deepseek 在 daemon 侧是**显式登记**的 unsupported：
	// 它们根本不提供账户额度这个数。而 onUnavailable 的三个取值（deny / limit_one / ask）
	// 全都以「本该读得到」为前提——把不导出当成读不到，等于因为一家 CLI 少一个可选接口
	// 就把它整个禁用。默认档正是 deny，于是这四家在行动里**一次都派不出去**，
	// 界面还告诉用户「账号额度暂不可用」：额度好好的，不可用的是这个说法。
	//
	// 额度门就此让开，其余的门（并发、冷却、排期、在线、装没装、交不交得回结果）照常。
	if status == ActionQuotaUnsupported {
		return "", 0
	}
	if status == ActionQuotaFresh {
		if target.QuotaFetchedAt.IsZero() ||
			target.QuotaFetchedAt.After(now.Add(actionQuotaMaxFutureSkew)) {
			status = ActionQuotaUnavailable
		} else {
			for _, policy := range policies {
				if now.Sub(target.QuotaFetchedAt) > time.Duration(policy.StaleAfterSeconds)*time.Second {
					status = ActionQuotaStale
					break
				}
			}
		}
	}
	if status == ActionQuotaFresh {
		for _, policy := range policies {
			if actionQuotaThresholdReached(policy, target.QuotaBuckets) {
				return ActionDispatchQuotaThreshold, 0
			}
		}
		return "", 0
	}

	onUnavailable := "limit_one"
	for _, policy := range policies {
		switch policy.OnUnavailable {
		case "deny":
			onUnavailable = "deny"
		case "ask":
			if onUnavailable != "deny" {
				onUnavailable = "ask"
			}
		}
	}
	if status == ActionQuotaStale {
		if onUnavailable == "deny" {
			return ActionDispatchQuotaStale, 0
		}
		if onUnavailable == "ask" {
			return ActionDispatchDecisionRequired, 0
		}
		return "", 1
	}
	if onUnavailable == "deny" {
		return ActionDispatchQuotaUnavailable, 0
	}
	if onUnavailable == "ask" {
		return ActionDispatchDecisionRequired, 0
	}
	if target.Running+target.Reserved >= 1 {
		return ActionDispatchQuotaUnavailable, 1
	}
	return "", 1
}

func actionQuotaThresholdReached(
	policy OrchestratorQuotaPolicy,
	buckets []wire.AgentQuotaBucket,
) bool {
	for _, bucket := range buckets {
		for _, window := range bucket.Windows {
			if window.Unlimited {
				continue
			}
			matched := false
			threshold := math.MaxInt
			for _, candidate := range policy.Thresholds {
				if candidate.WindowMinutes == 0 ||
					int64(candidate.WindowMinutes) == window.WindowDurationMins {
					matched = true
					if candidate.MaxUsedPercent < threshold {
						threshold = candidate.MaxUsedPercent
					}
				}
			}
			if matched && window.UsedPercent >= float64(threshold) {
				return true
			}
		}
	}
	return false
}

func orchestratorMachineRule(
	policy OrchestratorDispatchPolicy,
	machineID string,
) (OrchestratorMachineRule, bool) {
	for _, rule := range policy.MachineRules {
		if rule.MachineID == machineID {
			return rule, true
		}
	}
	return OrchestratorMachineRule{}, false
}

func orchestratorAgentRule(
	policy OrchestratorDispatchPolicy,
	machineID, agent string,
) (OrchestratorAgentRule, bool) {
	for _, rule := range policy.AgentRules {
		if rule.MachineID == machineID && rule.Agent == agent {
			return rule, true
		}
	}
	return OrchestratorAgentRule{}, false
}

func orchestratorAccountRule(
	policy OrchestratorDispatchPolicy,
	accountID string,
) (OrchestratorAccountRule, bool) {
	for _, rule := range policy.AccountRules {
		if rule.AccountID == accountID {
			return rule, true
		}
	}
	return OrchestratorAccountRule{}, false
}

func orchestratorScheduleAllows(schedule OrchestratorSchedule, now time.Time) bool {
	if len(schedule.Windows) == 0 {
		return true
	}
	location, err := time.LoadLocation(schedule.Timezone)
	if err != nil {
		return false
	}
	local := now.In(location)
	currentDay := (int(local.Weekday()) + 6) % 7 // Go Sunday=0; policy Monday=0.
	currentMinute := local.Hour()*60 + local.Minute()
	for _, window := range schedule.Windows {
		start, startOK := parsePolicyClock(window.Start)
		end, endOK := parsePolicyClock(window.End)
		if !startOK || !endOK {
			return false
		}
		for _, dayName := range window.Weekdays {
			day, ok := orchestratorWeekdays[strings.ToLower(dayName)]
			if !ok {
				continue
			}
			if end > start {
				if currentDay == day && currentMinute >= start && currentMinute < end {
					return true
				}
				continue
			}
			if (currentDay == day && currentMinute >= start) ||
				(currentDay == (day+1)%7 && currentMinute < end) {
				return true
			}
		}
	}
	return false
}

func minPositive(values ...int) int {
	minimum := 0
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if minimum == 0 || value < minimum {
			minimum = value
		}
	}
	return minimum
}

// ActionResourceSnapshot 的 JSON：账号并发不限时不暴露折算出来的大数，改标 accountUnlimited:true；解码时还原成可运算的值。
type actionResourceSnapshotAlias ActionResourceSnapshot

type actionResourceSnapshotWire struct {
	actionResourceSnapshotAlias
	AccountUnlimited bool `json:"accountUnlimited,omitempty"`
}

func (s ActionResourceSnapshot) MarshalJSON() ([]byte, error) {
	w := actionResourceSnapshotWire{actionResourceSnapshotAlias: actionResourceSnapshotAlias(s)}
	if s.AccountConcurrent >= accountUnlimitedDispatchCap {
		w.AccountConcurrent, w.AccountUnlimited = 0, true
	}
	return json.Marshal(w)
}

func (s *ActionResourceSnapshot) UnmarshalJSON(data []byte) error {
	var w actionResourceSnapshotWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*s = ActionResourceSnapshot(w.actionResourceSnapshotAlias)
	if w.AccountUnlimited {
		s.AccountConcurrent = accountUnlimitedDispatchCap
	}
	return nil
}
