// 模型清单里的名字（取值 → 人能读的名字，例如 DeepSeek-V4.1-Flash）。
// 来源是就绪检查仓里这台电脑 × 这个入口的最新清单；没查过就是空表，调用方退回 modelDisplayName 的通用写法。
import { useAgentReadinessStore } from '../stores/agentReadiness'

export function useModelLabels() {
  const store = useAgentReadinessStore()

  /** 某台电脑上某个入口的清单名字表。 */
  function labelsFor(machineId: string | null | undefined, agent: string | null | undefined): Record<string, string> {
    const out: Record<string, string> = {}
    for (const m of store.of(machineId, agent)?.catalog?.models ?? []) if (m.label) out[m.id] = m.label
    return out
  }

  /** 不指定电脑：把所有已查过的电脑上这个入口的清单名字并起来（设置页的分档没有「在哪台电脑上」这一维）。 */
  function labelsForAgent(agent: string | null | undefined): Record<string, string> {
    const out: Record<string, string> = {}
    if (!agent) return out
    for (const r of Object.values(store.results)) {
      if (r.agent !== agent) continue
      for (const m of r.catalog?.models ?? []) if (m.label && !out[m.id]) out[m.id] = m.label
    }
    return out
  }

  return { labelsFor, labelsForAgent }
}
