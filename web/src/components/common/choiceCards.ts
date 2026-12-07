// 「选一个」能力卡片的数据形态（ChoiceCards / ChoiceCard 共用）。
// 矩阵（选项 × 维度）每处只写在一个 *Matrix.ts 里，卡片、文案测试、视觉门都读它。

/** ✓ / — / 不带图标的纯说明行。 */
export type ChoiceMark = 'yes' | 'no' | 'none'

export interface ChoiceRow {
  /** 维度键（同一组卡片里每张卡的第 i 行是同一个维度）。 */
  key: string
  mark: ChoiceMark
  label: string
  /** 灰色短说明，可空。 */
  note?: string
}

/** 卡顶的场景条与卡名前的小标志（都是独立 SVG，当遮罩用）；tone 是配色名，颜色由样式按它取。 */
export interface ChoiceArt {
  src: string
  mark: string
  tone: string
}

export interface ChoiceOption {
  id: string
  name: string
  /** 卡头的小标（如「推荐」）。 */
  badge?: string
  /** 费用行：主行 + 可选副行。 */
  fee?: string
  feeSub?: string
  /** 不可选时顶部的一行短原因。 */
  reason?: string
  rows: ChoiceRow[]
  /** 卡底按钮文字。 */
  cta: string
  /** 深链指定或这一步推荐的那张。 */
  emphasized?: boolean
  /** 单选模式下当前选中的那张。 */
  selected?: boolean
  /** 不可选：卡面降低对比度、按钮禁用，但不隐藏。 */
  disabled?: boolean
  /** 有它时卡顶画场景条、卡名前加标志（如「添加设备」四种设备）。 */
  art?: ChoiceArt
}

export type ChoiceMode = 'action' | 'select'
