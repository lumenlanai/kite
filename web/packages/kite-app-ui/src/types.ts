/** 表格一列。 */
export interface KTableColumn {
  key: string
  label: string
  align?: 'left' | 'right'
  nowrap?: boolean
  width?: string
}

/** 表格一行：键值对，列按 key 取值。 */
export type KTableRow = Record<string, any>

/** 标签页一项。 */
export interface KTabItem {
  key: string
  label: string
  count?: number | string
}

/** 下拉一项。 */
export interface KSelectOption {
  value: string
  label: string
}
