import { reactive } from 'vue'
import { getActivePinia } from 'pinia'
import { useThemeStore } from '../stores/theme'
import type { AgentMotion } from '../api/supportedAgents'

interface AgentDisplayEntry {
  name?: string
  vendor?: string
  display?: string
}

const registeredNames = reactive(new Map<string, string>())
const fleetNames = reactive(new Map<string, string>())

function replaceNames(target: Map<string, string>, agents: Iterable<AgentDisplayEntry>): void {
  target.clear()
  for (const agent of agents) {
    const display = agent.display?.trim()
    if (!display) continue
    if (agent.name) target.set(agent.name, display)
    if (agent.vendor) target.set(agent.vendor, display)
  }
}

/** 更新独立于机群快照的显示名登记。 */
export function setAgentDisplays(agents: Iterable<AgentDisplayEntry>): void {
  replaceNames(registeredNames, agents)
}

/** 每次机群全量快照只替换自己的显示名。 */
export function setFleetAgentDisplays(agents: Iterable<AgentDisplayEntry>): void {
  replaceNames(fleetNames, agents)
}

export function agentDisplayOf(agentId: string, machineDisplay?: string): string | undefined {
  return machineDisplay?.trim() || fleetNames.get(agentId) || registeredNames.get(agentId)
}

/** 测试用：清空显示名。 */
export function resetAgentDisplays(): void {
  registeredNames.clear()
  fleetNames.clear()
}

/** 容器的智能体编号（能力位里的写法）对应到开会话时用的智能体名：DeepSeek 在电脑上叫 deepseek，其余同名。 */
export const containerSessionAgent = (agentId: string): string => (agentId === 'deepseek-harness' ? 'deepseek' : agentId)

// ── 智能体标识（会话行首的 logo 与动作）：全部来自 /agents/supported 的登记表，组件里不按厂商名分支。──
// 登记表是响应式的：接口晚到、切主题，用到它的界面跟着更新。

interface AgentLookEntry {
  icon: string
  mono: boolean
  dark: boolean
  motion: AgentMotion
}
export interface AgentLook {
  /** 图标文件地址（已按当前主题选好浅 / 深色版）。 */
  src: string
  /** 单色品牌标志：界面用遮罩按主题墨色上色。 */
  mono: boolean
  motion: AgentMotion
}

const looks = reactive(new Map<string, AgentLookEntry>())
const GENERIC_LOOK: AgentLook = { src: '/icons/wb/agent.svg', mono: true, motion: 'hop' }

/** 按 vendor 登记图标与动作；没有图标的不登记（读的一方用通用图标），动作缺省 = hop。 */
export function setAgentLooks(agents: Iterable<AgentDisplayEntry & { vendor: string; icon?: string; iconMono?: boolean; iconDark?: boolean; motion?: AgentMotion }>): void {
  const entries = [...agents]
  // /agents/supported 已随外观一起返回显示名。
  if (!entries.length || entries.some((entry) => entry.name !== undefined)) {
    setAgentDisplays(entries)
  }
  for (const a of entries) {
    if (!a.vendor) continue
    looks.set(a.vendor, { icon: a.icon ?? '', mono: !!a.iconMono, dark: !!a.iconDark, motion: a.motion ?? 'hop' })
  }
}

export function agentLookOf(vendor: string | undefined): AgentLook {
  const e = vendor ? looks.get(vendor) : undefined
  if (!e) return GENERIC_LOOK
  if (!e.icon) return { ...GENERIC_LOOK, motion: e.motion }
  const dark = e.dark && !!getActivePinia() && useThemeStore().resolved === 'dark'
  return { src: `/icons/agents/${e.icon}${dark ? '.dark' : ''}.svg`, mono: e.mono, motion: e.motion }
}

/**
 * 工牌上的标识：登记表里有官方图标的取那一份原文件，其余用通用标识。
 * 只取原文件——不取 `.dark` 版、不加遮罩、不反色（各家品牌规范都不允许改色），所以与主题无关。
 */
export function agentBadgeOf(vendor: string | undefined): { src: string; generic: boolean } {
  const e = vendor ? looks.get(vendor) : undefined
  if (!e || !e.icon) return { src: GENERIC_LOOK.src, generic: true }
  return { src: `/icons/agents/${e.icon}.svg`, generic: false }
}

/** 只要官方图标：登记表里没有这家的图标就返回 undefined（办公室工牌不用通用图标顶替）。 */
export function officialAgentIconOf(vendor: string | undefined): string | undefined {
  const b = agentBadgeOf(vendor)
  return b.generic ? undefined : b.src
}

/** 测试用：清空图标登记。 */
export function resetAgentLooks(): void {
  looks.clear()
}
