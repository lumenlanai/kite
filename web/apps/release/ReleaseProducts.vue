<script setup lang="ts">
// 第一层：有哪些产品，各自最近一次的结果。一页一页取。
import { KButton, KEmpty, KFailed, KMainHead, KTable, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import { computed } from 'vue'
import { stamp, t } from './i18n'
import { usePages } from './live'
import type { ProductRow, ReleaseSource } from './types'
import { sayOf, stateOf } from './view'

const props = defineProps<{ source: ReleaseSource }>()
const emit = defineEmits<{ pick: [productId: string]; write: [] }>()
const { data, failed, reload, loading, more } = usePages<ProductRow>(
  props.source, () => '', (after) => props.source.products(after), (r) => r.product.id,
  (e, rows) => { const hit = rows.find((r) => r.lastRun?.runId === e.runId)?.lastRun; return !hit || e.rev > hit.rev },
)
const columns = computed<KTableColumn[]>(() => [
  { key: 'product', label: t('release.col.product') }, { key: 'last', label: t('release.col.last'), width: '46%' }, { key: 'time', label: t('release.col.time'), width: '170px' },
])
</script>

<template>
  <KMainHead :title="t('release.name')" />
  <KFailed v-if="failed" :message="sayOf(failed, 'release.failed')" :retry-label="t('release.reload')" @retry="reload()" />
  <div v-else-if="!data" class="release-loading" role="status">{{ t('release.loading') }}</div>
  <KEmpty v-else-if="!data.rows.length" :title="t('release.none')" data-testid="release-none">
    <template #actions><KButton variant="primary" @click="emit('write')">{{ t('release.none.act') }}</KButton></template>
  </KEmpty>
  <div v-else class="release-table" data-testid="release-products">
    <KTable :columns="columns" :rows="data.rows" :row-key="(r) => r.product.id" :has-more="!!data.next" :loading="loading" clickable @more="more()" @row-click="emit('pick', $event.product.id)">
      <template #cell-product="{ row }"><b class="release-cut">{{ row.product.name }}</b></template>
      <template #cell-last="{ row }">
        <span v-if="row.lastRun" class="release-last"><KTag small :tone="stateOf(row.lastRun).tone">{{ stateOf(row.lastRun).text }}</KTag><span class="release-cut">{{ row.lastRun.versionLabel }}</span></span>
        <span v-else class="k-dim">—</span>
      </template>
      <template #cell-time="{ row }"><span class="k-dim">{{ stamp(row.lastRun?.finishedAt ?? row.lastRun?.startedAt) || '—' }}</span></template>
    </KTable>
  </div>
</template>
