<script setup lang="ts">
// 一次运行的卡片：结果、正在做的那一步、一句说明、能点的按钮。四行高度都固定，状态变了只在原位换内容。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { KButton, toast } from '../../packages/kite-app-ui/src'
import type { FlowAction, FlowKind } from '../../src/wire/flows'
import { lt, t } from './i18n'
import StepMark from './StepMark.vue'
import type { ReleaseSource, RunBrief } from './types'
import { buttonsOf, lasted, noteOf, stateOf } from './view'

const props = defineProps<{ run?: RunBrief; kind: FlowKind; source: ReleaseSource; /** 在产品页里：带「全部步骤」和「查看输出」 */ links?: boolean }>()
const emit = defineEmits<{ steps: []; output: [stepId: string]; visit: [url: string]; reopen: [] }>()

const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => { timer = setInterval(() => { if (!document.hidden) now.value = Date.now() }, 1000) })
onBeforeUnmount(() => clearInterval(timer))

const state = computed(() => props.run && stateOf(props.run))
const took = computed(() => { const r = props.run; const x = r && lasted(r.startedAt, r.finishedAt ?? now.value); return x ? t('release.took', { time: x }) : '' })
const note = computed(() => (props.run ? noteOf(props.run) : ''))
const buttons = computed(() => (props.run ? buttonsOf(props.run) : []))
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
    <div class="rc-step">
      <template v-if="run?.step">
        <StepMark :state="run.step.state" />
        <span class="rc-label">{{ lt(run.step.label) }}</span>
        <span class="rc-at">{{ t('release.position', { n: run.stepAt, total: run.stepCount }) }}</span>
      </template>
      <span v-else-if="!run" class="k-dim">{{ t(`release.never.${kind}`) }}</span>
    </div>
    <p class="rc-note" :title="note" data-testid="release-note">{{ note }}</p>
    <footer class="rc-foot">
      <span v-if="run && links" class="rc-links">
        <KButton size="sm" data-testid="release-steps" @click="emit('steps')">{{ t('release.steps') }}</KButton>
        <KButton size="sm" data-testid="release-output" :disabled="!run.step?.attempt" @click="run.step && emit('output', run.step.stepId)">{{ t('release.output') }}</KButton>
      </span>
      <span v-if="run" class="rc-acts" data-testid="release-actions">
        <KButton v-if="run.address && run.state === 'running'" size="sm" variant="primary" @click="emit('visit', run.address)">{{ t('release.open') }}</KButton>
        <KButton v-if="run.code === 'resource_lost' && links" size="sm" @click="emit('reopen')">{{ t('release.reopen') }}</KButton>
        <KButton v-for="a in buttons" :key="a" size="sm" :data-act="a" :disabled="busy" @click="act(a)">{{ t(`release.act.${a}`) }}</KButton>
      </span>
    </footer>
  </section>
</template>

<style scoped>
.rc { display: grid; grid-template-rows: 24px 24px 40px 28px; gap: 8px; min-width: 0; padding: 14px 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-bg); }
.rc-head, .rc-step, .rc-foot { display: flex; align-items: center; gap: 8px; min-width: 0; }
.rc-kind { flex: none; color: var(--k-text-3); font-size: 12px; }
.rc-state { min-width: 0; overflow: hidden; font-size: 15px; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.rc-state[data-tone='ok'] { color: var(--k-ok); }
.rc-state[data-tone='warn'] { color: var(--k-warn); }
.rc-state[data-tone='bad'] { color: var(--k-bad); }
.rc-state[data-tone='info'] { color: var(--k-accent); }
.rc-version { flex: none; font-size: 15px; font-weight: 600; font-variant-numeric: tabular-nums; }
.rc-took, .rc-at { flex: none; margin-left: auto; color: var(--k-text-3); font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.rc-label { min-width: 0; overflow: hidden; font-size: 14px; text-overflow: ellipsis; white-space: nowrap; }
.rc-note { display: -webkit-box; margin: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; white-space: pre-line; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.rc-links, .rc-acts { display: flex; gap: 8px; }
.rc-acts { margin-left: auto; }
.rc-acts :deep(.k-btn) { min-width: 84px; }
@media (max-width: 680px) {
  .rc { grid-template-rows: 24px 24px 60px 64px; }
  .rc-took { display: none; }
  .rc-note { -webkit-line-clamp: 3; }
  .rc-foot { flex-direction: column; align-items: stretch; justify-content: flex-end; }
  .rc-links, .rc-acts { height: 28px; margin: 0; }
  .rc-acts { justify-content: flex-end; }
}
</style>
