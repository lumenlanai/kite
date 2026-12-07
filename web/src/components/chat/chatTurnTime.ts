// 每轮结束的分隔线前面那个「几点结束的」（XKW6 追加 2）：按浏览器本地时区（Intl，不手写偏移）、随界面语言写。
//   · 当天：HH:mm（24 小时制）；不是当天但在今年：月日 + HH:mm；跨年：再加年份。「当天」也按同一个时区判断。
//     中文的月份用 long（「11月4日」），numeric 会写成「11/4」。
//   · 悬停提示：完整日期时间到秒，带时区名。
//   · 没有结束时间（旧数据）或时间不可信：返回 null，分隔线照旧只写原来的内容。
import { interpolate } from '../../i18n'
import { chatMessages } from '../../i18n/chat'

export type TurnTimeLocale = keyof typeof chatMessages

const TAG: Record<TurnTimeLocale, string> = { zh: 'zh-CN', en: 'en-US' }
/** 2001-01-01 之前的时间当作缺失（epoch 0、秒当毫秒之类的旧数据），不画出 1970 年。 */
const MIN_REAL = Date.UTC(2001, 0, 1)

// Intl.DateTimeFormat 建一个很贵（4× 降速下每个约零点几毫秒），而分隔线每次重画都要写：同一组参数只建一次。
// 不指定时区的那几个在建出来时定下本地时区；页面开着时改了系统时区，要刷新才跟上。
const formats = new Map<string, Intl.DateTimeFormat>()
function fmt(tag: string, opts: Intl.DateTimeFormatOptions): Intl.DateTimeFormat {
  const key = `${tag}|${JSON.stringify(opts)}`
  let f = formats.get(key)
  if (!f) {
    f = new Intl.DateTimeFormat(tag, opts)
    formats.set(key, f)
  }
  return f
}

function ymd(at: number, timeZone?: string): string {
  const p = fmt('en-US', { year: 'numeric', month: '2-digit', day: '2-digit', timeZone }).formatToParts(at)
  const v = (k: string) => p.find((x) => x.type === k)?.value ?? ''
  return `${v('year')}-${v('month')}-${v('day')}`
}

/** 结束时间的显示文字与悬停提示；timeZone 不给时用浏览器本地时区（单测里指定时区）。 */
export function turnEndTime(endedAt: number | undefined, now: number, locale: TurnTimeLocale, timeZone?: string): { label: string; title: string } | null {
  if (typeof endedAt !== 'number' || !Number.isFinite(endedAt) || endedAt < MIN_REAL) return null
  const tag = TAG[locale] ?? TAG.zh
  const time = fmt(tag, { hour: '2-digit', minute: '2-digit', hourCycle: 'h23', timeZone }).format(endedAt)
  const a = ymd(endedAt, timeZone)
  const b = ymd(now, timeZone)
  let label = time
  if (a !== b) {
    const sameYear = a.slice(0, 4) === b.slice(0, 4)
    const date = fmt(tag, { ...(sameYear ? {} : { year: 'numeric' }), month: locale === 'en' ? 'short' : 'long', day: 'numeric', timeZone }).format(endedAt)
    label = interpolate(chatMessages[locale].turnEndDate, { d: date, t: time })
  }
  const title = fmt(tag, { year: 'numeric', month: 'long', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23', timeZoneName: 'long', timeZone }).format(endedAt)
  return { label, title }
}
