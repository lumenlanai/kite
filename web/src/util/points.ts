import { locale } from '../i18n'

/**
 * 灵光点余额怎么显示，全站只在这里写（用户 2026-11-17：不要显示小数，没意义）。
 *
 * · 向下取整：不把没有的那零点几显示成有（0.9 显示 0）；
 * · 千分位按界面语言的区域格式（中 9,293 / 英 9,293；日后加语言跟 locale 走）；
 * · 只管显示：判断「够不够」「还能做几张」仍用原值，不在这里取整参与计算。
 * 报价、单价、扣点明细不走这里（它们本来是整数或另有口径）。
 */
export function formatPoints(value: number): string {
  const n = Number.isFinite(value) ? Math.floor(value) : 0
  return new Intl.NumberFormat(locale.value === 'zh' ? 'zh-CN' : 'en-US', { maximumFractionDigits: 0 }).format(n)
}
