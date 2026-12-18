// 「同意才执行」答复之后的结局怎么说：纯函数。relay 只回码，认不出的码一律落「执行时出了问题」，界面上不出现码本身。
import type { DecisionApproval, DecisionView } from '../wire/events'
import { t } from '../i18n'

const OFFLINE = new Set(['machine_offline', 'daemon_offline', 'offline'])

/** 已答复、但没能执行的审批卡：留在「等你决定」，点「重试」或「知道了」才离开。 */
export function approvalFailed(d: Pick<DecisionView, 'approval' | 'status'>): boolean {
  return d.status !== 'pending' && d.approval?.outcome?.status === 'failed'
}

export function approvalOutcomeText(outcome: NonNullable<DecisionApproval['outcome']>): string {
  if (outcome.status === 'applied') return t('approval.applied')
  if (outcome.code === 'approval_missing') return t('approval.missing')
  if (outcome.code === 'preview_stale') return t('approval.state.stale')
  return t('approval.failed', { reason: OFFLINE.has(outcome.code ?? '') ? t('approval.reason.offline') : t('approval.reason.generic') })
}
