// CSV / TSV → 表格数据（papaparse 薄封装；换库只改这一个文件）。
import { SHEET_MAX_COLS, SHEET_MAX_ROWS } from '../../../util/previewLimits'
import type { SheetData } from './table'

export async function parseDelimited(text: string, opts: { name: string; tsv: boolean }): Promise<SheetData> {
  const { default: Papa } = await import('papaparse')
  const out = Papa.parse<string[]>(text, {
    delimiter: opts.tsv ? '\t' : '',
    preview: SHEET_MAX_ROWS + 1,
    skipEmptyLines: 'greedy',
  })
  const all = out.data
  const truncatedRows = all.length > SHEET_MAX_ROWS
  let truncatedCols = false
  const rows = all.slice(0, SHEET_MAX_ROWS).map((r) => {
    if (r.length > SHEET_MAX_COLS) truncatedCols = true
    return r.slice(0, SHEET_MAX_COLS).map((v) => String(v ?? ''))
  })
  return { name: opts.name, rows, merges: [], truncatedRows, truncatedCols }
}
