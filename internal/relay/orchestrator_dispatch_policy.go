package relay

import (
	"strconv"
	_ "time/tzdata"
)

const (
	orchestratorDefaultPolicyEffect = "deny"

	maxOrchestratorPolicyListItemSize = 64

	defaultOrchestratorQuotaStaleAfterSeconds = 120

	// 重探节奏与陈旧判定拆成两个数。
	//
	// 此前只有 StaleAfterSeconds 一个参数，被两件事共用：一是决定要不要重探（性能），
	// 二是决定数据算不算陈旧、进而触发 onUnavailable（安全）。所以不每 2 分钟重探，
	// 数据就会被判陈旧、进而拒绝派发——而单纯把 120 改大是错的：那等于放松陈旧判定，
	// 拿超额派发换加载速度。
	//
	// 要害在于**额度不会自己下降**。它下降只有两种情况：云鸢派的执行智能体跑完了
	// （云鸢完全知情，跑完即标脏、下次派发前刷新），或用户自己在别处用了同一账号
	// （云鸢看不见）。兜底时限只需要兜住后一种，分钟级足够；对前一种用轮询去猜纯属浪费。
	defaultOrchestratorQuotaRefreshAfterSeconds = 900
)

var orchestratorWeekdays = map[string]int{
	"mon": 0,
	"tue": 1,
	"wed": 2,
	"thu": 3,
	"fri": 4,
	"sat": 5,
	"sun": 6,
}

type OrchestratorDispatchPolicy struct {
	DefaultEffect string                    `json:"defaultEffect"`
	MachineRules  []OrchestratorMachineRule `json:"machineRules"`
	AgentRules    []OrchestratorAgentRule   `json:"agentRules"`
	// AccountRules only store an optional concurrency cap for an irreversible daemon-issued
	// account id. The set of machines is rebuilt from their current login state.
	AccountRules []OrchestratorAccountRule `json:"accountRules"`
	RoutingRules []OrchestratorRoutingRule `json:"routingRules"`
}

type OrchestratorMachineRule struct {
	MachineID          string `json:"machineId"`
	Enabled            bool   `json:"enabled"`
	MaxParallelWorkers int    `json:"maxParallelWorkers"`
}

type OrchestratorAgentRule struct {
	MachineID          string                  `json:"machineId"`
	Agent              string                  `json:"agent"`
	Enabled            bool                    `json:"enabled"`
	Quota              OrchestratorQuotaPolicy `json:"quota"`
	MaxParallelWorkers int                     `json:"maxParallelWorkers"`
	// MinStartIntervalSeconds 是两次**派工单**之间的最小间隔。与 MaxParallelWorkers 同一个口径：
	// 只看执行智能体的启动，用户自己在这台机器上开的会话不计入，也不会因此挡住派单。
	MinStartIntervalSeconds int                      `json:"minStartIntervalSeconds"`
	Routing                 OrchestratorRoutingHints `json:"routing"`
	// Model / Effort 是这台机器上这一家**默认按什么跑**（都可空 = 按 CLI 自己的默认）。
	//
	// 🔴 它们是**结构化的值，不是说明**：会原样进目标机的命令行，所以必须填那家 CLI 认的标识。
	// 这一条是被真机推翻出来的——用户在「路由说明」里写「使用opus 4.8 max」，而 copilot 上只有
	// `claude-opus-4.8` 这一个写法有效（`opus-4.8` / `claude-opus-4-8` / `claude-4.8-opus` 全被拒）。
	// 让领队从自然语言里转译，转出来的值目标 CLI 一个都不认识；让用户直接填准确值，才不依赖模型发挥。
	//
	// 取用顺序：计划节点写了用节点的 → 否则用这里的 → 都没有就按目标机默认（三层都空时**不带**
	// 这两个参数，见 resolveActionRunOptions）。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type OrchestratorAccountRule struct {
	AccountID          string               `json:"accountId"`
	MaxParallelWorkers int                  `json:"maxParallelWorkers"`
	Schedule           OrchestratorSchedule `json:"schedule"`
}

type OrchestratorSchedule struct {
	Timezone string                       `json:"timezone"`
	Windows  []OrchestratorScheduleWindow `json:"windows"`
}

type OrchestratorScheduleWindow struct {
	Weekdays []string `json:"weekdays"`
	Start    string   `json:"start"`
	End      string   `json:"end"`
}

type OrchestratorQuotaPolicy struct {
	Thresholds []OrchestratorQuotaThreshold `json:"thresholds"`
	// StaleAfterSeconds 管**安全**：读到的额度超过这个时长就算陈旧，按 OnUnavailable 处理。
	StaleAfterSeconds int `json:"staleAfterSeconds"`
	// RefreshAfterSeconds 管**性能**：额度池隔多久主动刷新一次。它只用来兜住云鸢看不见的
	// 那类消耗（用户自己在别处用了同一账号）；云鸢自己派出去的消耗走「跑完即标脏」，
	// 在真正要用的那一刻刷新，比任何轮询节奏都新鲜。0 = 用默认。
	RefreshAfterSeconds int    `json:"refreshAfterSeconds,omitempty"`
	OnUnavailable       string `json:"onUnavailable"`
}

type OrchestratorQuotaThreshold struct {
	WindowMinutes  int `json:"windowMinutes"`
	MaxUsedPercent int `json:"maxUsedPercent"`
}

type OrchestratorRoutingHints struct {
	Priority  int      `json:"priority"`
	SuitedFor []string `json:"suitedFor"`
	AvoidFor  []string `json:"avoidFor"`
	Notes     string   `json:"notes"`
}

type OrchestratorRoutingRule struct {
	ID               string                       `json:"id"`
	TaskKinds        []string                     `json:"taskKinds"`
	PreferredTargets []OrchestratorDispatchTarget `json:"preferredTargets"`
	Fallback         string                       `json:"fallback"`
}

type OrchestratorDispatchTarget struct {
	MachineID string `json:"machineId"`
	Agent     string `json:"agent"`
}

func defaultOrchestratorDispatchPolicy() OrchestratorDispatchPolicy {
	return OrchestratorDispatchPolicy{
		DefaultEffect: orchestratorDefaultPolicyEffect,
		MachineRules:  []OrchestratorMachineRule{},
		AgentRules:    []OrchestratorAgentRule{},
		AccountRules:  []OrchestratorAccountRule{},
		RoutingRules:  []OrchestratorRoutingRule{},
	}
}

func parsePolicyClock(value string) (int, bool) {
	if len(value) != 5 || value[2] != ':' {
		return 0, false
	}
	hour, errHour := strconv.Atoi(value[:2])
	minute, errMinute := strconv.Atoi(value[3:])
	if errHour != nil || errMinute != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}
