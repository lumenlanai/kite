// 「模型报错停下」的界面文案：只按归一码（class × code × suppressed）查表，查不到走「未识别」那一行；
// 界面里不出现码、原生错误名或模型服务原文（excerpt 不在这里用）。时间按用户语言格式化，不露 RFC3339。
import { interpolate, type Locale } from './.'
import type { ModelStopView } from '../wire/view'
import { modelStopMessages } from './modelStopCopy'
import { agentDisplayOf } from '../util/agentDisplay'

export { modelStopMessages }

/** 已有文案的 class.code 组合；其余一律「未识别」。 */
const REASONS: Record<string, 'capacity' | 'quota' | 'account' | 'stream' | 'context' | 'request' | 'unknown'> = {
 'general.capacity': 'capacity',
 'general.quota': 'quota',
 'general.account': 'account',
 'transient.stream': 'stream',
 'needs_action.context': 'context',
 'needs_action.request': 'request',
}

/** 时刻按用户语言格式化：今天只写时分，其它日子带月日；认不出的返回空串（由调用方换成不带时间的那一句）。 */
export function modelStopTime(iso: string | undefined, lang: Locale, now = new Date()): string {
 const at = iso ? new Date(iso) : null
 if (!at || Number.isNaN(at.getTime())) return ''
 const tag = lang === 'zh' ? 'zh-CN' : 'en-US'
 const time: Intl.DateTimeFormatOptions = { hour: '2-digit', minute: '2-digit', hour12: lang !== 'zh' }
 if (at.toDateString() === now.toDateString()) return new Intl.DateTimeFormat(tag, time).format(at)
 const date: Intl.DateTimeFormatOptions = { month: 'short', day: 'numeric', ...(at.getFullYear() !== now.getFullYear() ? { year: 'numeric' } : {}) }
 return new Intl.DateTimeFormat(tag, { ...date, ...time }).format(at)
}

/** 后台说这一家怎么登录（能力位 login）。 */
export interface ModelStopLogin { where?: string; command?: string }

export interface ModelStopText {
 /** 原因行：永远有；多句之间用换行符（界面按换行显示）。 */
 reason: string
 /** 为什么没续 / 续了几次：没有可说的就是空串。 */
 note: string
 /** 这一句后面该放的动作：terminal = 「到终端登录」。 */
 action?: 'terminal'
}

/** 侧栏「任务」里停下状态的短说法。 */
const statusMessages = {
 zh: { login: '需要重新登录', usage: '用量到上限', usageAt: '用量到上限 · 预计 {time} 恢复', rate: '请求太频繁', stopped: '停下了' },
 en: { login: 'Needs sign-in', usage: 'Usage limit', usageAt: 'Usage limit · resets ~{time}', rate: 'Too many requests', stopped: 'Stopped' },
} as const

const resumeMs = (stop: ModelStopView): number => (stop.resumeAt ? Date.parse(stop.resumeAt) : NaN)

/** 登录、额度这两类按 code / limit / resumeAt / recoveredAt 出句；别的 code 返回 null 走查表。 */
/** 到终端登录该怎么做：只按后台给这一家的登录方式说；没给就只说「按提示登录」。 */
function loginHint(lang: Locale, login?: ModelStopLogin | null): string {
 const w = modelStopMessages[lang]
 const command = login?.command?.trim()
 if (command && login?.where === 'tui') return interpolate(w.loginHintTui, { command })
 if (command && login?.where === 'shell') return interpolate(w.loginHintShell, { command })
 return w.loginHintGeneric
}

function describeLoginOrQuota(stop: ModelStopView, lang: Locale, now: Date, login?: ModelStopLogin | null): ModelStopText | null {
 const w = modelStopMessages[lang]
 if (stop.class !== 'general') return null
 if (stop.code === 'login') {
  if (stop.recoveredAt) return { reason: w.loginOk, note: '' }
  const agent = agentDisplayOf(stop.vendor) ?? stop.vendor
  return { reason: `${interpolate(w.login, { agent })}\n${loginHint(lang, login)}`, note: '', action: 'terminal' }
 }
 if (stop.code !== 'quota') return null
 if (stop.limit === 'rate') return { reason: w.quotaRate, note: '' }
 const at = resumeMs(stop)
 if (stop.limit === 'usage' && !Number.isNaN(at)) {
  if (at <= now.getTime()) return { reason: w.quotaPassed, note: '' }
  const time = modelStopTime(stop.resumeAt, lang, now)
  if (time) return { reason: `${interpolate(w.quotaUntil, { time })}\n${w.quotaUntilHint}`, note: '' }
 }
 return { reason: w.quotaUnsure, note: '' }
}

/** 侧栏「任务」里的停下状态文字。 */
export function describeModelStopStatus(stop: ModelStopView, lang: Locale, now = new Date()): string {
 const w = statusMessages[lang]
 if (stop.code === 'login') return w.login
 if (stop.code === 'quota') {
  if (stop.limit === 'rate') return w.rate
  if (stop.limit === 'usage') {
   const at = resumeMs(stop)
   const time = !Number.isNaN(at) && at > now.getTime() ? modelStopTime(stop.resumeAt, lang, now) : ''
   return time ? interpolate(w.usageAt, { time }) : w.usage
  }
 }
 return w.stopped
}

/** stop 为空（读不到这一轮的原因）按「未识别」说。Claude Code 与「按类别不续」不解释为什么不续，只说原因。 */
export function describeModelStop(stop: ModelStopView | null | undefined, lang: Locale, now = new Date(), login?: ModelStopLogin | null): ModelStopText {
 const w = modelStopMessages[lang]
 if (!stop) return { reason: w.unknown, note: '' }
 const special = describeLoginOrQuota(stop, lang, now, login)
 if (special) return special
 const key = REASONS[`${stop.class}.${stop.code}`] ?? 'unknown'
 const ac = stop.autoContinue
 const reason: string = w[key]
 if (!ac) return { reason, note: '' }
 if (key === 'stream' && ac.state === 'scheduled') {
  const at = ac.nextAt ? Date.parse(ac.nextAt) : NaN
  if (!Number.isNaN(at)) return { reason: interpolate(w.streamScheduled, { n: Math.max(0, Math.round((at - now.getTime()) / 1000)) }), note: '' }
 }
 switch (ac.suppressed) {
  case 'watched': return { reason, note: w.watched }
  case 'limit': return { reason, note: w.limit }
  case 'unsupported': return { reason, note: w.unsupported }
  case 'breaker': {
   const time = modelStopTime(stop.breaker?.until, lang, now)
   return { reason, note: time ? interpolate(w.breaker, { time }) : w.breakerOpen }
  }
  // vendor / class：按家、按类别不续，原因行已经说清，不再解释；不认识的取值也不外露。
  default: return { reason, note: ac.count > 0 ? interpolate(w.continued, { count: ac.count }) : '' }
 }
}
