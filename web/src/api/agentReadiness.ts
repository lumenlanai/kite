// 就绪检查：读最近一次结果，或请电脑现场重查一次（同一份结果也会以 agent.readiness 帧推回来）。
// 网页只读结果、不自己判断；失败或没拿到按「查不到」处理，不编一份出来。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { mockReadinessCheck } from './mockReadiness'
import type { AgentReadiness } from '../wire/events'

/** 现场重查一次：要等电脑回话，可能要几十秒。 */
export async function checkAgentReadiness(machineId: string, agent: string): Promise<AgentReadiness | null> {
  if (import.meta.env.DEV && config.mock) return mockReadinessCheck(machineId, agent)
  return requestReadiness('POST', machineId, agent)
}

/** 最近一次结果（可能已过期），不等电脑；还没有结果时为 null。 */
export async function fetchLatestAgentReadiness(machineId: string, agent: string): Promise<AgentReadiness | null> {
  if (import.meta.env.DEV && config.mock) return null
  return requestReadiness('GET', machineId, agent)
}

async function requestReadiness(method: 'GET' | 'POST', machineId: string, agent: string): Promise<AgentReadiness | null> {
  try {
    const token = await accessToken()
    const resp = await fetch(
      `${config.apiBase}/machines/${encodeURIComponent(machineId)}/agents/${encodeURIComponent(agent)}/readiness`,
      { method, headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' },
    )
    if (!resp.ok || resp.status === 204) return null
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
