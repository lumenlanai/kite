// 「缺密钥之后的下一步」：对话页的回合提示与起会话失败横幅共用这一处判据，两处口径不会分叉。
// 按账号级能力给「填写密钥」或「更换」；这台电脑上云鸢填不了（有 agentKey 但两样都不能做）就只说去哪里填；
// 没拿到 agentKey（旧服务端）时什么都不加。
import type { KeyFill } from '../chat/chatTypes'
import type { AgentKeySupport } from '../../wire/events'

/** 传 relay 下发的 agentKey（当前智能体那一行的 keySupport.agentKey）与这一行的智能体编号；不再叠任何过渡显示。 */
export function keyFillOf(agentKey: AgentKeySupport | undefined | null, agent: string): KeyFill {
  if (!agentKey) return { agent, action: null, blocked: false, bound: false }
  const caps = agentKey.actions
  const action = caps.canSetup ? 'setup' : caps.canReplace ? 'replace' : null
  const state = agentKey.account.state
  // 已有保存的密钥（可用 / 需要处理），或暂时查不到但最近一次确知有（还能停止使用）。
  const bound = state === 'A1' || state === 'A2' || (state === 'A3' && caps.canStop)
  return { agent, action, blocked: !action, bound }
}
