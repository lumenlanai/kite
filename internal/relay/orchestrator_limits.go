package relay

import (
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

const maxDelegateCallerSkillRunes = 16384
const delegateDecisionSessionPrefix = "ds_"

const (
	systemOrchestratorMaxParallelWorkers      = 16
	systemOrchestratorMaxAttemptsPerWorkOrder = 10
	systemOrchestratorMaxDelegationDepth      = 1
)

// OrchestratorMethodologyRef identifies one immutable management methodology pack.
type OrchestratorMethodologyRef = ext.OrchestratorMethodologyRef

type OrchestratorLimits = ext.OrchestratorLimits

const profileReasonLeadAgentCannotOrchestrate = "lead_agent_cannot_orchestrate"

// leadAgentCannotOrchestrate 判断一个智能体能否当领队。
//
// 一次性任务形态（起会话必须带上要做的事、跑完即退）没有工具面也不可续接：它当不了领队。
// 设置面据此拒绝保存，起领队会话前再兜一次——两道门都在**任何副作用之前**。
func leadAgentCannotOrchestrate(agent string, caps *wire.AgentCaps) bool {
	if spec, known := wire.VendorSpecByName(agent); known && spec.OneShotTask {
		return true
	}
	return !agentCanHoldLeadPlanShape(agent, caps)
}

// agentCanHoldLeadPlanShape 回答「这一家交得回一份**形状合法**的计划吗」。
//
// 🔴 当领队要的不只是「能一次性调用」，还得**稳定交回那个 JSON 对象**。四家能按 schema
// 约束输出，其余靠 relay 自校验加重试兜——而兜不住的那一家就不该出现在可选清单里。
//
// 2026-09-03 实际运行验证：用户在「换个方式办」面板里把领队换成 opencode，
// 随后 lead#8 连续两轮「领队产出形状不合法：不是要求的 JSON 结构：invalid character 'æ'」
// → invalid_result_shape，391 秒白跑，而选项列表里没有任何提示说这一家当不了领队。
//
// 与「接不接得了只读活」（agentCanTakeReadOnlyWork）是同一类事实：各家形态差异里
// **用户会直接撞上**的那几条，要在选之前就说清楚，不能等它跑两轮再说。
func agentCanHoldLeadPlanShape(agent string, caps *wire.AgentCaps) bool {
	return dispatchPhaseFacts(agent, caps).PhaseShape != wire.AgentPhaseShapeNoLeadPlan
}

// dispatchPhaseFacts supplies the former relay rules only for legacy daemons that
// cannot report these facts. Remove this fallback after those daemons retire.
func dispatchPhaseFacts(agent string, caps *wire.AgentCaps) wire.AgentCaps {
	if caps != nil && caps.PhaseShape != "" {
		return *caps
	}
	legacy := wire.AgentCaps{PhaseShape: wire.AgentPhaseShapeGeneric, ReadOnlyWork: true}
	if wire.VendorOf(agent) == "opencode" {
		legacy.PerModelEfforts = true
		if strings.EqualFold(strings.TrimSpace(agent), "opencode") {
			legacy.PhaseShape = wire.AgentPhaseShapeNoLeadPlan
			legacy.ReadOnlyWork = false
		}
	}
	return legacy
}

func (a *App) reportedDispatchCaps(machineID, agent string) *wire.AgentCaps {
	if a.registry == nil || machineID == "" || agent == "" {
		return nil
	}
	info, _ := a.reportedAgentInfo(machineID, agent)
	return info.Caps
}
