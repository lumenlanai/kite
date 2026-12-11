// 名额卡与换档卡共用的取词：原因、系统名、换档失败的原因句、模式的叫法。
// 服务端只回码；这里按码查话，认不得的码一律落兜底句，不把码本身给人看。
import { t, type MessageKey } from '../i18n'
import { agentKeyDisplay } from '../i18n/agentKey'
import { agentDisplayOf } from './agentDisplay'
import { permissionModeLabel } from './agentPermissions'
import type { AgentCaps, DecisionMachineQuota, DecisionSecretMode } from '../wire/events'
import type { Machine } from '../wire/view'

/** 名额卡副行里的原因：到期、名额满，以及团队版授权还没生效（上限为 0）。 */
function quotaReasonText(q: Pick<DecisionMachineQuota, 'reason' | 'maxMachines'>): string {
  if (q.reason === 'subscription_expired') return t('mq.reason.subscription_expired')
  return t(q.maxMachines === 0 ? 'mq.reason.license' : 'mq.reason.machine_quota_exceeded')
}

/** 名额卡副行：主机名（系统）· 原因；旧 daemon 不带系统时只写主机名。 */
export function quotaSubText(q: DecisionMachineQuota): string {
  const host = q.hostname?.trim() || t('mq.host.fallback')
  const osKey = `mq.os.${q.os}` as MessageKey
  const os = q.os && t(osKey) !== osKey ? t(osKey) : ''
  const reason = quotaReasonText(q)
  return os ? t('mq.sub.os', { host, os, reason }) : t('mq.sub', { host, reason })
}

/** 卡上的智能体在那台电脑上叫什么名字（卡里记的是厂商标识，显示名按电脑上的智能体登记查）。 */
export function secretModeAgentName(card: Pick<DecisionSecretMode, 'agent' | 'machineId'>, machines: readonly Machine[]): string {
  const found = machines.find((m) => m.id === card.machineId)?.agents?.find((a) => a.vendor === card.agent)
  return found?.name ?? card.agent
}

export function secretModeAgentDisplay(name: string): string {
  const id = name.trim()
  const shown = id ? agentDisplayOf(id) : undefined
  return shown ? agentKeyDisplay(shown, id) : t('sm.agent.fallback')
}

/** 卡上的智能体在那台电脑上报的能力（档位的叫法从这里来）；电脑或智能体已不在就是没有。 */
export function secretModeCaps(card: Pick<DecisionSecretMode, 'agent' | 'machineId'>, machines: readonly Machine[]): AgentCaps | undefined {
  return machines.find((m) => m.id === card.machineId)?.agents?.find((a) => a.vendor === card.agent)?.caps
}

export function secretModeLabel(caps: AgentCaps | undefined, mode: string): string {
  return permissionModeLabel(caps, mode)
}

/** 换档失败的浮层：按失败码选句，认不得的码走兜底。daemon 回的 resume_unavailable 与受理前的 resume_unsupported 同一句。 */
export function secretModeFailText(code: string, agentName: string, session = ''): string {
  const key = `sm.fail.${code === 'resume_unavailable' ? 'resume_unsupported' : code}` as MessageKey
  const reason = code && t(key) !== key ? t(key, { agent: secretModeAgentDisplay(agentName) }) : t('sm.fail.generic')
  return t('sm.fail', { session: session.trim() || t('sm.session.fallback'), reason })
}
