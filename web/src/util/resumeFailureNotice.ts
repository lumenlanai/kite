import { t } from '../i18n'
import { isResumeFailurePayload, resumeFailureReasonKey } from '../i18n/resumeFailure'

/** 「升级后自动续接失败」通知：载荷里只有原因码，标题和正文按当前界面语言现拼；不是这一种通知返回 null。
 *  没见过的码走「请打开对话手动继续」，不显示原码。 */
export function resumeFailureNotice(payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  if (!isResumeFailurePayload(payload)) return null
  const key = resumeFailureReasonKey(payload?.reason)
  return {
    title: t('notifyCenter.resumeFailed'),
    body: key ? t('notifyCenter.resumeFailedBody', { why: t(key) }) : t('notifyCenter.resumeFailedBodyFallback'),
  }
}

/** machine.upgrade_waiting 在通知中心里的标题与正文：同一个类型下有两种事——
 *  对话更新后没续上（载荷带原因码），和一台电脑在等更新（旧样子）。 */
export function upgradeWaitingNotice(payload: Record<string, unknown> | undefined, serverBody: string): { title: string; body: string } {
  const resume = resumeFailureNotice(payload)
  if (resume) return resume
  const label = payload?.machineLabel || /^「([^」]+)」/.exec(serverBody)?.[1]
  return {
    title: t('notifyCenter.machineUpdate'),
    body: typeof label === 'string' && label ? t('notifyCenter.machineUpdateBodyNamed', { machine: label }) : t('notifyCenter.machineUpdateBody'),
  }
}
