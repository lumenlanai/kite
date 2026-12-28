<script setup lang="ts">
// 第三层：某一次的步骤与状态。输出和步骤内容都在弹框里，点了才取。
import { computed, ref } from 'vue'
import { KButton, KFailed, KMainHead, KTable, type KTableColumn } from '../../packages/kite-app-ui/src'
import type { FlowStepView } from '../../src/wire/flows'
import { lt, t } from './i18n'
import { useBlock } from './live'
import type { Output } from './output'
import ReleaseContentDialog from './ReleaseContentDialog.vue'
import ReleaseOutputDialog from './ReleaseOutputDialog.vue'
import RunCard from './RunCard.vue'
import StepMark from './StepMark.vue'
import type { ReleaseSource, RunBrief } from './types'
import { lasted, lookOf, sayOf } from './view'

const props = defineProps<{ source: ReleaseSource; output: Output; runId: string; stepId?: string }>()
const emit = defineEmits<{ step: [stepId?: string]; visit: [url: string]; card: [runId: string]; settle: [runId: string]; grant: [runId: string] }>()
const { data: run, failed, reload } = useBlock<RunBrief>(props.source, () => props.runId, () => props.source.run(props.runId), (e, x) => e.runId === props.runId && (!x || e.rev > x.rev))
const content = ref(false)
const columns = computed<KTableColumn[]>(() => [
  { key: 'step', label: t('release.col.step') }, { key: 'state', label: t('release.col.result'), width: '24%' }, { key: 'took', label: t('release.col.took'), width: '90px' }, { key: 'output', label: '', width: '124px', align: 'right' },
])
const title = computed(() => (run.value ? `${run.value.product.name} ${run.value.versionLabel}` : ''))
const shown = computed(() => run.value?.steps.find((s) => s.stepId === props.stepId))
const pick = (s: FlowStepView) => { if (s.attempt) emit('step', s.stepId) }
</script>

<template>
  <KMainHead :title="title">
    <template #actions><KButton v-if="run?.state === 'succeeded'" size="sm" data-testid="release-grant" @click="emit('grant', run.runId)">{{ t(`release.grant.${run.kind}`) }}</KButton><KButton v-if="run" size="sm" data-testid="release-content" @click="content = true">{{ t('release.content') }}</KButton></template>
    <slot name="back" />
  </KMainHead>
  <KFailed v-if="failed" :message="sayOf(failed, 'release.failed')" :retry-label="t('release.reload')" @retry="reload()" />
  <div v-else-if="!run" class="release-loading" role="status">{{ t('release.loading') }}</div>
  <template v-else>
    <div class="release-cards"><RunCard :run="run" :kind="run.kind" :source="source" @visit="emit('visit', $event)" @card="emit('card', $event)" @settle="emit('settle', $event)" @changed="reload()" /></div>
    <div class="release-table is-steps" data-testid="release-steplist">
      <KTable :columns="columns" :rows="run.steps" row-key="stepId">
        <template #cell-step="{ row }"><span class="release-last"><StepMark :look="lookOf(row.state, run)" /><span class="release-cut">{{ lt(row.label) }}</span></span></template>
        <template #cell-state="{ row }"><span class="release-cut">{{ t(`release.step.${lookOf((row as FlowStepView).state, run)}`) }}</span></template>
        <template #cell-took="{ row }"><span class="k-dim">{{ lasted(row.startedAt, row.finishedAt) }}</span></template>
        <template #cell-output="{ row }"><KButton size="sm" :disabled="!row.attempt" :data-output="row.stepId" @click="pick(row)">{{ t('release.output') }}</KButton></template>
      </KTable>
    </div>
  </template>
  <ReleaseOutputDialog v-if="shown" :key="`${runId}/${shown.stepId}`" :title="lt(shown.label)" :run-id="runId" :step-id="shown.stepId" :source="source" :output="output" :step="shown" @close="emit('step')" />
  <ReleaseContentDialog v-if="content" :run-id="runId" :source="source" @close="content = false" />
</template>
