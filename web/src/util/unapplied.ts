// 「没生效的设置」：把电脑上报的未生效项（旧码列表 + 带原因的明细）整理成给人读的几行。
// 认不出的项一律不说（宁可少说，也不把内部码摆给用户）；有原因就带原因，没有就只说「没生效：{项}」。
import { t, type MessageKey } from '../i18n'
import type { UnappliedDetail } from '../wire/events'

export interface Unapplied {
  options: string[]
  details: UnappliedDetail[]
}

const ITEM_KEYS: Record<string, MessageKey> = {
  effort: 'unapplied.item.effort',
  model: 'unapplied.item.model',
  permission: 'unapplied.item.permission',
  completion: 'unapplied.item.completion',
}

// 只收电脑会报来的几种原因；其余原因按「只有旧码」说。
const REASON_KEYS: Partial<Record<UnappliedDetail['reason'], MessageKey>> = {
  version_too_old: 'unapplied.reason.version_too_old',
  managed_refused: 'unapplied.reason.managed_refused',
  unknown_option: 'unapplied.reason.unknown_option',
  not_supported: 'unapplied.reason.not_supported',
}

// 认得出的项码（only 给了就只取其中的）。
function knownCodes(u: Unapplied, only?: string[]): string[] {
  const codes = [...new Set([...u.options, ...u.details.map((d) => d.code)])]
  return codes.filter((code) => ITEM_KEYS[code] && (!only || only.includes(code)))
}

// 项码 → 文案行。同一个码只出一行；有明细用明细的原因。
export function unappliedLines(u: Unapplied | undefined, only?: string[]): string[] {
  if (!u) return []
  const reasonOf = new Map(u.details.map((d) => [d.code, d.reason]))
  return knownCodes(u, only).map((code) => {
    const item = t(ITEM_KEYS[code])
    const reasonKey = REASON_KEYS[reasonOf.get(code) as UnappliedDetail['reason']] // 没见过的原因当没有
    return reasonKey ? t(reasonKey, { item }) : t('unapplied.plain', { item })
  })
}

// 项名（浮层里列「权限设置、思考深度」用）。
export function unappliedItems(u: Unapplied | undefined, only?: string[]): string[] {
  return u ? knownCodes(u, only).map((code) => t(ITEM_KEYS[code])) : []
}

// 把后到的未生效项并进已有的：同码以明细更新，只加不减。返回合并后的值与新增的码。
export function mergeUnapplied(prev: Unapplied | undefined, options?: string[], details?: UnappliedDetail[]): { next: Unapplied; fresh: string[] } {
  const base: Unapplied = prev ?? { options: [], details: [] }
  const codes = new Set([...base.options, ...base.details.map((d) => d.code)])
  const nextOptions = [...base.options]
  const nextDetails = [...base.details]
  const fresh: string[] = []
  for (const code of options ?? []) {
    if (!codes.has(code)) { codes.add(code); nextOptions.push(code); fresh.push(code) }
  }
  for (const d of details ?? []) {
    if (!codes.has(d.code)) { codes.add(d.code); fresh.push(d.code) }
    const at = nextDetails.findIndex((x) => x.code === d.code)
    if (at >= 0) nextDetails[at] = d
    else nextDetails.push(d)
  }
  return { next: { options: nextOptions, details: nextDetails }, fresh }
}
