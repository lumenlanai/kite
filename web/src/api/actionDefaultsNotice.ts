// 新建 / 启动行动之后的一句交代：账号的新行动默认没套上时（行动照常起来了），说清为什么、现在按什么在跑、去哪里改。
// relay 只回码（defaultsError）和此刻的设置（defaultsEffective），话由这里按码查，认不出的码落到兜底句。
import { locale } from '../i18n'
import { actionGrantMessages } from '../i18n/actionGrant'
import type { ActionApprovalMode } from './actionDefaults'

/**
 * 新建 / 启动行动的返回里带了 defaultsError：行动照常起来了，只是账号默认没套上。
 * effective 是这条行动此刻实际的设置（服务端读不到时不回，界面改说去哪里看）。
 */
export interface ActionDefaultsNotApplied {
  code: string
  effective?: { approvalMode: ActionApprovalMode; maxConcurrent: number }
}

export function defaultsNotAppliedOf(body: unknown): ActionDefaultsNotApplied | null {
  if (!body || typeof body !== 'object') return null
  const b = body as { defaultsError?: unknown; defaultsEffective?: unknown }
  if (typeof b.defaultsError !== 'string' || !b.defaultsError) return null
  const out: ActionDefaultsNotApplied = { code: b.defaultsError }
  const e = b.defaultsEffective as { approvalMode?: unknown; maxConcurrent?: unknown } | undefined
  if (e && (e.approvalMode === 'ask' || e.approvalMode === 'auto') && typeof e.maxConcurrent === 'number' && e.maxConcurrent > 0) {
    out.effective = { approvalMode: e.approvalMode, maxConcurrent: e.maxConcurrent }
  }
  return out
}

/** 按码说清为什么没套上、现在按什么在跑、去哪里改；认不出的码落到兜底句。 */
export function defaultsNotAppliedText(n: ActionDefaultsNotApplied): string {
  const words = actionGrantMessages[locale.value]
  const why = n.code === 'no_online_machine' ? words.dfWhyNoMachine : n.code === 'invalid_grant' || n.code === 'machine_denied' ? words.dfWhyScope : words.dfWhyFallback
  if (!n.effective) return words.dfNotAppliedUnknown.replace('{why}', why)
  return words.dfNotApplied
    .replace('{why}', why)
    .replace('{mode}', n.effective.approvalMode === 'auto' ? words.dfRunAuto : words.dfRunAsk)
    .replace('{n}', String(n.effective.maxConcurrent))
}
