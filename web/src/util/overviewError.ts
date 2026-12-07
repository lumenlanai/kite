import { t, type MessageKey } from '../i18n'
import { TaskApiError } from '../api/tasks'

// 行动概览写操作失败时给人看的话。relay 只回码；这里按码查文案，查不到的统一落「没办成，请再试一次」，
// 绝不把码本身漏到界面上。conflict 是「刚被别处改过」：调用方要先静默刷新成现状，再提示这一句。
const KEYS: Record<string, MessageKey> = {
  conflict: 'actionCodename.overview.err.conflict',
  idempotency_conflict: 'actionCodename.overview.err.conflict',
  dossier_not_writable: 'actionCodename.overview.err.ended',
  not_action_host: 'actionCodename.overview.err.hostOnly',
  criteria_needs_approval: 'actionCodename.overview.err.hostOnly',
  secret_like_content: 'actionCodename.overview.err.secret',
  criteria_limit_reached: 'actionCodename.overview.err.critLimit',
  reply_limit_reached: 'actionCodename.overview.err.replyLimit',
  demo_denied: 'actionCodename.overview.err.demo',
  network: 'actionCodename.overview.err.network',
  action_not_found: 'actionCodename.overview.err.gone',
  todo_not_found: 'actionCodename.overview.err.gone',
  criterion_not_found: 'actionCodename.overview.err.gone',
}

function overviewErrorCode(err: unknown): string {
  return err instanceof TaskApiError ? err.code : ''
}

/** 这次失败是不是「刚被别处改过」（版本对不上 / 条目已不在）——是的话界面静默刷新成现状。 */
export function isStaleWrite(err: unknown): boolean {
  const c = overviewErrorCode(err)
  return c === 'conflict' || c === 'todo_not_found' || c === 'criterion_not_found'
}

export function overviewErrorText(err: unknown): string {
  const key = KEYS[overviewErrorCode(err)]
  return t(key ?? 'actionCodename.overview.err.generic')
}
