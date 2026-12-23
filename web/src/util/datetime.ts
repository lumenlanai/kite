import { locale } from '../i18n'

/**
 * 时间怎么显示，全站收敛在这里。
 *
 * 两件事分开，别混：
 *   · **时区**取这台设备的——服务端回的一律是带 Z 的 UTC 时刻，
 *     服务端没有账号时区这个概念，也不做任何时区呈现（既有红线）；
 *   · **区域格式**取用户在云鸢里选的界面语言，不是浏览器默认区域设置。
 *
 * 🔴 第二件是此前散在各处的真缺陷：裸 `toLocaleString()` 跟的是浏览器默认区域，
 * 英文界面下照样渲出 `2026/8/23 01:14:44` 这种中文区域格式——那是文案门该拦的东西。
 */
function localeTag(): string {
  return locale.value === 'zh' ? 'zh-CN' : 'en-US'
}

/** 认不出的时间一律回落原样：宁可显示一个原始串，也不在界面上冒 `Invalid Date`。 */
function parse(input: string | number | Date | null | undefined): Date | null {
  if (input === null || input === undefined || input === '') return null
  const date = input instanceof Date ? input : new Date(input)
  return Number.isNaN(date.getTime()) ? null : date
}

/** 年月日 + 时分（默认）：列表、注脚、「上次整理」那一行都用它。 */
export function formatDateTime(
  input: string | number | Date | null | undefined,
  options: Intl.DateTimeFormatOptions = {},
): string {
  const date = parse(input)
  if (!date) return typeof input === 'string' ? input : ''
  return date.toLocaleString(localeTag(), {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    ...options,
  })
}

/** 只要日期那一截。 */
export function formatDate(input: string | number | Date | null | undefined): string {
  const date = parse(input)
  if (!date) return typeof input === 'string' ? input : ''
  return date.toLocaleDateString(localeTag(), {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
  })
}

/** 这台设备上的日期，YYYY-MM-DD；offset 往后数几天。 */
export function localDay(date: Date = new Date(), offset = 0): string {
  const d = new Date(date.getFullYear(), date.getMonth(), date.getDate() + offset)
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}
