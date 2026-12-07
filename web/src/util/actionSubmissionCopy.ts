import { t } from '../i18n'
import type { ActionTodo } from '../api/actionDossier'

/** Generated notices carry facts, so language changes never rewrite stored text. */
export function actionSubmissionNotice(payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  if (payload?.noticeKind !== 'action_submission' || typeof payload.actionCodename !== 'string') return null
  return {
    title: t('actionSubmission.noticeTitle'),
    body: t('actionSubmission.noticeBody', { action: payload.actionCodename }),
  }
}

/** 「有成员在等主持」：事实在载荷里，标题和正文按当前界面语言现拼；载荷不全时返回 null，沿用服务端存的文字。 */
export function memberWaitingNotice(payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  if (payload?.noticeKind !== 'member_waiting_host') return null
  const action = typeof payload.actionCodename === 'string' ? payload.actionCodename.trim() : ''
  const lane = typeof payload.laneKey === 'string' ? payload.laneKey.trim() : ''
  const n = payload.waitedMinutes
  if (!action || !lane || typeof n !== 'number' || !Number.isFinite(n) || n < 0) return null
  if (payload.subject !== 'submission' && payload.subject !== 'needs_input') return null
  return {
    title: t('memberWaiting.title'),
    body: t(payload.subject === 'submission' ? 'memberWaiting.body.submission' : 'memberWaiting.body.needsInput', { action, lane, n: Math.floor(n) }),
  }
}

/** 通知里 agent.notice 一类的文案重写：交审、成员在等主持各按自己的 noticeKind 认领，认不出的返回 null。 */
export function agentNoticeCopy(payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  return actionSubmissionNotice(payload) ?? memberWaitingNotice(payload)
}

export function actionSubmissionTodo(todo: ActionTodo, action: string): string {
  // A typed reference marks this server-generated review reminder. Free-form
  // user/agent todos keep their authored text, even if they mention a submission.
  if (todo.who !== 'host' || !todo.refs?.some(ref => ref.startsWith('submission:'))) return todo.body
  return t('actionSubmission.todo', { action, lane: todo.laneKey ?? '' })
}
