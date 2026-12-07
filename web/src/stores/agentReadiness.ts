// 就绪检查结果仓：每台电脑 × 每个入口只存最新一份，整份替换，不和旧结果合并。
// 结果来自 relay 推来的 agent.readiness 帧，或主动请求一次检查的回包；过期（expiresAt）后开对话前重查一次，不轮询。
import { defineStore } from 'pinia'
import { reactive } from 'vue'
import { checkAgentReadiness, isReadiness } from '../api/agentReadiness'
import { readinessExpired } from '../util/agentReadiness'
import type { AgentReadiness } from '../wire/events'

const keyOf = (machineId: string, agent: string) => `${machineId}\n${agent}`

export const useAgentReadinessStore = defineStore('agentReadiness', () => {
  const results = reactive<Record<string, AgentReadiness>>({})
  const checking = reactive<Record<string, boolean>>({})
  const inflight = new Map<string, Promise<AgentReadiness | null>>()

  function of(machineId: string | null | undefined, agent: string | null | undefined): AgentReadiness | null {
    return machineId && agent ? (results[keyOf(machineId, agent)] ?? null) : null
  }
  function isChecking(machineId: string | null | undefined, agent: string | null | undefined): boolean {
    return !!machineId && !!agent && !!checking[keyOf(machineId, agent)]
  }

  /** 收一份结果：残缺的丢掉；比已有的更旧的丢掉；其余整份替换。 */
  function apply(r: unknown): void {
    if (!isReadiness(r)) return
    const k = keyOf(r.machineId, r.agent)
    const cur = results[k]
    if (cur && cur.checkedAt > r.checkedAt) return
    results[k] = r
  }

  /** 重查一次；同一台电脑同一个入口同时只发一个请求。拿不到就保留现状（不编造结果）。 */
  function check(machineId: string, agent: string): Promise<AgentReadiness | null> {
    const k = keyOf(machineId, agent)
    const running = inflight.get(k)
    if (running) return running
    checking[k] = true
    const p = checkAgentReadiness(machineId, agent)
      .then((r) => {
        if (r) apply(r)
        return r
      })
      .finally(() => {
        inflight.delete(k)
        checking[k] = false
      })
    inflight.set(k, p)
    return p
  }

  /** 打开新对话 / 开始之前：没有结果或已过期才查。 */
  function ensure(machineId: string, agent: string, now = Date.now()): Promise<AgentReadiness | null> {
    const cur = of(machineId, agent)
    return readinessExpired(cur, now) ? check(machineId, agent) : Promise.resolve(cur)
  }

  return { results, of, isChecking, apply, check, ensure }
})
