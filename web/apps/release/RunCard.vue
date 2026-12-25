<script setup lang="ts">
// 一次运行的卡片：结果、正在做的那一步、一句说明、能点的按钮。各行高度都固定，状态变了只在原位换内容。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { KButton, toast } from '../../packages/kite-app-ui/src'
import type { FlowAction, FlowKind, FlowStepView } from '../../src/wire/flows'
import { lt, stamp, t } from './i18n'
import StepBar from './StepBar.vue'
import StepMark from './StepMark.vue'
import type { ReleaseSource, RunBrief } from './types'
import { buttonsOf, hasCard, lasted, lookOf, noteOf, stateOf } from './view'

const props = defineProps<{ run?: RunBrief; kind: FlowKind; source: ReleaseSource; /** 在产品页里：带「全部步骤」和「查看输出」 */ links?: boolean; /** 已经取过的全部步骤 */ steps?: FlowStepView[] }>()
const emit = defineEmits<{ steps: []; output: [stepId: string]; visit: [url: string]; reopen: []; card: [runId: string] }>()

const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => { timer = setInterval(() => { if (!document.hidden) now.value = Date.now() }, 1000) })
onBeforeUnmount(() => clearInterval(timer))

const state = computed(() => props.run && stateOf(props.run))
const took = computed(() => { const r = props.run; const x = r && lasted(r.startedAt, r.finishedAt ?? now.value); return x ? t('release.took', { time: x }) : '' })
const note = computed(() => (props.run ? noteOf(props.run) : ''))
const buttons = computed(() => (props.run ? buttonsOf(props.run) : []))
// 摘要里只有正在做的一步：前面的都做完了，后面的还没开始。名称等看进度条时才取。
const got = ref<{ runId: string; rev: number; steps: FlowStepView[] }>()
const known = computed(() => props.steps ?? (got.value?.runId === props.run?.runId ? got.value?.steps : undefined))
const looks = computed(() => {
  const r = props.run
  if (!r) return []
  const steps = props.steps ?? (got.value?.rev === r.rev ? known.value : undefined)
  return Array.from({ length: r.stepCount }, (_, i) => lookOf(steps?.[i]?.state ?? (i < r.stepAt - 1 ? 'done' : i === r.stepAt - 1 ? r.step?.state ?? 'pending' : 'pending'), r))
})
let asking = false
async function names() {
  const r = props.run
  if (!r || asking || props.steps || (known.value && got.value?.rev === r.rev)) return
  asking = true
  try { const { runId, rev, steps } = await props.source.run(r.runId); got.value = { runId, rev, steps } } catch { /* 先显示第几步，再看时重取 */ } finally { asking = false }
}
// 在收尾里：摘要说不出前面各步做到哪，进度条要的结果得取一次
watch(() => props.run && !props.run.stepAt && props.run.rev, (at) => { if (at) void names() }, { immediate: true })
const busy = ref(false)
async function act(action: FlowAction) {
  if (busy.value || !props.run) return
  busy.value = true
  try { await props.source.control(props.run, action) } catch { toast(t('release.act.failed'), { tone: 'bad' }) } finally { busy.value = false }
}
</script>

<template>
  <section class="rc" :data-state="run?.state" :data-code="run?.code" data-testid="release-card">
    <header class="rc-head">
      <span class="rc-kind">{{ t(`release.kind.${kind}`) }}</span>
      <template v-if="run && state">
        <b class="rc-state" :data-tone="state.tone" data-testid="release-state">{{ state.text }}</b>
        <span class="rc-version">{{ run.versionLabel }}</span>
        <span class="rc-took">{{ took }}</span>
      </template>
    </header>
    <StepBar v-if="run" class="rc-bar" :looks="looks" :names="known?.map((x) => lt(x.label))" :at="run.stepAt" @ask="names()" />
    <div class="rc-step">
      <template v-if="run?.step">
        <StepMark :look="lookOf(run.step.state, run)" />
        <span class="rc-label">{{ lt(run.step.label) }}</span>
        <span v-if="run.stepAt" class="rc-at">{{ t('release.position', { n: run.stepAt, total: run.stepCount }) }}</span>
      </template>
      <span v-else-if="!run" class="k-dim">{{ t(`release.never.${kind}`) }}</span>
    </div>
    <p class="rc-note" :title="note" data-testid="release-note">{{ note }}</p>
    <span v-if="run?.startedAt && !note" class="rc-note rc-since">{{ t('release.since', { time: stamp(run.startedAt) }) }}</span>
    <span v-if="run && links" class="rc-links">
      <KButton size="sm" data-testid="release-steps" @click="emit('steps')">{{ t('release.steps') }}</KButton>
      <KButton size="sm" data-testid="release-output" :disabled="!run.step?.attempt" @click="run.step && emit('output', run.step.stepId)">{{ t('release.output') }}</KButton>
    </span>
    <span v-if="run" class="rc-acts" :class="{ 'is-three': buttons.length + Number(hasCard(run)) > 2 }" data-testid="release-actions">
      <KButton v-if="hasCard(run)" size="sm" variant="primary" data-testid="release-card-open" @click="emit('card', run.runId)">{{ t('release.confirm') }}</KButton>
      <KButton v-if="run.address && run.state === 'running'" size="sm" variant="primary" @click="emit('visit', run.address)">{{ t('release.open') }}</KButton>
      <KButton v-if="run.code === 'resource_lost' && links" size="sm" @click="emit('reopen')">{{ t('release.reopen') }}</KButton>
      <KButton v-for="a in buttons" :key="a" size="sm" :data-act="a" :disabled="busy" @click="act(a)">{{ t(`release.act.${a}`) }}</KButton>
    </span>
  </section>
</template>

<style scoped>
.rc { display: grid; grid-template: 'head head' 24px 'bar bar' 14px 'step links' 28px 'note acts' 40px / minmax(0, 1fr) auto; gap: 10px 16px; min-width: 0; padding: 14px 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-bg); }
.rc-head, .rc-step { display: flex; align-items: center; gap: 8px; min-width: 0; }
.rc-head { grid-area: head; }
.rc-bar { grid-area: bar; }
.rc-step { grid-area: step; }
.rc-kind { flex: none; color: var(--k-text-3); font-size: 12px; }
.rc-state { min-width: 0; overflow: hidden; font-size: 15px; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.rc-state[data-tone='ok'] { color: var(--k-ok); }
.rc-state[data-tone='warn'] { color: var(--k-warn); }
.rc-state[data-tone='bad'] { color: var(--k-bad); }
.rc-state[data-tone='info'] { color: var(--k-accent); }
.rc-version { flex: none; font-size: 15px; font-weight: 600; font-variant-numeric: tabular-nums; }
.rc-took, .rc-at { flex: none; color: var(--k-text-3); font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.rc-took { margin-left: auto; }
.rc-label { min-width: 0; overflow: hidden; font-size: 14px; text-overflow: ellipsis; white-space: nowrap; }
.rc-note { grid-area: note; align-self: end; display: -webkit-box; margin: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; white-space: pre-line; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.rc-since { color: var(--k-text-3); font-size: 12px; }
.rc-links, .rc-acts { display: flex; gap: 8px; justify-self: end; }
.rc-links { grid-area: links; }
.rc-acts { grid-area: acts; align-self: end; }
.rc-links :deep(.k-btn), .rc-acts :deep(.k-btn) { min-width: 84px; }
@media (max-width: 680px) {
  .rc { grid-template: 'head' 24px 'bar' 14px 'step' 24px 'note' 40px 'links' 28px 'acts' 28px / minmax(0, 1fr); gap: 8px; }
  .rc:not(:has(.rc-links)) { grid-template: 'head' 24px 'bar' 14px 'step' 24px 'note' 40px 'acts' 28px / minmax(0, 1fr); }
  .rc-took { display: none; }
  .rc-at { margin-left: auto; }
  .rc-note { align-self: start; }
  .rc-links, .rc-acts { display: grid; grid-template-columns: 1fr 1fr; justify-self: stretch; }
  .rc-acts.is-three { grid-template-columns: repeat(3, 1fr); }
  .rc-acts :deep(.k-btn:only-child) { grid-column: 2; }
  .rc-acts :deep(.k-btn[data-act='console_checked']:only-child) { grid-column: 1 / -1; }
  .rc-links :deep(.k-btn), .rc-acts :deep(.k-btn) { min-width: 0; padding-inline: 6px; }
}
</style>
