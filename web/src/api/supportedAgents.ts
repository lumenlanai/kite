import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'

export interface SupportedAgentSummary {
  name: string
  vendor: string
  display: string
  /** 行首智能体标识：图标文件名主干、是否单色、是否有深色版、动作；缺省 = 通用图标 + 跳。 */
  icon?: string
  iconMono?: boolean
  iconDark?: boolean
  motion?: AgentMotion
}

const AGENT_MOTIONS = ['hop', 'spin', 'sway', 'waddle', 'twinkle', 'bloom'] as const
export type AgentMotion = (typeof AGENT_MOTIONS)[number]

// 设置页可能同时拿到 Relay 产品全集、机群快照和旧策略引用。以先出现者为权威做稳定去重，确保
// /agents/supported 新增项无需 Web 再补一份“支持名单”；机群快照则为接口暂不可用或滚动升级兜底。
export function mergeSupportedAgentCatalog(
  ...sources: ReadonlyArray<ReadonlyArray<SupportedAgentSummary>>
): SupportedAgentSummary[] {
  const result: SupportedAgentSummary[] = []
  const seen = new Set<string>()
  for (const source of sources) {
    for (const agent of source) {
      const name = agent.name.trim()
      if (!name || seen.has(name)) continue
      seen.add(name)
      result.push({ ...agent, name, vendor: agent.vendor.trim() || name, display: agent.display.trim() || name })
    }
  }
  return result
}

let cached: Promise<SupportedAgentSummary[]> | null = null

/** 测试用：清掉缓存的接口结果。 */
export function resetSupportedAgents(): void {
  cached = null
}

export function fetchSupportedAgents(): Promise<SupportedAgentSummary[]> {
  if (cached) return cached
  cached = loadSupportedAgents().catch((error) => {
    cached = null
    throw error
  })
  return cached
}

async function loadSupportedAgents(): Promise<SupportedAgentSummary[]> {
  const token = await accessToken()
  const response = await fetch(`${config.apiBase}/agents/supported`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!response.ok) throw new Error(`supported agents HTTP ${response.status}`)
  const body = (await response.json().catch(() => null)) as { agents?: unknown } | null
  if (!body || !Array.isArray(body.agents)) throw new Error('invalid supported agents response')
  const seen = new Set<string>()
  return body.agents.map((item) => {
    if (!item || typeof item !== 'object') throw new Error('invalid supported agents response')
    const raw = item as Record<string, unknown>
    if (
      typeof raw.name !== 'string' ||
      typeof raw.vendor !== 'string' ||
      typeof raw.display !== 'string' ||
      !raw.name.trim() ||
      !raw.vendor.trim() ||
      !raw.display.trim() ||
      seen.has(raw.name)
    ) {
      throw new Error('invalid supported agents response')
    }
    seen.add(raw.name)
    // 图标与动作是可选的外观信息：不合格的字段只丢这一个字段，不让整条（更不是整个接口）失败。
    const icon = typeof raw.icon === 'string' && /^[a-z0-9-]{1,40}$/.test(raw.icon) ? raw.icon : undefined
    const motion = typeof raw.motion === 'string' && (AGENT_MOTIONS as readonly string[]).includes(raw.motion) ? (raw.motion as AgentMotion) : undefined
    return {
      name: raw.name,
      vendor: raw.vendor,
      display: raw.display,
      ...(icon ? { icon, ...(raw.iconMono === true ? { iconMono: true } : {}), ...(raw.iconDark === true ? { iconDark: true } : {}) } : {}),
      ...(motion ? { motion } : {}),
    }
  })
}
