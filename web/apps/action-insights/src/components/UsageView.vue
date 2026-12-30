<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { KButton, KEmpty, KFailed, KTable, toast, type KiteApp, type KTableColumn } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool } from '../api'
import { locale, t } from '../i18n'
import { formatUsd, friendlyModel, safeGroupText, unpricedNames } from '../format'
import type { UsageAmount, UsageReport, UsageRow } from '../types'

const props = defineProps<{ app: KiteApp; refreshKey?: number }>()
const emit = defineEmits<{ openSettings: [] }>()

type Dim = 'model' | 'action' | 'role'
const rangeDays = ref(30)
const dim = ref<Dim>('model')
const report = ref<UsageReport | null>(null)
const loading = ref(false)
const failed = ref(false)
const denied = ref(false)
const nextCursor = ref('')
const loadingMore = ref(false)
// 续页失败后停掉触底自动续取，改由表尾按钮重试。
const moreFailed = ref(false)
// 首屏锁定的查询条件：续页原样复用，只多带游标。
let query: Record<string, unknown> = {}
let seq = 0

const ranges = computed(() => [
  { days: 7 as const, label: t('actionInsights.usage.range7') },
  { days: 30 as const, label: t('actionInsights.usage.range30') },
  { days: 90 as const, label: t('actionInsights.usage.range90') },
])
const dims = computed<{ key: Dim; label: string }[]>(() => [
  { key: 'model', label: t('actionInsights.usage.byModel') },
  { key: 'action', label: t('actionInsights.usage.byAction') },
  { key: 'role', label: t('actionInsights.usage.byRole') },
])

async function load() {
  const mine = ++seq
  loading.value = true
  failed.value = false
  denied.value = false
  report.value = null
  nextCursor.value = ''
  loadingMore.value = false
  moreFailed.value = false
  const to = new Date()
  const from = new Date(to.getTime() - rangeDays.value * 24 * 60 * 60 * 1000)
  query = { from: from.toISOString(), to: to.toISOString(), groupBy: [dim.value], limit: 50 }
  try {
    const result = await readTool<UsageReport>(props.app, 'kite_get_usage_report', query)
    if (mine !== seq) return
    report.value = result
    nextCursor.value = result.nextCursor ?? ''
  } catch (error) {
    if (mine !== seq) return
    if (errorCode(error) === 'app_permission_required') denied.value = true
    else failed.value = true
  } finally {
    if (mine === seq) loading.value = false
  }
}

async function loadMore() {
  if (loadingMore.value || !nextCursor.value || !report.value) return
  const mine = seq
  loadingMore.value = true
  moreFailed.value = false
  try {
    const result = await readTool<UsageReport>(props.app, 'kite_get_usage_report', { ...query, cursor: nextCursor.value })
    if (mine !== seq) return
    const loaded = report.value.rows ?? []
    const seen = new Set(loaded.map((row) => JSON.stringify(row)))
    report.value = { ...report.value, rows: [...loaded, ...(result.rows ?? []).filter((row) => !seen.has(JSON.stringify(row)))] }
    nextCursor.value = result.nextCursor ?? ''
  } catch (error) {
    if (mine !== seq) return
    if (errorCode(error) === 'app_permission_required') denied.value = true
    else {
      moreFailed.value = true
      toast(t('actionInsights.err.more'), { tone: 'warn' })
    }
  } finally {
    if (mine === seq) loadingMore.value = false
  }
}

function pickRange(days: 7 | 30 | 90) {
  if (rangeDays.value === days) return
  rangeDays.value = days
  void load()
}

function pickDim(next: Dim) {
  if (dim.value === next) return
  dim.value = next
  void load()
}

const total = computed<UsageAmount>(() => report.value?.total ?? {})
const rows = computed<UsageRow[]>(() => report.value?.rows ?? [])
const costsAvailable = computed(() => report.value !== null && total.value.costUsd !== null)
function cardCost(value: number | null | undefined): string {
  if (!costsAvailable.value) return t('actionInsights.usage.unknownValue')
  return formatUsd(value)
}
type CostKind = 'reported' | 'estimated' | 'mixed' | 'unavailable'
function rowCost(row: UsageRow): { text: string; kind: CostKind; label: string } {
  if (row.costUsd === null || row.costUsd === undefined) {
    return { text: t('actionInsights.usage.unknownValue'), kind: 'unavailable', label: t('actionInsights.usage.costUnavailable') }
  }
  const reported = typeof row.reportedCostUsd === 'number' && Number.isFinite(row.reportedCostUsd) && row.reportedCostUsd > 0
  const estimated = typeof row.estimatedCostUsd === 'number' && Number.isFinite(row.estimatedCostUsd) && row.estimatedCostUsd > 0
  const kind: CostKind = reported && estimated ? 'mixed' : estimated ? 'estimated' : 'reported'
  const label = kind === 'mixed' ? t('actionInsights.usage.costMixed') : kind === 'estimated' ? t('actionInsights.usage.costEstimated') : t('actionInsights.usage.costReported')
  return { text: formatUsd(row.costUsd), kind, label }
}
const columns = computed<KTableColumn[]>(() => [
  { key: 'group', label: t('actionInsights.usage.group') },
  { key: 'cost', label: t('actionInsights.usage.cost'), align: 'right', nowrap: true },
  { key: 'tokens', label: t('actionInsights.usage.tokens'), align: 'right', nowrap: true },
  { key: 'calls', label: t('actionInsights.usage.calls'), align: 'right', nowrap: true },
])
const rowData = computed(() => rows.value.map((row, index) => ({
  ...row,
  key: `${index}:${dim.value}:${JSON.stringify(row.group ?? {})}`,
  label: rowLabel(row),
  cost: rowCost(row),
  tokenValue: tokenTotal(row),
  callValue: row.calls ?? 0,
})))
function rowLabel(row: UsageRow): string {
  if (dim.value === 'model') return friendlyModel(row.modelLabel)
  const label = safeGroupText(row.group?.[dim.value], dim.value, row)
  if (label) return label
  return dim.value === 'action' ? t('actionInsights.usage.unknownAction') : t('actionInsights.usage.unknownModel')
}
function tokenTotal(item: UsageAmount): number {
  const tk = item.tokens
  return (tk?.input ?? 0) + (tk?.output ?? 0) + (tk?.cacheRead ?? 0) + (tk?.cacheWrite ?? 0)
}
const unpriced = computed(() => total.value.unpricedModels ?? [])
const unpricedText = computed(() => {
  if (!unpriced.value.length) return ''
  return t('actionInsights.usage.unpriced', { names: unpricedNames(unpriced.value).join(locale.value === 'en' ? ', ' : '、'), n: unpriced.value.length })
})

watch(() => props.refreshKey, (next, prev) => { if (next !== undefined && next !== prev) void load() })
onMounted(() => { void load() })
</script>

<template>
  <section class="ai-usage" data-testid="ai-usage">
    <header class="ai-usage-head">
      <div class="ai-control-group">
        <span>{{ t('actionInsights.usage.range') }}</span>
        <KButton
          v-for="item in ranges" :key="item.days" size="sm"
          :variant="rangeDays === item.days ? 'primary' : undefined" :data-testid="`ai-range-${item.days}`"
          @click="pickRange(item.days)"
        >{{ item.label }}</KButton>
      </div>
      <div class="ai-control-group">
        <span>{{ t('actionInsights.usage.dimension') }}</span>
        <KButton
          v-for="item in dims" :key="item.key" size="sm"
          :variant="dim === item.key ? 'primary' : undefined" :data-testid="`ai-dim-${item.key}`"
          @click="pickDim(item.key)"
        >{{ item.label }}</KButton>
      </div>
    </header>
    <KEmpty v-if="denied" :title="t('actionInsights.err.permission')">
      <template #actions><button type="button" class="k-link" @click="emit('openSettings')">{{ t('actionInsights.err.openSettings') }}</button></template>
    </KEmpty>
    <KFailed v-else-if="failed" :message="t('actionInsights.err.generic')" :retry-label="t('actionInsights.retry')" @retry="load" />
    <template v-else>
      <div class="ai-cards">
        <div class="ai-card" data-testid="usage-reported">
          <span>{{ t('actionInsights.usage.reported') }}</span>
          <b>{{ cardCost(total.reportedCostUsd) }}</b>
        </div>
        <div class="ai-card" data-testid="usage-estimated">
          <span>{{ t('actionInsights.usage.estimatedGap') }}</span>
          <b>{{ cardCost(total.estimatedCostUsd) }}</b>
        </div>
        <div class="ai-card" data-testid="usage-full">
          <span>{{ t('actionInsights.usage.fullEstimate') }}</span>
          <b>{{ cardCost(total.estimateUsd) }}</b>
          <small v-if="report?.priceVersion" data-testid="usage-price-version">{{ t('actionInsights.usage.priceVersion', { v: report.priceVersion }) }}</small>
        </div>
      </div>
      <div v-if="unpriced.length" class="ai-unpriced" role="status" data-testid="usage-unpriced">{{ unpricedText }}</div>
      <KTable
        :columns="columns" :rows="rowData" row-key="key" :data-testid="'ai-usage-table'"
        :has-more="!!nextCursor && !moreFailed" :loading="loadingMore" @more="loadMore"
      >
        <template #empty>{{ loading && !report ? t('actionInsights.loading') : t('actionInsights.usage.empty') }}</template>
        <template #cell-group="{ row }">{{ row.label }}</template>
        <template #cell-cost="{ row }">
          <span class="ai-cost-cell" :data-cost-kind="row.cost.kind">
            <span>{{ row.cost.text }}</span>
            <small>{{ row.cost.label }}</small>
          </span>
        </template>
        <template #cell-tokens="{ row }">{{ row.tokenValue }}</template>
        <template #cell-calls="{ row }">{{ row.callValue }}</template>
        <template v-if="nextCursor" #foot>
          <button type="button" class="k-link" data-testid="ai-usage-more" :disabled="loadingMore" @click="loadMore">{{ t('actionInsights.list.more') }}</button>
        </template>
      </KTable>
    </template>
  </section>
</template>

<style scoped>
.k-link { min-height: 28px; padding: 2px 6px; border: 0; background: none; color: var(--k-accent); font: inherit; font-size: 13px; cursor: pointer; }
.k-link:disabled { opacity: .5; cursor: default; }
.ai-usage { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; padding: 12px 16px 14px; gap: 10px; }
.ai-usage-head { flex: none; display: flex; flex-wrap: wrap; gap: 10px 20px; align-items: center; }
.ai-control-group { display: inline-flex; align-items: center; gap: 6px; color: var(--k-text-3); font-size: 12.5px; }
.ai-cards { flex: none; display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 10px; }
.ai-card { display: flex; flex-direction: column; gap: 4px; min-width: 0; padding: 12px 14px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface-2); }
.ai-card span { color: var(--k-text-3); font-size: 12.5px; }
.ai-card b { color: var(--k-text); font-size: 18px; font-weight: 600; font-variant-numeric: tabular-nums; }
.ai-card small { color: var(--k-text-3); font-size: 12px; }
.ai-cost-cell { display: inline-flex; align-items: baseline; justify-content: flex-end; gap: 6px; }
.ai-cost-cell small { color: var(--k-text-3); font-size: 11px; }
.ai-cost-cell[data-cost-kind='unavailable'] small { color: var(--k-warn); }
.ai-unpriced { flex: none; padding: 8px 12px; border: var(--k-bw) solid var(--k-warn); border-radius: 8px; background: var(--k-warn-bg); color: var(--k-warn); font-size: 12.5px; }
.ai-usage :deep(.k-table) { flex: 1 1 auto; min-height: 0; }
@media (max-width: 680px) {
  .ai-cards { grid-template-columns: 1fr; }
}
</style>
