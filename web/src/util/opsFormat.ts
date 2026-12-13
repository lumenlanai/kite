// 运维页、运维卡、释放清单共用的小工具：中英文案取值、金额、健康态与风险档的叫法。
import { locale, t, type MessageKey } from '../i18n'
import type { LocalText, Money, OpsHealth, OpsRisk } from '../wire/events'

/** 目录 / 预览里的双语文案：取当前语言，缺的那份回落另一份。 */
export function lt(x: LocalText | undefined): string {
  if (!x) return ''
  return (locale.value === 'en' ? x.en || x.zh : x.zh || x.en) ?? ''
}

/** 金额：最小货币单位（分）→ 「¥12.34」「$0.50」「1.20 EUR」。没有就是「—」。perHour 时带「/小时」。 */
export function opsMoney(m: Money | undefined, per?: 'hour' | 'day' | 'month'): string {
  if (!m) return '—'
  const v = (m.amountMinor / 100).toFixed(2)
  const s = m.currency === 'CNY' ? `¥${v}` : m.currency === 'USD' ? `$${v}` : `${v} ${m.currency}`
  return per ? `${s}${t(`ops.per.${per}` as MessageKey)}` : s
}

export const HEALTH_KEY: Record<OpsHealth, MessageKey> = {
  ok: 'ops.health.ok',
  partial: 'ops.health.partial',
  credential_expiring: 'ops.health.credential_expiring',
  balance_low: 'ops.health.balance_low',
  needs_you: 'ops.health.needs_you',
  needs_binding: 'ops.health.needs_binding',
  auth_failed: 'ops.health.auth_failed',
  unreachable: 'ops.health.unreachable',
  disabled: 'ops.health.disabled',
}

export function opsConnectionIssue(health: OpsHealth, code?: string) {
  if (health === 'needs_you') return code === 'credential_unusable' ? 'credentialUnusable' : 'needsYou'
  if (health !== 'unreachable') return health
  if (code === 'egress_offline') return 'egressOffline'
  if (code === 'mcp_vault_unreachable' || code === 'vault_unreachable') return 'vaultUnreachable'
  return 'noResponse'
}
/** 「需要你处理」的具体原因（说明行按它分别说人话）；其它原因或没有原因回空串。 */
export function opsNeedsYouReason(code?: string): '' | 'sync' | 'escrow' | 'approval' | 'aiAccess' | 'connect' {
  const reasons = { sync: 'sync', escrow: 'escrow', approval: 'approval', ai_access: 'aiAccess', connect: 'connect' } as const
  return (code && reasons[code as keyof typeof reasons]) || ''
}
export const RISK_KEY: Record<OpsRisk, MessageKey> = {
  read: 'ops.risk.read',
  write: 'ops.risk.write',
  cost: 'ops.risk.cost',
  delete: 'ops.risk.delete',
  unrated: 'ops.risk.unrated',
}

/** 保管应用的叫法：核心库是中性叫法，云版用自己的 i18n 把 ops.vault 覆盖成品牌名。 */
export function vaultParams(): { vault: string } {
  return { vault: t('ops.vault') }
}

/** 列表里的一个时间：当天只显示时分，其余带月日。 */
export function opsTime(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const hm = `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
  const month = locale.value === 'en' ? d.toLocaleString('en-US', { month: 'short' }) : d.getMonth() + 1
  return `${t('listTime.monthDay', { month, day: d.getDate() })} ${hm}`
}

/** 「A、B、C」/「A, B, C」。 */
export function opsList(xs: string[]): string {
  return xs.join(locale.value === 'en' ? ', ' : '、')
}
