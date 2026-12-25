// 一次运行给人看的样子：状态叫什么、什么语气、停下的原因、能点哪些按钮。
import type { FlowAction, FlowReason, FlowRunSummary, FlowStepState } from '../../src/wire/flows'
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

const NAMED: Partial<Record<FlowReason, MessageKey>> = {
  plugin_changed: 'release.name.service', dependency_blocked: 'release.name.service', machine_offline: 'release.name.machine',
  resource_lost: 'release.name.vendor', vendor_unreachable: 'release.name.vendor', release_overdue: 'release.name.vendor',
}
/** 停下的原因；这些原因里服务端给的是名字，其余给的是对方的原话。 */
function reasonOf(code: FlowReason, r: RunBrief): string {
  const said = lt(r.step?.reason)
  const named = NAMED[code]
  if (named) return t(`release.reason.${code}`, { name: said || t(named), time: clock(r.releaseAt) })
  const text = t(`release.reason.${code}`)
  return said && text ? `${text}\n${said}` : text || said
}
/** 状态下面的那句话；没有要说的就空着，位置照留。 */
export function noteOf(r: RunBrief): string {
  if (isOpen(r)) return t('release.note.open', { time: clock(r.releaseAt), amount: money(r.spentEstimate) })
  if (r.state === 'stale') return t('release.note.stale')
  if (asksNow(r)) return ''
  if (r.state === 'cleanup_failed') return lt(r.step?.next) || lt(r.step?.reason) || t(`release.note.left.${r.kind}`)
  if (r.state === 'finishing') {
    if (r.code === 'result_unknown') return r.releaseAt && +new Date(r.releaseAt) > Date.now() ? t('release.note.maybeOn', { time: clock(r.releaseAt) }) : t('release.note.checkingOff')
    if (r.code) return reasonOf(r.code, r)
    return r.outcome === 'stopped' && r.step?.state === 'running' ? t('release.note.waiting', { step: lt(r.step.label) }) : ''
  }
  if (r.state === 'paused' && r.code === 'result_unknown' && !r.actions.includes('applied')) return t('release.note.checkingOn')
  return r.code && (r.state === 'paused' || r.state === 'failed') ? reasonOf(r.code, r) : ''
}

const ORDER: FlowAction[] = ['request_undo', 'applied', 'not_applied', 'console_checked', 'handled', 'pause', 'resume', 'retry', 'end_hold', 'stop']
/** 能点的按钮，「停止」总在最右。环境开着时「现在关闭」就是停止，不并排放两个。 */
export const buttonsOf = (r: RunBrief) => ORDER.filter((a) => r.actions.includes(a) && !(a === 'stop' && r.actions.includes('end_hold')))

/** 一步现在的样子：这一次停着时，做到一半的那步也是停着的。 */
export type Look = FlowStepState | 'paused' | 'halted'
export const lookOf = (state: FlowStepState, r: FlowRunSummary): Look => (state === 'running' && r.state === 'paused' ? (byHand(r.code) ? 'paused' : 'halted') : state)
/** 还没结束：这时再开始一次只会被挡回。 */
export const isActive = (r?: FlowRunSummary) => !!r && ['awaiting_approval', 'running', 'paused', 'finishing'].includes(r.state)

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
