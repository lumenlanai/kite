// 一次运行给人看的样子：状态叫什么、什么语气、停下的原因、能点哪些按钮。
import type { FlowAction, FlowEvent, FlowReason, FlowRunSummary, FlowStepState } from '../../src/wire/flows'
import { KiteAppError } from '../../packages/kite-app-ui/src'
import { clock, lt, t, type MessageKey } from './i18n'
import type { RunBrief } from './types'
import alert from './icons/alert.svg'
import done from './icons/done.svg'
import pause from './icons/pause.svg'
import pending from './icons/pending.svg'
import running from './icons/running.svg'
import skipped from './icons/skipped.svg'

export type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'neutral'
const TONE: Record<FlowRunSummary['state'], Tone> = {
  awaiting_approval: 'warn', running: 'info', paused: 'warn', finishing: 'info', succeeded: 'ok', failed: 'bad',
  undone: 'neutral', stopped: 'neutral', rejected: 'neutral', expired: 'neutral', stale: 'warn', cleanup_failed: 'bad',
}
const byHand = (code?: FlowReason) => !code || code === 'by_user' || code === 'by_agent'
const isOpen = (r: RunBrief) => r.kind === 'environment' && r.state === 'running' && r.step?.kind === 'hold'

/** 流程停在请你确认的那一步。 */
const asksNow = (r: RunBrief) => r.state === 'paused' && r.code === 'needs_person' && r.step?.kind === 'confirm'
/** 有一张卡在等你：开始前的确认、中途的确认，或请求退回。 */
export const hasCard = (r: RunBrief) => r.state === 'awaiting_approval' || asksNow(r) || (isActive(r) && !!r.decisionId)

/** 清单里的一次只有摘要，看不出环境开好了没有，写「进行中」。 */
export function stateOf(r: FlowRunSummary | RunBrief): { text: string; tone: Tone } {
  const env = r.kind === 'environment'
  let key: MessageKey = `release.state.${r.state}`
  let tone = TONE[r.state]
  if (r.state === 'running' && env) {
    key = !('stepAt' in r) ? 'release.state.active' : isOpen(r) ? 'release.state.opened' : 'release.state.opening'
    if ('stepAt' in r && isOpen(r)) tone = 'ok'
  }
  if (r.state === 'paused') { if (byHand(r.code)) tone = 'neutral'; else key = 'release.state.halted' }
  if ('stepAt' in r && asksNow(r)) key = 'release.state.awaiting_approval'
  if (env && r.state === 'succeeded') { key = 'release.state.closed'; tone = 'neutral' }
  if (env && r.state === 'failed') key = 'release.state.notOpened'
  return { text: t(key), tone }
}

export const money = (m: { amountMinor: number; currency: string }) => {
  const v = (m.amountMinor / 100).toFixed(2)
  return m.currency === 'CNY' ? `¥${v}` : m.currency === 'USD' ? `$${v}` : `${v} ${m.currency}`
}

/** 停下的原因和下一步，都是服务端给的整句。被收回时的下一步是按钮，不再写一遍。 */
const reasonOf = (r: RunBrief) => [lt(r.step?.reason), r.code === 'resource_lost' ? '' : lt(r.step?.next)].filter(Boolean).join('\n')
/** 状态下面的那句话；没有要说的就空着，位置照留。 */
export function noteOf(r: RunBrief): string {
  if (isOpen(r)) {
    const note = r.releaseAt ? t('release.note.open', { time: clock(r.releaseAt) }) : ''
    return note && r.spentEstimate.amountMinor > 0 ? t('release.note.spent', { note, amount: money(r.spentEstimate) }) : note
  }
  if (r.state === 'stale') return t('release.note.stale')
  if (asksNow(r)) return ''
  if (r.state === 'cleanup_failed') return reasonOf(r) || t(`release.note.left.${r.kind}`)
  if (r.state === 'finishing') {
    if (r.code === 'result_unknown') return r.releaseAt && +new Date(r.releaseAt) > Date.now() ? t('release.note.maybeOn', { time: clock(r.releaseAt) }) : t('release.note.checkingOff')
    if (r.code) return reasonOf(r)
    return r.outcome === 'stopped' && r.step?.state === 'running' ? t('release.note.waiting', { step: lt(r.step.label) }) : ''
  }
  return r.state === 'paused' || r.state === 'failed' ? reasonOf(r) : ''
}
/** 输出里的一行：原样的输出直接显示，进展写成一句话；对用户没有意义的不显示。 */
export function lineOf(e: FlowEvent): string {
  if (e.level === 'omitted') return t('release.line.omitted')
  if (e.level === 'exit') {
    const code = e.text.trim()
    return /^-?\d+$/.test(code) ? t('release.exitCode', { code }) : e.text
  }
  if (e.level !== 'state') return e.text
  const what = e.text.split(':')[0]
  if (what === 'retry' || what === 'again') return t('release.line.again')
  return ['running', 'done', 'failed', 'unknown', 'skipped'].includes(what) ? t(`release.step.${what as FlowStepState}`) : ''
}

const NO: Record<string, MessageKey> = {
  flow_rev_conflict: 'release.no.changed', flow_action_not_allowed: 'release.no.changed', flow_run_ended: 'release.no.changed',
  flow_not_found: 'release.no.gone', flow_unavailable: 'release.no.unavailable', flow_invalid: 'release.start.invalid', more_inputs: 'release.start.more',
  app_disabled: 'release.no.off', app_not_found: 'release.no.off', app_permission_required: 'release.no.allowed', app_not_allowed: 'release.no.allowed', app_tool_undeclared: 'release.no.allowed',
  app_unavailable: 'release.no.reach', app_store_down: 'release.no.reach', app_rate_limited: 'release.no.often',
}
export const codeOf = (e: unknown): string => (e instanceof KiteAppError ? (e.data as { toolCode?: string } | undefined)?.toolCode ?? e.code : '')
/** 为什么没成：认得的写清楚，其余用给出的那一句。 */
export const sayOf = (e: unknown, other: MessageKey): string => t(NO[codeOf(e)] ?? other)

/** 只能由本人做的那几种不在这里，由云鸢的弹框来做。 */
const ORDER = ['request_undo', 'pause', 'resume', 'retry', 'end_hold', 'stop'] as const satisfies readonly FlowAction[]
/** 能点的按钮，「停止」总在最右。环境开着时只留「现在关闭」，它就是停止；这时没有可暂停的。 */
export const buttonsOf = (r: RunBrief) => ORDER.filter((a) => r.actions.includes(a) && !(r.actions.includes('end_hold') && (a === 'stop' || a === 'pause')))

/** 一步现在的样子：这一次停着时，做到一半的那步也是停着的。 */
export type Look = FlowStepState | 'paused' | 'halted'
export const lookOf = (state: FlowStepState, r: FlowRunSummary): Look => (state === 'running' && r.state === 'paused' ? (byHand(r.code) ? 'paused' : 'halted') : state)
/** 还没结束：这时再开始一次只会被挡回。 */
const OVER = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']
export const isOver = (r: Pick<FlowRunSummary, 'state'>) => OVER.includes(r.state)
/** 没结束就占着，不能再开始一次；有东西没清理掉也算没结束 */
export const isActive = (r?: FlowRunSummary) => !!r && !isOver(r)
export const busyOf = (r?: FlowRunSummary) => (r && isActive(r) ? t(r.state === 'cleanup_failed' ? 'release.busy.cleanup' : 'release.busy', { version: r.versionLabel }) : undefined)

export const STEP: Record<Look, { icon: string; tone: Tone }> = {
  pending: { icon: pending, tone: 'neutral' }, running: { icon: running, tone: 'info' }, done: { icon: done, tone: 'ok' },
  failed: { icon: alert, tone: 'bad' }, unknown: { icon: alert, tone: 'warn' }, skipped: { icon: skipped, tone: 'neutral' },
  paused: { icon: pause, tone: 'neutral' }, halted: { icon: pause, tone: 'warn' },
}
/** 图标地址写成带引号的 url()：图标会被内联成 data: 地址。 */
export const iconSrc = (src: string) => ({ '--src': `url("${src}")` })
/** 用了多久，分:秒；超过一小时带上小时。 */
export function lasted(from?: string, to?: string | number): string {
  if (!from || !to) return ''
  const s = Math.max(0, Math.floor((+new Date(to) - +new Date(from)) / 1000))
  const two = (n: number) => String(n).padStart(2, '0')
  return `${s >= 3600 ? `${Math.floor(s / 3600)}:` : ''}${two(Math.floor(s / 60) % 60)}:${two(s % 60)}`
}
