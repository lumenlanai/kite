// 子任务的用量写法：中文写数字加「词元」——「26.3 万词元」「8600词元」（满一万按「万」写，满一百万取整）；
// 英文保持 k / M——「Usage 263k」「Usage 1.2M」。界面上不出现「token」。没上报就不写，不估算。
// 单位与句式都在文案表里（i18n/chat.ts 的 subtaskUsage*），这里只算数。
import { interpolate } from '../i18n'
import { chatMessages } from '../i18n/chat'

/** 去掉多余的小数 0：13.0 → 13，13.10 → 13.1。 */
function trim(n: number, digits: number): string {
  return Number(n.toFixed(digits)).toString()
}

/** 数量部分（不含「用量」「词元」等词）。 */
export function formatUsageAmount(tokens: number, lang: 'zh' | 'en'): string {
  const n = Math.max(0, Math.round(tokens))
  const w = chatMessages[lang]
  if (lang === 'zh') {
    if (n >= 1_000_000) return interpolate(w.subtaskUsageWan, { n: Math.round(n / 10_000) })
    if (n >= 10_000) return interpolate(w.subtaskUsageWan, { n: trim(n / 10_000, 1) })
    return String(n)
  }
  if (n >= 1_000_000) return interpolate(w.subtaskUsageM, { n: trim(n / 1_000_000, 1) })
  if (n >= 100_000) return interpolate(w.subtaskUsageK, { n: Math.round(n / 1000) })
  if (n >= 1000) return interpolate(w.subtaskUsageK, { n: trim(n / 1000, 1) })
  return String(n)
}

/** 行上写的完整一段：中文「26.3 万词元」「8600词元」，英文「Usage 263k」。 */
export function formatUsage(tokens: number, lang: 'zh' | 'en'): string {
  return interpolate(chatMessages[lang].subtaskUsage, { amount: formatUsageAmount(tokens, lang) })
}
