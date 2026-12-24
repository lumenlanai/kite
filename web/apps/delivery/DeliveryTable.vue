<script setup lang="ts">
// 验收条目 / 修复 / 历史：一页 20 行，只在表格体内滚动；换页签、换筛选时表格外框不动。
import { computed, ref, watch } from 'vue'
import { KSelect, KTable, KTabs, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import type { ItemStatus, DeliveryFix, DeliveryRound, DeliveryVersion } from './types'

const props = defineProps<{ version: DeliveryVersion }>()
type Tab = 'items' | 'fixes' | 'history'
const PAGE = 20
const tab = ref<Tab>('items')
const page = ref(0)
const status = ref('')

const offline = computed(() => props.version.step === 'unreachable')
const tabs = computed(() => [
  { key: 'items', label: t('delivery.tab.items'), count: offline.value ? '–' : props.version.items.length },
  { key: 'fixes', label: t('delivery.tab.fixes'), count: offline.value ? '–' : props.version.fixes.length },
  { key: 'history', label: t('delivery.tab.history'), count: offline.value ? '–' : props.version.history.length },
])
const STATUSES: ItemStatus[] = ['failed', 'unknown', 'missing', 'submitted', 'passed', 'todo']
const statusOptions = computed(() => [{ value: '', label: t('delivery.filter.all') }, ...STATUSES.map((s) => ({ value: s, label: t(`delivery.item.${s}`) }))])
const all = computed(() => {
  if (offline.value) return []
  if (tab.value === 'fixes') return props.version.fixes
  if (tab.value === 'history') return props.version.history
  return status.value ? props.version.items.filter((i) => i.status === status.value) : props.version.items
})
const pages = computed(() => Math.max(1, Math.ceil(all.value.length / PAGE)))
const rows = computed(() => all.value.slice(page.value * PAGE, (page.value + 1) * PAGE))
watch([tab, status, () => props.version], () => { page.value = 0 })

const columns = computed<KTableColumn[]>(() => {
  if (tab.value === 'fixes') return [{ key: 'title', label: t('delivery.col.item') }, { key: 'done', label: t('delivery.col.done') }, { key: 'fix', label: t('delivery.col.status'), width: '112px' }]
  if (tab.value === 'history') {
    return [
      { key: 'at', label: t('delivery.col.time') }, { key: 'version', label: t('delivery.col.version') }, { key: 'candidate', label: t('delivery.col.candidate') },
      { key: 'passed', label: t('delivery.col.passed') }, { key: 'result', label: t('delivery.col.result'), width: '112px' },
    ]
  }
  return [
    { key: 'title', label: t('delivery.col.item') }, { key: 'by', label: t('delivery.col.by'), width: '120px' },
    { key: 'materials', label: t('delivery.col.materials'), width: '76px', align: 'right' }, { key: 'status', label: t('delivery.col.status'), width: '128px' },
  ]
})
const ITEM_TONE: Record<ItemStatus, 'ok' | 'warn' | 'bad' | 'info' | 'neutral'> = { todo: 'neutral', missing: 'neutral', submitted: 'info', passed: 'ok', failed: 'bad', unknown: 'warn' }
const FIX_TONE: Record<DeliveryFix['status'], 'ok' | 'warn' | 'info'> = { unrecorded: 'warn', recorded: 'info', fixed: 'ok' }
const ROUND_TONE: Record<DeliveryRound['result'], 'ok' | 'warn' | 'bad' | 'info'> = { passed: 'ok', failed: 'bad', unknown: 'warn', open: 'info', released: 'ok' }
const none = computed(() => {
  if (offline.value) return t('delivery.none.unreachable')
  if (tab.value === 'items') return t(status.value ? 'delivery.none.match' : 'delivery.none.items')
  return t(tab.value === 'fixes' ? 'delivery.none.fixes' : 'delivery.none.history')
})
</script>

<template>
  <section class="lt" :data-tab="tab" data-testid="delivery-table">
    <KTabs :tabs="tabs" :model-value="tab" @update:model-value="tab = $event as Tab">
      <template #extra>
        <KSelect v-model="status" :options="statusOptions" :label="t('delivery.col.status')" :disabled="tab !== 'items' || !version.items.length || offline" data-testid="delivery-filter" />
      </template>
    </KTabs>
    <KTable :key="`${tab}/${page}`" :columns="columns" :rows="rows">
      <template #cell-title="{ row }">
        <span class="lt-title"><span class="lt-cut" :title="lt(row.title)">{{ lt(row.title) }}</span><KTag v-if="row.redline" small tone="bad">{{ t('delivery.redline') }}</KTag></span>
      </template>
      <template #cell-by="{ row }"><span :class="row.by === 'dev' ? 'lt-dev' : 'k-dim'">{{ row.by ? t(`delivery.by.${row.by as 'accept' | 'dev'}`) : '—' }}</span></template>
      <template #cell-materials="{ row }"><span class="lt-num" :class="{ 'k-dim': !row.materials }">{{ row.materials || '—' }}</span></template>
      <template #cell-status="{ row }"><KTag small :tone="ITEM_TONE[row.status as ItemStatus]">{{ t(`delivery.item.${row.status as ItemStatus}`) }}</KTag></template>
      <template #cell-done="{ row }"><span class="lt-cut k-dim" :title="lt(row.done)">{{ lt(row.done) }}</span></template>
      <template #cell-fix="{ row }"><KTag small :tone="FIX_TONE[row.status as DeliveryFix['status']]">{{ t(`delivery.fix.${row.status as DeliveryFix['status']}`) }}</KTag></template>
      <template #cell-at="{ row }"><span class="lt-cut k-dim">{{ lt(row.at) }}</span></template>
      <template #cell-passed="{ row }"><span class="lt-num">{{ row.total ? `${row.passed}/${row.total}` : '—' }}</span></template>
      <template #cell-result="{ row }"><KTag small :tone="ROUND_TONE[row.result as DeliveryRound['result']]">{{ t(`delivery.result.${row.result as DeliveryRound['result']}`) }}</KTag></template>
      <template #empty><div data-testid="delivery-none">{{ none }}</div></template>
      <template #foot>
        <span class="lt-total">{{ t('delivery.page.total', { n: all.length }) }}</span>
        <button type="button" class="lt-page" :disabled="page === 0" data-testid="delivery-prev" @click="page--">{{ t('delivery.page.prev') }}</button>
        <span class="lt-at">{{ page + 1 }} / {{ pages }}</span>
        <button type="button" class="lt-page" :disabled="page + 1 >= pages" data-testid="delivery-next-page" @click="page++">{{ t('delivery.page.next') }}</button>
      </template>
    </KTable>
  </section>
</template>

<style scoped>
.lt { flex: 1 1 auto; display: flex; flex-direction: column; gap: 10px; min-height: 0; padding: 0 16px 16px; }
.lt :deep(.k-tabs) { flex: none; height: 38px; }
.lt :deep(.k-tab) { white-space: nowrap; }
.lt :deep(.k-tab small) { display: inline-block; min-width: 2.4ch; margin-left: 5px; text-align: left; font-variant-numeric: tabular-nums; }
.lt :deep(.k-select select:disabled) { opacity: .5; cursor: not-allowed; }
.lt :deep(table) { table-layout: fixed; }
.lt :deep(td) { height: 40px; }
.lt :deep(.k-table-foot) { flex: none; height: 38px; padding-block: 0; }
.lt :deep(.k-table-empty) { flex: 1 1 auto; align-content: center; }
.lt-title { display: flex; align-items: center; gap: 8px; min-width: 0; }
.lt-cut { display: block; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.lt-num { font-variant-numeric: tabular-nums; }
.lt-dev { color: var(--k-warn); }
.lt-total { min-width: 72px; font-variant-numeric: tabular-nums; }
.lt-at { min-width: 44px; text-align: center; font-variant-numeric: tabular-nums; }
.lt-page { min-height: 28px; padding: 0 8px; border: 0; border-radius: 6px; background: none; color: var(--k-accent); font-size: 12px; cursor: pointer; }
.lt-page:hover:not(:disabled) { background: var(--k-surface-2); }
.lt-page:disabled { color: var(--k-text-3); opacity: .6; cursor: not-allowed; }
@media (max-width: 680px) {
  .lt { padding: 0 12px 12px; }
  .lt :deep(.k-tab) { padding-inline: 6px; font-size: 13px; }
  .lt :deep(.k-select select) { width: 92px; }
  .lt :deep(td), .lt :deep(th) { padding-inline: 8px; }
  .lt :deep(td) { height: 56px; }
  .lt-title .lt-cut { display: -webkit-box; line-height: 19px; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
  /* 窄屏留下条目与状态；提交者、材料数让位 */
  .lt[data-tab='items'] :deep(:is(th, td):is(:nth-child(2), :nth-child(3))) { display: none; }
  .lt[data-tab='items'] :deep(th:nth-child(4)) { width: 104px !important; }
  .lt[data-tab='fixes'] :deep(:is(th, td):nth-child(2)) { display: none; }
  .lt[data-tab='history'] :deep(:is(th, td):nth-child(3)) { display: none; }
  .lt[data-tab='history'] :deep(th:nth-child(5)) { width: 88px !important; }
}
</style>
