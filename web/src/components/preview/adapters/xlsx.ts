// xlsx → 每个工作表一份表格数据（SheetJS CE 0.20.3 薄封装；换库只改这一个文件）。
//
// 只读单元格的值：raw:false 按单元格格式出显示文本；不读公式、不读宏、不读样式。
// sheetRows 让库只解析前 N+1 行，超大的表不会整份进内存；!fullref 是原表真实范围，用来判断是否截断。
import { SHEET_MAX_COLS, SHEET_MAX_ROWS } from '../../../util/previewLimits'
import type { SheetData, SheetMerge } from './table'

export async function parseWorkbook(bytes: Uint8Array): Promise<SheetData[]> {
  const XLSX = await import('xlsx')
  const wb = XLSX.read(bytes, {
    type: 'array',
    dense: true,
    sheetRows: SHEET_MAX_ROWS + 1,
    cellFormula: false,
    cellHTML: false,
    cellStyles: false,
    bookVBA: false,
  })
  return wb.SheetNames.map((name) => {
    const ws = wb.Sheets[name]
    const full = ws?.['!fullref'] ?? ws?.['!ref']
    if (!ws || !full) return { name, rows: [], merges: [], truncatedRows: false, truncatedCols: false }
    const range = XLSX.utils.decode_range(full)
    const all = XLSX.utils.sheet_to_json<string[]>(ws, { header: 1, raw: false, defval: '', blankrows: true })
    const truncatedRows = range.e.r - range.s.r + 1 > SHEET_MAX_ROWS
    const truncatedCols = range.e.c - range.s.c + 1 > SHEET_MAX_COLS
    const rows = all.slice(0, SHEET_MAX_ROWS).map((r) => r.slice(0, SHEET_MAX_COLS).map((v) => String(v ?? '')))
    // 合并区域相对显示区（sheet_to_json 从 !ref 左上角起算），超出显示区的部分裁掉。
    const merges: SheetMerge[] = []
    for (const m of ws['!merges'] ?? []) {
      const r = m.s.r - range.s.r
      const c = m.s.c - range.s.c
      if (r < 0 || c < 0 || r >= rows.length || c >= SHEET_MAX_COLS) continue
      merges.push({
        r, c,
        rows: Math.min(m.e.r - m.s.r + 1, rows.length - r),
        cols: Math.min(m.e.c - m.s.c + 1, SHEET_MAX_COLS - c),
      })
    }
    return { name, rows, merges, truncatedRows, truncatedCols }
  })
}
