<script setup lang="ts">
// 第二层：一个产品当前的一次（发布、验收环境各一张卡）和历史。两块各取各的，一块慢或读不到不挡另一块。
import { computed, ref, watch } from 'vue'
import { KButton, KEmpty, KFailed, KMainHead, KTable, KTabs, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import type { FlowKind } from '../../src/wire/flows'
import { stamp, t } from './i18n'
import { useBlock, usePages } from './live'
import ReleaseStartDialog from './ReleaseStartDialog.vue'
import RunCard from './RunCard.vue'
import type { PastRun, ProductNow, ReleaseSource, Slot } from './types'
import { isActive, sayOf, stateOf } from './view'

const props = defineProps<{ source: ReleaseSource; productId: string; /** 别处请这里开始一次：用途和版本 */ start?: FlowKind; version?: string }>()
const emit = defineEmits<{ back: []; open: [runId: string, stepId?: string]; visit: [url: string]; card: [runId: string]; settle: [runId: string]; write: []; /** 开始的弹框关上了 */ settled: [] }>()
const OVER = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']

const { data: now, failed, reload } = useBlock<ProductNow>(
  props.source, () => props.productId, () => props.source.now(props.productId),
  (e, x) => { const hit = x?.slots.find((s) => s.run?.runId === e.runId)?.run; return !hit || e.rev > hit.rev },
)
const which = ref<'all' | FlowKind>('all')
const kinds = computed(() => (['all', 'release', 'environment'] as const).map((key) => ({ key, label: t(key === 'all' ? 'release.all' : `release.kind.${key}`) })))
const past = usePages<PastRun>(props.source, () => `${props.productId}/${which.value}`, (after) => props.source.history(props.productId, after, which.value === 'all' ? undefined : which.value), (r) => r.runId, (e) => OVER.includes(e.state))
const { data: rows, failed: lost, loading } = past

const starting = ref<Slot>()
// 从别处带着版本过来：内容到了就打开弹框；已有一次在进行时只看那一次
watch([now, () => props.start], () => {
  const slot = props.start && now.value?.slots.find((s) => s.kind === props.start)
  if (slot && !isActive(slot.run)) starting.value ??= slot
}, { immediate: true })
function close() { starting.value = undefined; if (props.start) emit('settled') }
const columns = computed<KTableColumn[]>(() => [
  { key: 'version', label: t('release.col.version') }, { key: 'result', label: t('release.col.result'), width: '34%' },
  { key: 'took', label: t('release.col.took'), width: '15%' }, { key: 'time', label: t('release.col.time'), width: '150px' }, { key: 'by', label: t('release.col.by'), width: '18%' },
])
const minutes = (r: PastRun) => (r.startedAt && r.finishedAt ? t('release.minutes', { n: Math.max(1, Math.round((+new Date(r.finishedAt) - +new Date(r.startedAt)) / 60_000)) }) : '—')
</script>

<template>
  <KMainHead :title="now ? now.product.name || t('release.name') : ''">
    <template #actions>
      <KButton v-for="s in now?.slots ?? []" :key="s.kind" size="sm" :variant="s.kind === 'release' ? 'primary' : 'default'" :data-start="s.kind" :disabled="isActive(s.run)" :title="isActive(s.run) ? t('release.busy', { version: s.run!.versionLabel }) : undefined" @click="starting = s">{{ t(`release.start.${s.kind}`) }}</KButton>
    </template>
    <slot name="back" />
  </KMainHead>
  <KEmpty v-if="now && !now.slots.length" :title="t('release.none')" data-testid="release-none">
    <template #actions><KButton variant="primary" @click="emit('write')">{{ t('release.none.act') }}</KButton></template>
  </KEmpty>
  <template v-else>
  <div class="release-cards" data-testid="release-now">
    <KFailed v-if="failed" :message="sayOf(failed, 'release.failed')" :retry-label="t('release.reload')" @retry="reload()" />
    <div v-else-if="!now" class="release-loading" role="status">{{ t('release.loading') }}</div>
    <template v-else>
      <RunCard
        v-for="s in now.slots" :key="s.kind" :run="s.run" :kind="s.kind" :source="source" links @steps="s.run && emit('open', s.run.runId)"
        @output="s.run && emit('open', s.run.runId, $event)" @visit="emit('visit', $event)" @card="emit('card', $event)" @settle="emit('settle', $event)" @reopen="starting = s" @changed="reload()"
      />
    </template>
  </div>
  <div class="release-table is-history" data-testid="release-history">
    <div class="release-past"><h3>{{ t('release.history') }}</h3><KTabs v-if="(now?.slots.length ?? 0) > 1" :model-value="which" @update:model-value="which = $event as typeof which" :tabs="kinds" /></div>
    <KFailed v-if="lost" :message="sayOf(lost, 'release.failed')" :retry-label="t('release.reload')" @retry="past.reload()" />
    <div v-else-if="!rows" class="release-loading" role="status">{{ t('release.loading') }}</div>
    <KTable v-else :columns="columns" :rows="rows.rows" row-key="runId" :has-more="!!rows.next" :loading="loading" clickable @more="past.more()" @row-click="emit('open', $event.runId)">
      <template #cell-version="{ row }"><b class="release-cut">{{ row.versionLabel }}</b></template>
      <template #cell-result="{ row }"><KTag small :tone="stateOf(row).tone">{{ stateOf(row).text }}</KTag></template>
      <template #cell-took="{ row }">{{ minutes(row) }}</template>
      <template #cell-time="{ row }"><span class="k-dim">{{ stamp(row.finishedAt) }}</span></template>
      <template #cell-by="{ row }"><span class="release-cut">{{ row.by.kind === 'me' ? t('release.by.me') : row.by.name || '—' }}</span></template>
      <template #empty>{{ t('release.none.history') }}</template>
    </KTable>
  </div>
  </template>
  <ReleaseStartDialog v-if="starting" :key="starting.flowId" :slot-of="starting" :source="source" :initial="start === starting.kind ? version : ''" @close="close()" @done="close(); reload()" @run="starting = undefined; emit('open', $event)" />
</template>
