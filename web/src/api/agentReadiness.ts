// 就绪检查：向 relay 要一次最新的检查结果（同一份结果也会以 agent.readiness 帧推回来）。
// 网页只读结果、不自己判断；失败或没拿到按「查不到」处理，不编一份出来。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { mockReadiness } from './mockReadiness'
import type { AgentReadiness } from '../wire/events'

export async function checkAgentReadiness(machineId: string, agent: string): Promise<AgentReadiness | null> {
  if (import.meta.env.DEV && config.mock) return mockReadiness(machineId, agent)
  try {
    const token = await accessToken()
    const resp = await fetch(
      `${config.apiBase}/machines/${encodeURIComponent(machineId)}/agents/${encodeURIComponent(agent)}/readiness`,
      { method: 'POST', headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' },
    )
    if (!resp.ok) return null
    const body = (await resp.json()) as AgentReadiness
    return isReadiness(body) ? body : null
  } catch {
    return null
  }
}

/** 只收契约 v1 的完整结果：版本对、六项齐全；残缺的结果不能被当成「全部 ok」。 */
export function isReadiness(v: unknown): v is AgentReadiness {
  const r = v as AgentReadiness | null
  return !!r && r.version === 1 && typeof r.checkId === 'string' && Array.isArray(r.items) && r.items.length === 6 && typeof r.checkedAt === 'number' && typeof r.expiresAt === 'number'
}
