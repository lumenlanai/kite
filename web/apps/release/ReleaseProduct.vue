<script setup lang="ts">
// 第二层：一个产品当前的一次（发布、验收环境各一张卡）和历史。两块各取各的，一块慢或读不到不挡另一块。
import { computed, ref } from 'vue'
import { KButton, KFailed, KMainHead, KTable, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import { stamp, t } from './i18n'
import { useBlock, usePages } from './live'
import ReleaseStartDialog from './ReleaseStartDialog.vue'
import RunCard from './RunCard.vue'
import type { PastRun, ProductNow, ReleaseSource, Slot } from './types'
import { stateOf } from './view'

const props = defineProps<{ source: ReleaseSource; productId: string }>()
const emit = defineEmits<{ back: []; open: [runId: string, stepId?: string]; visit: [url: string] }>()
const OVER = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']

const { data: now, failed, reload } = useBlock<ProductNow>(
  props.source, () => props.productId, () => props.source.now(props.productId),
  (e, x) => { const hit = x?.slots.find((s) => s.run?.runId === e.runId)?.run; return !hit || e.rev > hit.rev },
)
const past = usePages<PastRun>(props.source, () => props.productId, (after) => props.source.history(props.productId, after), (r) => r.runId, (e) => OVER.includes(e.state))
const { data: rows, failed: lost, loading } = past

const starting = ref<Slot>()
const columns = computed<KTableColumn[]>(() => [
  { key: 'version', label: t('release.col.version') }, { key: 'result', label: t('release.col.result'), width: '34%' },
  { key: 'took', label: t('release.col.took'), width: '15%' }, { key: 'time', label: t('release.col.time'), width: '150px' }, { key: 'by', label: t('release.col.by'), width: '18%' },
])
const minutes = (r: PastRun) => (r.startedAt && r.finishedAt ? t('release.minutes', { n: Math.max(1, Math.round((+new Date(r.finishedAt) - +new Date(r.startedAt)) / 60_000)) }) : '—')
</script>

<template>
  <KMainHead :title="now?.product.name ?? ''">
    <template #actions>
      <KButton v-for="s in now?.slots ?? []" :key="s.kind" size="sm" :variant="s.kind === 'release' ? 'primary' : 'default'" :data-start="s.kind" @click="starting = s">{{ t(`release.start.${s.kind}`) }}</KButton>
    </template>
    <slot name="back" />
  </KMainHead>
  <div class="release-cards" data-testid="release-now">
    <KFailed v-if="failed" :message="t('release.failed')" :retry-label="t('release.reload')" @retry="reload()" />
    <div v-else-if="!now" class="release-loading" role="status">{{ t('release.loading') }}</div>
    <template v-else>
      <RunCard
        v-for="s in now.slots" :key="s.kind" :run="s.run" :kind="s.kind" :source="source" links @steps="s.run && emit('open', s.run.runId)"
        @output="s.run && emit('open', s.run.runId, $event)" @visit="emit('visit', $event)" @reopen="starting = s"
      />
    </template>
  </div>
  <div class="release-table is-history" data-testid="release-history">
    <KFailed v-if="lost" :message="t('release.failed')" :retry-label="t('release.reload')" @retry="past.reload()" />
    <div v-else-if="!rows" class="release-loading" role="status">{{ t('release.loading') }}</div>
    <KTable v-else :columns="columns" :rows="rows.rows" row-key="runId" :has-more="!!rows.next" :loading="loading" clickable @more="past.more()" @row-click="emit('open', $event.runId)">
      <template #cell-version="{ row }"><b class="release-cut">{{ row.versionLabel }}</b></template>
      <template #cell-result="{ row }"><KTag small :tone="stateOf(row).tone">{{ stateOf(row).text }}</KTag></template>
      <template #cell-took="{ row }">{{ minutes(row) }}</template>
      <template #cell-time="{ row }"><span class="k-dim">{{ stamp(row.finishedAt) }}</span></template>
      <template #cell-by="{ row }"><span class="release-cut">{{ row.by ? (row.by.mine ? t('release.by.me') : row.by.name) : '—' }}</span></template>
      <template #empty>{{ t('release.none.history') }}</template>
    </KTable>
  </div>
  <ReleaseStartDialog v-if="starting" :key="starting.flowId" :slot-of="starting" :source="source" @close="starting = undefined" @done="starting = undefined; reload()" @run="starting = undefined; emit('open', $event)" />
</template>
