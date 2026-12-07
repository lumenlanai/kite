// 「升级后自动续接失败」通知的原因文案码表（单一来源）。
// 通知 payload.reason 只带码；界面按码查这里，没见过的码（含空值）走兜底，任何位置都不漏出码名。
// 码集合与 relay 的 upgrade_action_resume.go 一致（machine.upgrade_waiting 类型、payload 带 sessionId + reason）。
import type { MessageKey } from './messages'

const RESUME_FAILURE_CODES = [
  'machine_offline',
  'machine_upgrading',
  'execution_denied',
  'not_resumable',
  'not_found',
  'session_not_ended',
  'lifecycle_converging',
  'workspace_jail_unavailable',
  'resume_unconfirmed',
  'resume_failed',
] as const
type ResumeFailureCode = (typeof RESUME_FAILURE_CODES)[number]

const KNOWN = new Set<string>(RESUME_FAILURE_CODES)

/** 码对应的原因文案键；没见过的码返回 null，由调用方走「请打开对话手动继续」兜底。 */
export function resumeFailureReasonKey(code: unknown): MessageKey | null {
  if (typeof code !== 'string' || !KNOWN.has(code)) return null
  return `notifyCenter.resumeFailed.reason.${code as ResumeFailureCode}` as MessageKey
}

/** 这条 machine.upgrade_waiting 通知是不是「续接失败」那一种：payload 带 reason（电脑等更新那种从不带）。 */
export function isResumeFailurePayload(payload: Record<string, unknown> | undefined): boolean {
  return !!payload && typeof payload.reason === 'string' && payload.reason !== ''
}

export const resumeFailureZh = {
  'notifyCenter.resumeFailed': '更新后对话没有续上',
  'notifyCenter.resumeFailedBody': '{why}。请打开对话手动继续。',
  'notifyCenter.resumeFailedBodyFallback': '请打开对话手动继续。',
  'notifyCenter.resumeFailed.reason.machine_offline': '这台电脑更新后还没有重新上线',
  'notifyCenter.resumeFailed.reason.machine_upgrading': '这台电脑还在更新',
  'notifyCenter.resumeFailed.reason.execution_denied': '这个对话现在的权限设置不允许自动继续',
  'notifyCenter.resumeFailed.reason.not_resumable': '这个对话已经没法接着聊了',
  'notifyCenter.resumeFailed.reason.not_found': '找不到这个对话，可能已被删除',
  'notifyCenter.resumeFailed.reason.session_not_ended': '这个对话还在运行，没有被更新打断',
  'notifyCenter.resumeFailed.reason.lifecycle_converging': '这个对话正在收尾，暂时不能续上',
  'notifyCenter.resumeFailed.reason.workspace_jail_unavailable': '这个对话所在的工作目录现在用不了',
  'notifyCenter.resumeFailed.reason.resume_unconfirmed': '续接请求已经发出，但没有确认续上',
  'notifyCenter.resumeFailed.reason.resume_failed': '这次续接没有成功',
} as const

export const resumeFailureEn = {
  'notifyCenter.resumeFailed': "The conversation didn't resume after the update",
  'notifyCenter.resumeFailedBody': '{why}. Open the conversation to continue it yourself.',
  'notifyCenter.resumeFailedBodyFallback': 'Open the conversation to continue it yourself.',
  'notifyCenter.resumeFailed.reason.machine_offline': "This computer hasn't come back online since the update",
  'notifyCenter.resumeFailed.reason.machine_upgrading': 'This computer is still updating',
  'notifyCenter.resumeFailed.reason.execution_denied': "This conversation's current permission settings don't allow it to continue on its own",
  'notifyCenter.resumeFailed.reason.not_resumable': "This conversation can't be continued anymore",
  'notifyCenter.resumeFailed.reason.not_found': "This conversation couldn't be found; it may have been deleted",
  'notifyCenter.resumeFailed.reason.session_not_ended': "This conversation is still running; the update didn't interrupt it",
  'notifyCenter.resumeFailed.reason.lifecycle_converging': "This conversation is wrapping up and can't be resumed yet",
  'notifyCenter.resumeFailed.reason.workspace_jail_unavailable': "This conversation's working folder isn't available right now",
  'notifyCenter.resumeFailed.reason.resume_unconfirmed': "The resume request was sent, but it wasn't confirmed",
  'notifyCenter.resumeFailed.reason.resume_failed': "Resuming didn't succeed this time",
} as const
