// 思考深度档位次序的单一来源（与 wire/effort_tiers.go 的 EffortTiers 逐项对齐，由 TestEffortTiersMatchWeb 比对）。
// 次序从低到高；每一档带自己的别名：各家智能体对「最低一档」的叫法不同（Claude / Codex 写 none，DeepSeek 写 off），
// 它们是同一档。滑块的位置、标签、排序、换模型时的「落到不高于原档的最高一档」都只认这一张表，别处不再各写一份。
// 表里没有的取值（某家日后新出的档位）不参与高低比较，界面上显示原名。

export interface EffortTier {
  /** 这一档的规范名，也是 newSession.effort.level.<key> 文案键的后缀。 */
  readonly key: 'none' | 'minimal' | 'low' | 'medium' | 'high' | 'xhigh' | 'max'
  /** 各家的写法（含规范名自己），一律小写比较。 */
  readonly aliases: readonly string[]
}

const EFFORT_TIERS: readonly EffortTier[] = [
  { key: 'none', aliases: ['none', 'off'] },
  { key: 'minimal', aliases: ['minimal'] },
  { key: 'low', aliases: ['low'] },
  { key: 'medium', aliases: ['medium'] },
  { key: 'high', aliases: ['high'] },
  { key: 'xhigh', aliases: ['xhigh'] },
  { key: 'max', aliases: ['max'] },
]

/** 取值落在第几档（0 起，越大越深）；表外取值返回 -1。 */
export function effortTierRank(value: string | null | undefined): number {
  const v = (value ?? '').trim().toLowerCase()
  if (!v) return -1
  return EFFORT_TIERS.findIndex((tier) => tier.aliases.includes(v))
}

/** 取值对应的规范档名；表外取值返回 null。 */
export function effortTierKey(value: string | null | undefined): EffortTier['key'] | null {
  const i = effortTierRank(value)
  return i < 0 ? null : EFFORT_TIERS[i]!.key
}
