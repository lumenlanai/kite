// 模型清单里的名字（取值 → 人能读的名字，例如 Opus 5.5、DeepSeek-V4.1-Flash）。
// 名字全部来自后台：这台电脑上报的智能体登记（supportedAgents[].modelLabels）、模型清单接口、就绪检查里的清单；
// 后者新鲜、盖住前者。三处都没有就是空表，调用方原样显示取值，不按型号猜名字。
import { useAgentReadinessStore } from '../stores/agentReadiness'
import { useFleetStore } from '../stores/fleet'
import { useRunOptionsStore } from '../stores/runOptions'

export function useModelLabels() {
  const readiness = useAgentReadinessStore()
  const fleet = useFleetStore()
  const runOptions = useRunOptionsStore()

  /** 某台电脑上某个入口的名字表。 */
  function labelsFor(machineId: string | null | undefined, agent: string | null | undefined): Record<string, string> {
    const out: Record<string, string> = {}
    if (!machineId || !agent) return out
    Object.assign(out, fleet.machines.find((m) => m.id === machineId)?.supportedAgents?.find((a) => a.name === agent)?.modelLabels)
    Object.assign(out, runOptions.models.find((r) => r.machineId === machineId && r.agent === agent)?.modelLabels)
    for (const m of readiness.of(machineId, agent)?.catalog?.models ?? []) if (m.label) out[m.id] = m.label
    return out
  }

  /** 不指定电脑：把所有电脑上这个入口的名字并起来，按电脑编号顺序、先到先得（设置页的分档没有「在哪台电脑上」这一维）。 */
  function labelsForAgent(agent: string | null | undefined): Record<string, string> {
    const out: Record<string, string> = {}
    if (!agent) return out
    const ids = new Set([...fleet.machines.map((m) => m.id), ...Object.values(readiness.results).map((r) => r.machineId)])
    for (const id of [...ids].sort()) {
      for (const [value, label] of Object.entries(labelsFor(id, agent))) if (!(value in out)) out[value] = label
    }
    return out
  }

  return { labelsFor, labelsForAgent }
}
