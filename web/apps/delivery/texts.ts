// 时间、大小和版本号的写法。时间按用户所在时区。
import type { LocalText } from '../../src/wire/events'

let zone: string | undefined
export function setZone(raw?: string): void {
  try { zone = raw && new Intl.DateTimeFormat('en', { timeZone: raw }).resolvedOptions().timeZone } catch { zone = undefined }
}
/** 那一刻是哪一天，YYYY-MM-DD。 */
export function dayOf(iso: string | number): string {
  const p = Object.fromEntries(new Intl.DateTimeFormat('en', { timeZone: zone, year: 'numeric', month: '2-digit', day: '2-digit' }).formatToParts(new Date(iso)).map((x) => [x.type, x.value]))
  return `${p.year}-${p.month}-${p.day}`
}
/** 列表里的时间：今天只写几点，今年不写年份。 */
export function stamp(iso?: string | number): LocalText {
  if (!iso || Number.isNaN(+new Date(iso))) return { zh: '', en: '' }
  const at = new Date(iso), day = dayOf(iso), now = dayOf(Date.now())
  const clock = new Intl.DateTimeFormat('en-GB', { timeZone: zone, hour: '2-digit', minute: '2-digit' }).format(at)
  if (day === now) return { zh: `今天 ${clock}`, en: `Today ${clock}` }
  const o: Intl.DateTimeFormatOptions = { timeZone: zone, month: 'short', day: 'numeric', ...(day.slice(0, 4) === now.slice(0, 4) ? {} : { year: 'numeric' }) }
  return { zh: new Intl.DateTimeFormat('zh-CN', o).format(at).replace(/([年月])(?=\d)/g, ' $1 ').replace('日', ' 日'), en: new Intl.DateTimeFormat('en-US', o).format(at) }
}
/** 最近七天每天几件，最后一个是今天。 */
export function week(times: string[]): number[] {
  const days = Array.from({ length: 7 }, (_, i) => dayOf(Date.now() - (6 - i) * 864e5))
  return days.map((d) => times.filter((x) => dayOf(x) === d).length)
}
export function size(bytes: number): string {
  const units = ['B', 'KB', 'MB', 'GB']
  let n = bytes, i = 0
  for (; n >= 1024 && i < 3; i++) n /= 1024
  return `${i && n < 10 ? n.toFixed(1) : Math.round(n)} ${units[i]}`
}

/** 文字里的版本号，写成三段；没有就是空的。 */
export function versionIn(text: string, start = false): string {
  const m = text.match(start ? /^\s*[vm]?(\d+)\.(\d+)(?:\.(\d+))?(?![\d.])/i : /(\d+)\.(\d+)(?:\.(\d+))?/)
  return m ? `v${+m[1]}.${+m[2]}.${+(m[3] ?? 0)}` : ''
}
/** 名字合不合「v*-rc*」这样的写法。 */
export const fits = (name: string, pattern: string) => new RegExp(`^${pattern.split('*').map((s) => s.replace(/[.+?^${}()|[\]\\]/g, '\\$&')).join('.+')}$`).test(name)
