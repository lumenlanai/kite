// 设备页「编码工具」区的静态部分：云鸢能替你装哪几家、每家锁的是哪一版、哪些系统能装。
// relay 只回这些事实（不含下载地址与校验值）；读不到就回 null，界面退回电脑上报的清单，不整区消失。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { mockAgentCatalog } from './agentCatalogMock'

export interface AgentCatalogItem {
  vendor: string
  display: string
  /** linux-x64 / linux-arm64 / darwin-x64 / darwin-arm64 / win-x64。 */
  platforms: string[]
  lockedVersion: string
  kind: string
  source: string
}

let cached: Promise<AgentCatalogItem[] | null> | null = null

async function load(): Promise<AgentCatalogItem[] | null> {
  if (import.meta.env.DEV && config.mock) return mockAgentCatalog()
  try {
    const token = await accessToken()
    const resp = await fetch(`${config.apiBase}/agent-catalog`, { headers: { Authorization: `Bearer ${token}` } })
    if (!resp.ok) return null
    const body = (await resp.json()) as { agents?: AgentCatalogItem[] }
    return Array.isArray(body.agents) ? body.agents : null
  } catch {
    return null
  }
}

/** 同一个页面只读一次；读失败不缓存，下次进来再试。 */
export function fetchAgentCatalog(): Promise<AgentCatalogItem[] | null> {
  if (!cached) {
    cached = load().then((v) => {
      if (v === null) cached = null
      return v
    })
  }
  return cached
}

/** 这台电脑的系统在不在这一家的平台表里；系统没报（旧版电脑）时不下结论，当作能装。 */
export function platformInstallable(item: AgentCatalogItem, os: string | undefined): boolean {
  const prefix = os === 'linux' ? 'linux-' : os === 'darwin' ? 'darwin-' : os === 'windows' ? 'win-' : ''
  if (!prefix) return true
  return item.platforms.some((p) => p.startsWith(prefix))
}
