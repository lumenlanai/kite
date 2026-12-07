// 额度水位分档（单一真相源）——侧栏两条额度挂件（Kite 流量 TrafficMeter / 智能体订阅 AgentQuotaRail）共用。
//
// 用户反馈（2026-07-26）：进度条只有「蓝 / 到 80% 变黄」两档，逼近上限时没有更强的信号。
// 现收成三档，两条挂件必须**同一套口径与配色**，否则同一侧栏里两条进度条同色不同义：
//   · ok（<80%）  = 额度充足 → 长空青（--azure）
//   · low（≥80%） = 额度不足 → 牵丝金（--gold）
//   · critical（≥90%）= 即将到限 → 丹砂（--vermilion）
// 三色在浅色/暗色主题下都由已有 token 承载（见 styles/kite.css 的双主题定义），不引入新色值。

/** 「额度不足」起点（保留既有 80% 口径：留出反应时间，别等被拦住才知道）。 */
const QUOTA_LOW_PERCENT = 80
/** 「即将到限」起点（用户指定：90 以上转红）。 */
const QUOTA_CRITICAL_PERCENT = 90

export type QuotaLevel = 'ok' | 'low' | 'critical'

/** 按已用百分比取水位档；非数（未知额度）按充足处理，不虚报告警。 */
export function quotaLevel(usedPercent: number): QuotaLevel {
  if (!Number.isFinite(usedPercent)) return 'ok'
  if (usedPercent >= QUOTA_CRITICAL_PERCENT) return 'critical'
  if (usedPercent >= QUOTA_LOW_PERCENT) return 'low'
  return 'ok'
}
