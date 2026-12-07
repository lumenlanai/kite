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
  kite_tools: 'unapplied.item.kite_tools',
  permission: 'unapplied.item.permission',
  completion: 'unapplied.item.completion',
}

// 只收电脑会报来的几种原因；其余原因按「只有旧码」说。
const REASON_KEYS: Partial<Record<UnappliedDetail['reason'], MessageKey>> = {
  version_too_old: 'unapplied.reason.version_too_old',
  managed_refused: 'unapplied.reason.managed_refused',
  unknown_option: 'unapplied.reason.unknown_option',
  not_supported: 'unapplied.reason.not_supported',
  not_ready_first_turn: 'unapplied.reason.not_ready_first_turn',
}

const ITEMLESS = new Set<MessageKey>(['unapplied.reason.not_ready_first_turn'])

// 项码 → 文案行。同一个码只出一行；有明细用明细的原因。
export function unappliedLines(u: Unapplied | undefined): string[] {
  if (!u) return []
  const reasonOf = new Map(u.details.map((d) => [d.code, d.reason]))
  const codes = [...new Set([...u.options, ...u.details.map((d) => d.code)])]
  const lines: string[] = []
  for (const code of codes) {
    const itemKey = ITEM_KEYS[code]
    const reasonKey = REASON_KEYS[reasonOf.get(code) as UnappliedDetail['reason']] // 没见过的原因当没有
    // 原因本身就是一整句（不带项名）：认不出项也照说。
    if (reasonKey && ITEMLESS.has(reasonKey)) {
      lines.push(t(reasonKey))
      continue
    }
    if (!itemKey) continue
    const item = t(itemKey)
    lines.push(reasonKey ? t(reasonKey, { item }) : t('unapplied.plain', { item }))
  }
  return lines
}

// 把后到的未生效项并进已有的：同码以明细更新，只加不减。返回合并后的值与新增了几个码。
export function mergeUnapplied(prev: Unapplied | undefined, options?: string[], details?: UnappliedDetail[]): { next: Unapplied; added: number } {
  const base: Unapplied = prev ?? { options: [], details: [] }
  const codes = new Set([...base.options, ...base.details.map((d) => d.code)])
  const nextOptions = [...base.options]
  const nextDetails = [...base.details]
  let added = 0
  for (const code of options ?? []) {
    if (!codes.has(code)) { codes.add(code); nextOptions.push(code); added++ }
  }
  for (const d of details ?? []) {
    if (!codes.has(d.code)) { codes.add(d.code); added++ }
    const at = nextDetails.findIndex((x) => x.code === d.code)
    if (at >= 0) nextDetails[at] = d
    else nextDetails.push(d)
  }
  return { next: { options: nextOptions, details: nextDetails }, added }
}
