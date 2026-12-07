// 密钥文案里的智能体名：取机群快照里 supportedAgents[].display（现有的智能体显示名，登记在 util/agentDisplay），不另起名单。
// 目前接密钥的是 DeepSeek；之后 OpenCode、Pi 等复用这套界面时，传各自的智能体编号即可。
import { computed } from 'vue'
import { locale } from '../i18n'
import { agentKeyDisplay, agentKeyWords, type AgentKeyMessages } from '../i18n/agentKey'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import { agentDisplayOf } from '../util/agentDisplay'

/** 当前密钥界面服务的智能体编号。 */
const KEY_AGENT = 'deepseek'

// 云鸢自己保存密钥（没有版本给填写框）时，「还没有保存」那句不提密钥保管应用。
const builtinWords = new WeakMap<AgentKeyMessages, AgentKeyMessages>()
function forBuiltinVault(words: AgentKeyMessages): AgentKeyMessages {
  let w = builtinWords.get(words)
  if (!w) {
    // 文案表按字面量定型，换掉一句后只能整体断言回同一类型。
    w = { ...words, rows: { ...words.rows, noKey: words.rows.noKeyBuiltin } } as unknown as AgentKeyMessages
    builtinWords.set(words, w)
  }
  return w
}

/** 此刻的密钥文案（非组件里用，如仓库动作）。 */
export function currentAgentKeyWords(agentId: string = KEY_AGENT): AgentKeyMessages {
  const words = agentKeyWords(locale.value, agentKeyDisplay(agentDisplayOf(agentId), agentId))
  return surfaceComponent(SURFACE.agentKeyFill) ? words : forBuiltinVault(words)
}

/** 组件里用：随语言与机群快照变化。 */
export function useAgentKeyWords(agentId: string = KEY_AGENT) {
  return computed(() => currentAgentKeyWords(agentId))
}
