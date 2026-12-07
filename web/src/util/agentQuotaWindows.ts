// 智能体订阅额度窗口的展示投影与「最该看哪一项」择优。
// 侧栏额度挂件（AgentQuotaRail）与行动页主对话的紧凑额度（AgentQuotaChip）共用这一份，
// 水位分档仍以 @/util/quotaLevel 为唯一口径。
import { t } from '../i18n'
import { quotaLevel, type QuotaLevel } from './quotaLevel'
import type { AgentQuotaBalance, AgentQuotaBucket, AgentQuotaResponse, AgentQuotaWindow } from '../wire/events'

export interface QuotaWindowView {
  key: string
  /** 完整名称：有分组名时为「分组 · 窗口」。 */
  label: string
  /** 只有窗口本身（「5 小时」「每周」），紧凑位用。 */
  shortLabel: string
  usedPercent: number
  remainingPercent: number
  unlimited: boolean
  /** 毫秒；没有可信的重置时刻时为 0。 */
  resetsAtMs: number
  level: QuotaLevel
  /** 照当前窗口内的用量速度，预计在重置前用完的时刻（毫秒）；不会在重置前用完或算不出时为 null。 */
  projectedOutAtMs: number | null
}

function quotaWindowLabel(window: AgentQuotaWindow): string {
  if (window.windowDurationMins === 300) return t('agentQuota.window.fiveHours')
  if (window.windowDurationMins === 10080) return t('agentQuota.window.weekly')
  if (window.source === 'billing_period') return t('agentQuota.window.billingPeriod')
  if (window.source) return window.source
  if (window.windowDurationMins && window.windowDurationMins > 0) {
    return t('agentQuota.window.minutes', { n: window.windowDurationMins })
  }
  return t('agentQuota.window.unknown')
}

// 预计耗尽只在窗口已经走过一段之后才算：窗口刚开头那几分钟的速度说明不了什么，
// 拿它外推会把「刚用了一点」误报成「马上用完」。
const PROJECTION_MIN_ELAPSED_RATIO = 0.05
const PROJECTION_MIN_ELAPSED_MS = 10 * 60_000

function projectedOutAt(
  usedPercent: number,
  windowDurationMins: number | undefined,
  resetsAtMs: number,
  nowMs: number,
): number | null {
  if (!windowDurationMins || windowDurationMins <= 0 || !resetsAtMs || resetsAtMs <= nowMs) return null
  if (!(usedPercent > 0) || usedPercent >= 100) return null
  const durationMs = windowDurationMins * 60_000
  const elapsedMs = durationMs - (resetsAtMs - nowMs)
  if (elapsedMs < Math.max(PROJECTION_MIN_ELAPSED_MS, durationMs * PROJECTION_MIN_ELAPSED_RATIO)) return null
  const perMs = usedPercent / elapsedMs
  const outAt = nowMs + (100 - usedPercent) / perMs
  return outAt < resetsAtMs ? outAt : null
}

export function quotaWindowViews(buckets: AgentQuotaBucket[] | undefined, nowMs = Date.now()): QuotaWindowView[] {
  const out: QuotaWindowView[] = []
  for (const [bi, bucket] of (buckets ?? []).entries()) {
    for (const [wi, window] of (bucket.windows ?? []).entries()) {
      // usedPercent 缺失/非数即整窗口不画；真 0% 仍是真值，可正常画。
      if (!window.unlimited && !Number.isFinite(window.usedPercent)) continue
      const base = quotaWindowLabel(window)
      const used = window.unlimited ? 0 : Math.min(100, Math.max(0, window.usedPercent))
      const resetsAtMs =
        window.resetsAt && Number.isFinite(window.resetsAt) && window.resetsAt > 0 ? window.resetsAt * 1000 : 0
      out.push({
        key: `${bucket.id ?? bi}:${window.source ?? wi}:${window.windowDurationMins ?? ''}`,
        label: bucket.name ? `${bucket.name} · ${base}` : base,
        shortLabel: base,
        usedPercent: used,
        remainingPercent: window.unlimited ? 100 : 100 - used,
        unlimited: !!window.unlimited,
        resetsAtMs,
        level: window.unlimited ? 'ok' : quotaLevel(used),
        projectedOutAtMs: window.unlimited ? null : projectedOutAt(used, window.windowDurationMins, resetsAtMs, nowMs),
      })
    }
  }
  return out
}

const LEVEL_RANK: Record<QuotaLevel, number> = { critical: 2, low: 1, ok: 0 }

/**
 * 「最快用完」的那一项排在前面（返回负数表示 a 更该先看）。规则依次：
 *  1. 不限量的窗口永远排最后；
 *  2. 已经用完的最先——好几个都用完时，恢复得最晚的那个更要紧（它卡住你的时间最长）；
 *  3. 水位档更高的先（即将到限 > 额度不足 > 充足，口径同 quotaLevel）；
 *  4. 同档内，照当前速度会在重置前用完的先，预计用完得越早越先；
 *  5. 剩余比例更少的先；
 *  6. 还分不出来时，重置得更晚的先（同样剩 18%，每周的比 5 小时的更难熬）。
 * 都相同则保持原顺序（Array.prototype.sort 稳定）。
 */
function compareQuotaUrgency(a: QuotaWindowView, b: QuotaWindowView): number {
  if (a.unlimited !== b.unlimited) return a.unlimited ? 1 : -1
  const aOut = a.remainingPercent <= 0
  const bOut = b.remainingPercent <= 0
  if (aOut !== bOut) return aOut ? -1 : 1
  if (aOut && bOut) return b.resetsAtMs - a.resetsAtMs
  if (a.level !== b.level) return LEVEL_RANK[b.level] - LEVEL_RANK[a.level]
  const aProj = a.projectedOutAtMs
  const bProj = b.projectedOutAtMs
  if ((aProj === null) !== (bProj === null)) return aProj === null ? 1 : -1
  if (aProj !== null && bProj !== null && aProj !== bProj) return aProj - bProj
  if (a.remainingPercent !== b.remainingPercent) return a.remainingPercent - b.remainingPercent
  return b.resetsAtMs - a.resetsAtMs
}

/** 按紧迫程度排好的全部窗口；第一项就是默认要显示的那一项。 */
export function sortQuotaByUrgency(views: QuotaWindowView[]): QuotaWindowView[] {
  return [...views].sort(compareQuotaUrgency)
}

export function primaryQuotaWindow(views: QuotaWindowView[]): QuotaWindowView | null {
  return sortQuotaByUrgency(views)[0] ?? null
}

/** 这份回包有没有读数：额度桶或账户余额任一非空（凡判「有没有读数」都用它）。 */
export function hasQuotaReading(r: Pick<AgentQuotaResponse, 'buckets' | 'balances'> | null | undefined): boolean {
  return !!r && (r.buckets !== undefined || !!r.balances?.length)
}

/** 账户余额的写法：按币种带符号（¥12.34）；金额是十进制字符串原值，小数位不丢；认不出的币种退回「币种 金额」。 */
export function formatBalance(b: AgentQuotaBalance, lang: 'zh' | 'en'): string {
  const n = Number(b.amount)
  const digits = Math.max(2, b.amount.split('.')[1]?.length ?? 0)
  try {
    if (!Number.isFinite(n)) throw new RangeError('amount')
    return new Intl.NumberFormat(lang === 'zh' ? 'zh-CN' : 'en-US', { style: 'currency', currency: b.currency, currencyDisplay: 'narrowSymbol', minimumFractionDigits: digits, maximumFractionDigits: digits }).format(n)
  } catch {
    return `${b.currency} ${b.amount}`
  }
}
