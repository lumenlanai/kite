// “自动问候”全局设置 REST 客户端。
//
// 配置粒度是 owner × (machine, agent)，与机器 scope 分离；GET/PUT 都由 relay 按 account JWT
// 做 owner 守门。Agent 身份来自 Relay 的 /agents/supported 权威目录；本文件只校验安全格式，不能再用
// Web 静态名单截断新 Agent，否则 Relay/daemon 已支持而设置页仍会缺项。

import { config } from './config'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'

export type SayHiAgent = string
export type SayHiVendor = string

const agentIdentifier = /^[a-z0-9][a-z0-9._-]{0,63}$/

export function isSayHiAgent(value: unknown): value is SayHiAgent {
  return typeof value === 'string' && agentIdentifier.test(value)
}

export interface AgentSayHiSchedule {
  time: string
  timezone: string
}

export interface AgentSayHiPolicy {
  machineId: string
  agent: SayHiAgent
  enabled: boolean
}

export interface AgentSayHiWindow {
  vendor: SayHiVendor
  resetAt: string
  windowMinutes: number
  observedAt: string
  nextRunAt: string
}

export interface AgentSayHiConfig {
  schedule: AgentSayHiSchedule
  policies: AgentSayHiPolicy[]
  windows: AgentSayHiWindow[]
  // 新 relay 会附调度只读摘要；旧 relay 缺字段时保持兼容。
  lastRun?: AgentSayHiLastRun
  nextRunAt?: string
}

export interface AgentSayHiLastRun {
  status: string
  machineId?: string
  agent?: SayHiAgent
  vendor?: string
  scheduleDate?: string
  completedAt?: string
  errorCode?: string
}

function parseConfig(value: unknown): AgentSayHiConfig {
  if (!value || typeof value !== 'object') throw new Error(t('sayHi.invalidResponse'))
  const raw = value as {
    schedule?: { time?: unknown; timezone?: unknown }
    policies?: unknown
    windows?: unknown
    lastRun?: unknown
    nextRunAt?: unknown
  }
  const time = raw.schedule?.time ?? ''
  const timezone = raw.schedule?.timezone ?? ''
  if (typeof time !== 'string' || typeof timezone !== 'string' || !Array.isArray(raw.policies)) {
    throw new Error(t('sayHi.invalidResponse'))
  }

  const policies: AgentSayHiPolicy[] = []
  const seen = new Set<string>()
  for (const item of raw.policies) {
    if (!item || typeof item !== 'object') throw new Error(t('sayHi.invalidResponse'))
    const policy = item as { machineId?: unknown; agent?: unknown; enabled?: unknown }
    if (
      typeof policy.machineId !== 'string' ||
      !policy.machineId.trim() ||
      !isSayHiAgent(policy.agent) ||
      typeof policy.enabled !== 'boolean'
    ) {
      throw new Error(t('sayHi.invalidResponse'))
    }
    const machineId = policy.machineId.trim()
    const key = `${machineId}\u0000${policy.agent}`
    if (seen.has(key)) throw new Error(t('sayHi.invalidResponse'))
    seen.add(key)
    policies.push({ machineId, agent: policy.agent, enabled: policy.enabled })
  }
  const windows: AgentSayHiWindow[] = []
  const seenVendors = new Set<string>()
  if (raw.windows !== undefined && !Array.isArray(raw.windows)) throw new Error(t('sayHi.invalidResponse'))
  for (const item of raw.windows ?? []) {
    if (!item || typeof item !== 'object') throw new Error(t('sayHi.invalidResponse'))
    const window = item as Record<string, unknown>
    if (
      !isSayHiAgent(window.vendor) ||
      seenVendors.has(window.vendor) ||
      typeof window.windowMinutes !== 'number' ||
      !Number.isSafeInteger(window.windowMinutes) ||
      window.windowMinutes <= 0 ||
      !validTimestamp(window.resetAt) ||
      !validTimestamp(window.observedAt) ||
      !validTimestamp(window.nextRunAt)
    ) {
      throw new Error(t('sayHi.invalidResponse'))
    }
    seenVendors.add(window.vendor)
    windows.push({
      vendor: window.vendor,
      resetAt: window.resetAt as string,
      windowMinutes: window.windowMinutes,
      observedAt: window.observedAt as string,
      nextRunAt: window.nextRunAt as string,
    })
  }
  const parsed: AgentSayHiConfig = { schedule: { time, timezone }, policies, windows }
  // 只读摘要采用宽松、向后兼容解析：任一可选字段损坏只忽略摘要，绝不挡住核心开关配置。
  if (typeof raw.nextRunAt === 'string' && raw.nextRunAt.trim()) parsed.nextRunAt = raw.nextRunAt.trim()
  if (raw.lastRun && typeof raw.lastRun === 'object') {
    const last = raw.lastRun as Record<string, unknown>
    if (typeof last.status === 'string' && last.status.trim()) {
      const summary: AgentSayHiLastRun = { status: last.status.trim() }
      if (typeof last.machineId === 'string' && last.machineId.trim()) summary.machineId = last.machineId.trim()
      if (isSayHiAgent(last.agent)) summary.agent = last.agent
      if (typeof last.vendor === 'string' && last.vendor.trim()) summary.vendor = last.vendor.trim()
      if (typeof last.scheduleDate === 'string' && last.scheduleDate.trim()) summary.scheduleDate = last.scheduleDate.trim()
      if (typeof last.completedAt === 'string' && last.completedAt.trim()) summary.completedAt = last.completedAt.trim()
      if (typeof last.errorCode === 'string' && last.errorCode.trim()) summary.errorCode = last.errorCode.trim()
      parsed.lastRun = summary
    }
  }
  return parsed
}

function validTimestamp(value: unknown): value is string {
  return typeof value === 'string' && value.trim() === value && value !== '' && !Number.isNaN(Date.parse(value))
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

export async function fetchAgentSayHi(): Promise<AgentSayHiConfig> {
  const resp = await fetch(`${config.apiBase}/agent-say-hi`, { headers: await authHeaders() })
  if (!resp.ok) {
    const body = await resp.text().catch(() => '')
    throw new Error(humanizeError(body, `${t('sayHi.loadFailed')}（HTTP ${resp.status}）`))
  }
  const body = await resp.json().catch(() => null)
  return parseConfig(body)
}

export async function putAgentSayHi(next: Pick<AgentSayHiConfig, 'policies'>): Promise<AgentSayHiConfig> {
  // 同一严格解析器同时保护出站：控制字符、路径片段和重复项不会发到 relay；是否属于当前支持全集
  // 仍由 Relay 权威校验，Web 不再因版本较旧而拒绝新 Agent。
  const payload = parseConfig({ schedule: { time: '', timezone: '' }, policies: next.policies, windows: [] })
  const resp = await fetch(`${config.apiBase}/agent-say-hi`, {
    method: 'PUT',
    headers: { ...(await authHeaders()), 'Content-Type': 'application/json' },
    // schedule/windows/运行摘要均为只读兼容字段，不能由浏览器写回。
    body: JSON.stringify({ policies: payload.policies }),
  })
  if (!resp.ok) {
    const body = await resp.text().catch(() => '')
    throw new Error(humanizeError(body, `${t('sayHi.saveFailed')}（HTTP ${resp.status}）`))
  }
  const body = await resp.json().catch(() => null)
  return parseConfig(body)
}
