// 「没有这个时间」的跨端识别。
//
// 🔴 Go 的 `time.Time` 零值序列化出来是 `"0001-01-01T00:00:00Z"`，而 `omitempty` 对它
// 不生效（结构体判不出「空」）。这个串**非空、能被 `new Date()` 解析、算出来的差值是个
// 合法的巨大数字**——「!iso」「Number.isNaN(diff)」这类防御一条都拦不住它。
//
// 2026-09-02 用户实拍：记忆页上写着「依据 3 次，最近一次 **739860 天前**」。
// 739860 天 ÷ 365.25 ≈ 2026 年——那正是从公元元年数到今天。它不是「不准」，是把「没有」
// 当成了一个真实时刻。
//
// 服务端那一头已经改成不下发零值（见 relay 的 MemoryEvidence.MarshalJSON），这里是
// **另一半**：存量数据、别的接口、还没改过的路径都可能再送一个零值过来，而消费方不该
// 各自防一遍。。

// Go time.Time 零值的两种常见序列化形态（带纳秒与不带）。
const GO_ZERO_TIME_PREFIX = '0001-01-01T00:00:00'

/** 报告这个时间串是不是一个**真实存在过的时刻**。空、非法、Go 零值都返回 false。 */
export function hasRealTime(iso?: string | null): boolean {
  const value = (iso ?? '').trim()
  if (!value) return false
  if (value.startsWith(GO_ZERO_TIME_PREFIX)) return false
  const ms = new Date(value).getTime()
  if (Number.isNaN(ms)) return false
  // 早于 1970 的时刻在这套产品里没有意义（最早的记录也在 2025 年之后）：
  // 那多半是另一种零值形态，按「没有」处理比显示成「两万天前」诚实。
  return ms > 0
}
