// 消息下面那一行送达状态的文案（用户亲手发的气泡与云鸢送的话共用）。只说用户需要知道、并能采取行动的事：
// 未读 / 已读 / 等你先回答 / 要先处理那段没发出的文字 / 终端接收不了 / 没确认 / 没送到 / 这台电脑更新后才能收到。
// 已进智能体自己排队的消息要说清「什么时候送达」；其余的排队（暂存、等这一轮）不另写，写出来只是噪音。
import { interpolate } from '../../i18n'
import { chatMessages, type ChatMessageKey } from '../../i18n/chat'
import { uiModeMessages } from '../../i18n/uiMode'
import { DELIVER_REASON_SHELL_RUNNING, DELIVER_REASON_START_UNCONFIRMED } from '../../wire/events'
import type { DeliveryState } from './chatTypes'

const KEY: Partial<Record<DeliveryState, ChatMessageKey>> = {
  unread: 'delUnread',
  delivered: 'delDelivered',
  waiting_answer: 'delWaitingAnswer',
  waiting_draft: 'delWaitingDraft',
  waiting_terminal: 'delWaitingTerminal',
  waiting_start: 'delWaitingStart',
  not_confirmed: 'delNotConfirmed',
  failed: 'delFailed',
  needs_update: 'delNeedsUpdate',
  waiting_turn: 'delWaitingTurn',
  written: 'delWritten',
  written_long: 'delWrittenLong',
  uncertain: 'delUncertain',
  waiting_turn_no_interject: 'delWaitingTurnNoInterject',
  waiting_previous: 'delWaitingPrevious',
  native_queued: 'delUnread', // 进了智能体自己的排队：和钩子待取一样，用户眼里就是「已交出、还没读」
  written_locked: 'delTooLate',
}

// 没送到时按原因说清楚；认不出的原因仍说「没送到」，界面上不出现原因码本身。
const FAILED_BY_REASON: Record<string, ChatMessageKey> = {
  rejected: 'delFailedRejected',
  timeout: 'delFailedTimeout',
  timeout_provisional: 'delFailedTimeout',
  not_sent: 'delFailedNotSent',
  busy_exhausted: 'delFailedBusy', // 「立即发送」等输入框空出来等到上限：说清是因为忙，不是笼统的「没送到」
  invalid: 'delFailedInvalid',
  key_missing: 'delFailedKeyMissing',
  agent_error: 'delFailedAgentError',
  // 送达期限与终态（每种失败都有原因、正文保留可重发）：
  session_interrupted: 'delFailedInterrupted',
  turn_mark_unavailable: 'delFailedMarkUnavailable',
  submit_not_taken: 'delFailedMarkUnavailable', // 输入框没收下这条：同样是「这次没能发出，可以重发」
  machine_offline: 'delFailedMachineOffline',
  start_failed: 'delFailedStartFailed', // 对话没能启动：这条消息没有发出
  agent_exited: 'delFailedAgentExited', // 智能体还没启动就退出了：同样没有发出，可以重发
}

/** 「正在启动 · 已等 X」里的 X：不到 1 分钟只说秒，不到 1 小时说分秒，再久说小时和分。 */
export function startingElapsedText(lang: 'zh' | 'en', ms: number): string {
  const total = Math.max(0, Math.floor(ms / 1000))
  const words = chatMessages[lang]
  if (total < 60) return interpolate(words.elapsedSec, { s: total })
  if (total < 3600) return interpolate(words.elapsedMinSec, { m: Math.floor(total / 60), s: total % 60 })
  return interpolate(words.elapsedHourMin, { h: Math.floor(total / 3600), m: Math.floor((total % 3600) / 60) })
}

/** 这条消息下面该写的送达状态；没有要说的就是空串。 */
/** 一键使用的云电脑上，这些原因都是「托管服务没连上模型」：没有密钥可填。 */
const HOSTED_UNAVAILABLE = new Set(['key_missing', 'agent_key_missing', 'container_channel_unavailable'])
export const isHostedUnavailable = (reason: string | undefined): boolean => !!reason && HOSTED_UNAVAILABLE.has(reason)

export function deliveryStateText(lang: 'zh' | 'en', state: DeliveryState | undefined, opts: { showDelivered?: boolean; fromTerminal?: boolean; reason?: string; queuedUntil?: 'tool' | 'turn_end'; hosted?: boolean; command?: 'shell' | 'slash' }): string {
  if (!state) return ''
  // 命令类：已送达之后说「命令正在运行」；没确认时说的是命令有没有开始运行，不是智能体有没有读到。
  if (opts.command === 'shell' && state === 'delivered' && opts.reason === DELIVER_REASON_SHELL_RUNNING && !opts.fromTerminal) return chatMessages[lang].delShellRunning
  if (opts.command === 'shell' && state === 'not_confirmed') return chatMessages[lang].delShellNotConfirmed
  // 斜杠形正文按普通消息写进终端后、记录里还没有回显：说「已发给智能体」（不带「处理完会确认」）；认不出就说没能确认命令已执行。
  if (opts.command === 'slash' && state === 'written') return chatMessages[lang].delSlashWritten
  if (opts.command === 'slash' && state === 'not_confirmed') return chatMessages[lang].delSlashNotConfirmed
  if (state === 'not_confirmed' && opts.reason === DELIVER_REASON_START_UNCONFIRMED) return chatMessages[lang].delStartUnconfirmed
  if (state === 'failed' && opts.hosted && isHostedUnavailable(opts.reason)) return chatMessages[lang].delFailedHosted
  const key = (state === 'failed' && opts.reason && FAILED_BY_REASON[opts.reason]) || (state === 'delivered' && opts.command === 'slash' ? 'delSlashRan' : KEY[state])
  if (!key) return ''
  if (state === 'delivered' && !opts.showDelivered) return ''
  // 终端里敲的（没有和云鸢的发送配上对）只说来源，不说「已送达」——那是云鸢发出的消息才有的状态。
  if (state === 'delivered' && opts.fromTerminal) return ''
  // 要去终端才能处理的事，一律说「换成极客模式」：模式的叫法只认使用方式那一份文案。
  return interpolate(chatMessages[lang][key], { mode: uiModeMessages[lang].geekName })
}

/** 状态行的色调：没送到 / 没确认是警示，等你先处理是提示。 */
export function deliveryTone(state: DeliveryState | undefined): '' | 'warn' | 'wait' {
  if (state === 'failed' || state === 'not_confirmed' || state === 'needs_update') return 'warn'
  // 「可能已经发出」不是失败，要人留意：提示色，不用警示红；
  // 「等这一轮结束后发送」「已发给智能体」是正常流程，用最淡的字色，不抢正文。
  if (state === 'uncertain' || state === 'written_long' || state === 'written_locked') return 'wait'
  if (state === 'waiting_turn' || state === 'written' || state === 'waiting_turn_no_interject' || state === 'waiting_previous' || state === 'native_queued') return ''
  if (state && state.startsWith('waiting')) return 'wait'
  return ''
}
