// 派活分档：读写的形状与显示用的说法。档位的 key 由服务端发；model 存的是原值，显示一律用名字。
import { t, locale, type MessageKey } from './i18n'

export interface TierValues { key: string; label: string; description: string; agent: string; model: string; effort: string }
export interface TierMachine { machineId: string; machineName: string; available: boolean; missing?: string[]; keyReason?: string }
export interface Tier extends TierValues { modelLabel?: string; machines?: TierMachine[] }
export interface AgentOptions { agent: string; models?: string[]; modelLabels?: Record<string, string>; efforts?: string[]; modelEfforts?: Record<string, string[]> }
export interface MachineOptions { machineId: string; agents?: AgentOptions[] }
export interface Policy {
  revision: number
  defaultTier?: string
  tiers?: Tier[]
  maxTiers?: number
  recommendedTiers?: { key: string; description: string }[]
  machines?: MachineOptions[]
}
export interface TierReference { kind: string; id: string; name?: string }

export const RECOMMENDED = ['implement', 'design', 'review', 'chore', 'copy']
const known = (key: string) => RECOMMENDED.includes(key)

export const tierName = (tier: Pick<TierValues, 'key' | 'label'>): string =>
  tier.label || (known(tier.key) ? t(`dispatch.tier.${tier.key}` as MessageKey) : tier.key)

/** 推荐档的用途没改过时，服务端存的是一句固定原文；显示换成界面语言，存回去仍用原文。 */
const originalDesc = (policy: Policy, key: string) => policy.recommendedTiers?.find((row) => row.key === key)?.description

export function tierDesc(policy: Policy, key: string, stored = ''): string {
  return known(key) && (!stored || stored === originalDesc(policy, key)) ? t(`dispatch.tierDesc.${key}` as MessageKey) : stored
}

export function storedDesc(policy: Policy, key: string, shown: string): string {
  const text = shown.trim()
  return known(key) && text === t(`dispatch.tierDesc.${key}` as MessageKey) ? originalDesc(policy, key) ?? text : text
}

const EFFORTS = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']
export function effortName(value: string): string {
  const key = value === 'off' ? 'none' : value
  return EFFORTS.includes(key) ? t(`dispatch.effort.${key}` as MessageKey) : value
}

/** 没有名字的模型只收掉服务商前缀，不猜。 */
export const modelName = (value: string, label?: string): string => label || value.slice(value.lastIndexOf('/') + 1)

const MISSING = ['agent', 'model', 'effort', 'key']
const KEY_REASONS = ['key_missing', 'key_sync_pending', 'key_not_allowed', 'key_presence_required', 'daemon_update_required']
function missingText(machine: TierMachine): string {
  return (machine.missing ?? []).filter((x) => MISSING.includes(x))
    .map((x) => t((x === 'key' && KEY_REASONS.includes(machine.keyReason ?? '') ? `dispatch.key.${machine.keyReason}` : `dispatch.missing.${x}`) as MessageKey))
    .join(locale.value === 'en' ? ', ' : '、')
}

export function availability(tier: Tier): { text: string; detail: string; bad: boolean } {
  const machines = tier.machines ?? []
  const off = machines.filter((m) => !m.available)
  const detail = off.map((m) => `${m.machineName || m.machineId}${locale.value === 'en' ? ': ' : '：'}${missingText(m)}`).join('\n')
  if (!machines.length) return { text: t('dispatch.machines.none'), detail, bad: false }
  if (off.length === machines.length) return { text: t('dispatch.machines.bad'), detail, bad: true }
  return { text: t(off.length ? 'dispatch.machines.some' : 'dispatch.machines.all', { n: machines.length - off.length }), detail, bad: false }
}

/** 名称比较口径与服务端一致：去首尾空白、全半角统一、不分大小写。 */
export const nameKey = (name: string): string => name.trim().normalize('NFKC').toLowerCase()
