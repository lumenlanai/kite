// 表格视图的数据形状：CSV 与 xlsx 两个适配层都产出它，SheetView 只认这一种。
export interface SheetMerge {
  /** 左上角（0 起的行、列）与跨度。 */
  r: number
  c: number
  rows: number
  cols: number
}

export interface SheetData {
  name: string
  /** 每格一律是文本（数字、日期按单元格格式转成显示文本），视图只做文本插值。 */
  rows: string[][]
  merges: SheetMerge[]
  /** 原表比显示的多出行 / 列。 */
  truncatedRows: boolean
  truncatedCols: boolean
}
