import { locale, t } from '../../i18n'

// 🔴 「没有这个时间」不止是空串。
//
// 服务端的时间字段是 Go 的 time.Time，从没赋过值时序列化出来是 `0001-01-01T00:00:00Z`——
// 非空、能解析、格式化出来是个像模像样的日期。2026-08-27 实拍：某个从来没取到过额度的
// 目标（状态是「Agent not authorized」）显示成 `Quota as of 12/31, 04:07 PM`，
// 那是 0001 年经本地时区偏移后的样子，用户完全无从理解。
//
// 判据取 1990：真实业务时间不会早于它，而各种"零值"（0001、1970）都落在它下面。
export function hasInstant(value?: string): value is string {
  if (!value) return false
  const at = Date.parse(value)
  return Number.isFinite(at) && at > Date.UTC(1990, 0, 1)
}

export function dateTime(value?: string): string {
  if (!hasInstant(value)) return '—'
  return new Intl.DateTimeFormat(locale.value === 'zh' ? 'zh-CN' : 'en-US', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  }).format(new Date(value))
}

export function clockTime(value?: string): string {
  if (!hasInstant(value)) return ''
  const at = new Date(value)
  if (Number.isNaN(at.getTime())) return ''
  return at.toLocaleTimeString(locale.value, { hour: '2-digit', minute: '2-digit' })
}

function hourMinute(at: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(at.getHours())}:${pad(at.getMinutes())}`
}

// 列表右侧的时间（按浏览器本地时区算日界）：
// 今天「今天 16:49」、昨天「昨天 16:49」、今年更早「10月17日」、往年「2025年10月17日」；
// 英文 Today 16:49 / Yesterday 16:49 / Oct 17 / Oct 17, 2025。
export function listTime(value?: string, now: Date = new Date()): string {
  if (!hasInstant(value)) return ''
  const at = new Date(value)
  const dayStart = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate())
  // 用日历日相减再四舍五入：夏令时切换日一天不是 24 小时。
  const days = Math.round((dayStart(now).getTime() - dayStart(at).getTime()) / 86400000)
  if (days === 0) return t('listTime.today', { time: hourMinute(at) })
  if (days === 1) return t('listTime.yesterday', { time: hourMinute(at) })
  const month = locale.value === 'zh' ? at.getMonth() + 1 : new Intl.DateTimeFormat('en-US', { month: 'short' }).format(at)
  const day = at.getDate()
  if (at.getFullYear() === now.getFullYear()) return t('listTime.monthDay', { month, day })
  return t('listTime.fullDate', { year: at.getFullYear(), month, day })
}

// 悬停时给完整的本地日期时间。
export function fullTime(value?: string): string {
  if (!hasInstant(value)) return ''
  return new Intl.DateTimeFormat(locale.value === 'zh' ? 'zh-CN' : 'en-US', {
    year: 'numeric',
    month: 'long',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  }).format(new Date(value))
}
