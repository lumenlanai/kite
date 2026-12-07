<script setup lang="ts">
// 表格视图：CSV / TSV 与 xlsx 共用。行号 + 列号、列号行吸顶、横向滚动、
// 合并单元格、多工作表页签、截断提示。单元格一律文本插值（不用 v-html，不用库自带的转 HTML）。
// 只在打开表格类文件时由 FilePreview 动态加载；xlsx 的解析库再按需加载，CSV 不会拉它。
import { computed, onMounted, ref, shallowRef } from 'vue'
import { locale, t } from '../../i18n'
import { SHEET_MAX_COLS, SHEET_MAX_ROWS } from '../../util/previewLimits'
import type { SheetData } from './adapters/table'

type Source = { kind: 'csv'; text: string; name: string; tsv: boolean } | { kind: 'xlsx'; bytes: Uint8Array }

const props = defineProps<{ source: Source }>()
const emit = defineEmits<{ ready: []; failed: [unknown] }>()

const sheets = shallowRef<SheetData[]>([])
const active = ref(0)
const sheet = computed<SheetData | null>(() => sheets.value[active.value] ?? null)

interface Cell { text: string; rowspan?: number; colspan?: number; hidden?: boolean }

const colCount = computed(() => sheet.value?.rows.reduce((n, r) => Math.max(n, r.length), 0) ?? 0)
const grid = computed<Cell[][]>(() => {
  const s = sheet.value
  if (!s) return []
  const width = colCount.value
  const out: Cell[][] = s.rows.map((r) => Array.from({ length: width }, (_, c) => ({ text: r[c] ?? '' })))
  for (const m of s.merges) {
    for (let r = m.r; r < m.r + m.rows && r < out.length; r++) {
      for (let c = m.c; c < m.c + m.cols && c < width; c++) out[r][c].hidden = r !== m.r || c !== m.c
    }
    const head = out[m.r]?.[m.c]
    if (head) {
      if (m.rows > 1) head.rowspan = m.rows
      if (m.cols > 1) head.colspan = m.cols
    }
  }
  return out
})

/** 0 起的列序号 → A、B…Z、AA… */
function colName(i: number): string {
  let n = i + 1
  let s = ''
  while (n > 0) {
    const m = (n - 1) % 26
    s = String.fromCharCode(65 + m) + s
    n = Math.floor((n - 1) / 26)
  }
  return s
}

const truncated = computed(() => !!sheet.value && (sheet.value.truncatedRows || sheet.value.truncatedCols))
const fmt = (n: number) => (locale.value === 'en' ? n.toLocaleString('en-US') : String(n))
const truncatedText = computed(() => t('preview.sheet.truncated', { rows: fmt(SHEET_MAX_ROWS), cols: fmt(SHEET_MAX_COLS) }))

onMounted(async () => {
  try {
    const src = props.source
    if (src.kind === 'csv') {
      const { parseDelimited } = await import('./adapters/csv')
      sheets.value = [await parseDelimited(src.text, { name: src.name, tsv: src.tsv })]
    } else {
      const [{ prepareOoxml }, { parseWorkbook }] = await Promise.all([
        import('../../util/ooxmlSanitize'),
        import('./adapters/xlsx'),
      ])
      sheets.value = await parseWorkbook(await prepareOoxml(src.bytes, { checkZipLimits: true }))
    }
    emit('ready')
  } catch (e) {
    emit('failed', e)
  }
})
</script>

<template>
  <div class="kfp-sheet" data-testid="sheet-view">
    <div class="kfp-sheet-scroll">
      <table v-if="sheet && sheet.rows.length" class="kfp-table">
        <thead>
          <tr>
            <th class="kfp-corner" aria-hidden="true"></th>
            <th v-for="c in colCount" :key="c" class="kfp-colh">{{ colName(c - 1) }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(row, r) in grid" :key="r">
            <th class="kfp-rowh">{{ r + 1 }}</th>
            <template v-for="(cell, c) in row" :key="c">
              <td v-if="!cell.hidden" :rowspan="cell.rowspan" :colspan="cell.colspan" data-testid="sheet-cell">{{ cell.text }}</td>
            </template>
          </tr>
        </tbody>
      </table>
      <p v-else-if="sheet" class="kfp-sheet-empty" data-testid="sheet-empty">{{ t('preview.sheet.empty') }}</p>
    </div>
    <p v-if="truncated" class="kfp-sheet-trunc" data-testid="sheet-truncated">{{ truncatedText }}</p>
    <div v-if="sheets.length > 1" class="kfp-sheet-tabs" role="tablist" :aria-label="t('preview.sheet.tabs')">
      <button
        v-for="(s, i) in sheets"
        :key="i"
        type="button"
        role="tab"
        class="kfp-sheet-tab"
        :class="{ on: i === active }"
        :aria-selected="i === active"
        :title="s.name"
        data-testid="sheet-tab"
        @click="active = i"
      >{{ s.name }}</button>
    </div>
  </div>
</template>

<style scoped>
.kfp-sheet {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
}
.kfp-sheet-scroll {
  flex: 1;
  min-height: 0;
  overflow: auto;
  border: 1px solid var(--line);
  border-radius: 6px;
  background: var(--paper);
}
.kfp-table {
  border-collapse: separate;
  border-spacing: 0;
  font-size: 12px;
  line-height: 1.45;
  color: var(--ink);
}
.kfp-table th,
.kfp-table td {
  border-right: 1px solid var(--line);
  border-bottom: 1px solid var(--line);
  padding: 4px 8px;
  white-space: pre;
  max-width: 360px;
  overflow: hidden;
  text-overflow: ellipsis;
  vertical-align: top;
  text-align: left;
}
.kfp-table thead th {
  position: sticky;
  top: 0;
  z-index: 2;
  background: var(--paper-2);
  color: var(--ink-2);
  font-weight: 500;
  text-align: center;
  font-variant-numeric: tabular-nums;
}
.kfp-rowh {
  position: sticky;
  left: 0;
  z-index: 1;
  background: var(--paper-2);
  color: var(--ink-faint);
  font-weight: 400;
  text-align: right !important;
  font-variant-numeric: tabular-nums;
  min-width: 32px;
}
.kfp-table thead .kfp-corner {
  left: 0;
  z-index: 3;
}
.kfp-sheet-empty {
  margin: 0;
  padding: 32px 12px;
  text-align: center;
  font-size: 12.5px;
  color: var(--ink-faint);
}
.kfp-sheet-trunc {
  flex: none;
  margin: 8px 0 0;
  font-size: 11.5px;
  color: var(--ink-faint);
}
.kfp-sheet-tabs {
  flex: none;
  display: flex;
  gap: 4px;
  margin-top: 8px;
  overflow-x: auto;
  scrollbar-width: thin;
}
.kfp-sheet-tab {
  flex: none;
  max-width: 180px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  border: 1px solid var(--line);
  background: none;
  color: var(--ink-2);
  font-size: 11.5px;
  padding: 4px 10px;
  border-radius: 5px;
  cursor: pointer;
}
.kfp-sheet-tab:hover:not(.on) {
  color: var(--azure);
  border-color: var(--azure);
}
.kfp-sheet-tab.on {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
</style>
