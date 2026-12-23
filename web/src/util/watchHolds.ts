// 成员在等什么（观察 / 定时器）的读法：等待图标、悬停提示、对话结尾行、页头「等待中」都从这里取，口径只有一份。
// 文案全在 i18n（holds.*）；label、note、进度来自成员与命令输出，只当纯文本使用，不进任何 HTML。
import { locale, t } from '../i18n'
import type { SessionWatchlist, WatchlistTimer, WatchlistWatch } from '../wire/watchlist'

export type HoldKind = 'watching' | 'paused' | 'handoff' | 'timer'

const pad = (n: number) => String(n).padStart(2, '0')
/** 本地时区的 HH:mm；不在今天时前面带上日期。 */
function clock(ms: number): string {
  const d = new Date(ms)
  const at = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  if (d.toDateString() === new Date().toDateString()) return at
  return locale.value === 'zh' ? `${d.getMonth() + 1}/${d.getDate()} ${at}` : `${new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric' }).format(d)} ${at}`
}

/** 页头「等待中 {n}」的数：未结的观察 + 有效的定时器，和浮层里的行一一对应。 */
export function holdCount(wl: SessionWatchlist | undefined): number {
  return wl ? wl.watches.length + wl.timers.length : 0
}

function earliestTimer(wl: SessionWatchlist): WatchlistTimer | undefined {
  return wl.timers.reduce<WatchlistTimer | undefined>((a, b) => (!a || b.nextAt < a.nextAt ? b : a), undefined)
}

/** 三处等待图标共用的判断：有观察在跑 > 观察暂停中 > 结局待成员接手 > 只有定时器；什么都没有返回 null。 */
export function holdKind(wl: SessionWatchlist | undefined): HoldKind | null {
  if (!wl) return null
  if (wl.watches.some((w) => !w.paused)) return 'watching'
  if (wl.watches.length) return 'paused'
  if (wl.pendingWakes > 0) return 'handoff'
  if (wl.timers.length) return 'timer'
  return null
}

export function holdChipText(wl: SessionWatchlist | undefined): string {
  const kind = holdKind(wl)
  if (!kind || !wl) return ''
  if (kind === 'watching') return t('holds.chip.watching')
  if (kind === 'paused') return t('holds.chip.paused')
  if (kind === 'handoff') return t('holds.chip.handoff')
  return t('holds.chip.timer', { time: clock(earliestTimer(wl)!.nextAt) })
}

const join = (parts: (string | undefined)[]) => parts.filter(Boolean).join(' · ')

/** 一条观察的明细（浮层第二行）：第 k/n 步 · 进度 · 最晚 HH:mm。 */
export function watchDetail(w: WatchlistWatch): string {
  return join([w.step ? t('holds.tip.step', { k: w.step.k, n: w.step.n }) : '', w.progress, t('holds.row.deadline', { time: clock(w.deadlineAt) })])
}
/** 一个定时器的明细（浮层第二行）：下次 HH:mm · 还剩 n 次。 */
export function timerDetail(x: WatchlistTimer): string {
  return join([t('holds.tip.next', { time: clock(x.nextAt) }), t('holds.tip.left', { n: Math.max(0, x.maxWakes - x.fired) })])
}

/** 成员行的悬停提示与读屏：先说在等什么，再逐项写明细；只有定时器时明细里已有时间，不重复。 */
export function holdFullText(wl: SessionWatchlist | undefined): string {
  return join([holdKind(wl) === 'timer' ? '' : holdChipText(wl), ...holdTip(wl)])
}

/** 逐项明细，最多 5 项。 */
function holdTip(wl: SessionWatchlist | undefined): string[] {
  if (!wl) return []
  const lines = [
    ...wl.watches.map((w) => join([t('holds.tip.watch', { label: w.label }), w.step ? t('holds.tip.step', { k: w.step.k, n: w.step.n }) : '', w.progress, t('holds.tip.deadline', { time: clock(w.deadlineAt) })])),
    ...wl.timers.map((x) => join([t('holds.tip.timer', { note: x.note }), t('holds.tip.next', { time: clock(x.nextAt) }), t('holds.tip.left', { n: Math.max(0, x.maxWakes - x.fired) })])),
  ]
  return lines.slice(0, 5)
}

/** 对话最后一轮的结尾行：在等观察结果（最晚取最迟的截止）、停住了、有结果了、只有定时器时几点回来；什么都没有返回空，沿用原来的结尾。 */
export function holdEndText(wl: SessionWatchlist | undefined): string {
  if (!wl) return ''
  const kind = holdKind(wl)
  if (kind === 'paused') return t('holds.end.paused')
  if (kind === 'handoff') return t('holds.end.handoff')
  if (kind === 'watching') return t('holds.end.watch', { time: clock(Math.max(...wl.watches.map((w) => w.deadlineAt))) })
  const x = earliestTimer(wl)
  return x ? t('holds.end.timer', { time: clock(x.nextAt) }) : ''
}
