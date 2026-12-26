<script setup lang="ts">
// 一次运行的卡片：结果、正在做的那一步、一句说明、能点的按钮。各行高度都固定，状态变了只在原位换内容。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { KButton, toast } from '../../packages/kite-app-ui/src'
import type { FlowAction, FlowKind } from '../../src/wire/flows'
import { lt, stamp, t } from './i18n'
import StepBar from './StepBar.vue'
import StepMark from './StepMark.vue'
import type { ReleaseSource, RunBrief } from './types'
import chevron from './icons/chevron.svg'
import { buttonsOf, hasCard, iconSrc, lasted, lookOf, noteOf, sayOf, stateOf } from './view'

const props = defineProps<{ run?: RunBrief; kind: FlowKind; source: ReleaseSource; /** 在产品页里：带「全部步骤」和「查看输出」 */ links?: boolean }>()
const emit = defineEmits<{ steps: []; output: [stepId: string]; visit: [url: string]; reopen: []; settle: [runId: string]; card: [runId: string]; /** 这一次可能变了，要重取 */ changed: [] }>()

const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => { timer = setInterval(() => { if (!document.hidden) now.value = Date.now() }, 1000) })
onBeforeUnmount(() => clearInterval(timer))

const state = computed(() => props.run && stateOf(props.run))
const took = computed(() => { const r = props.run; const x = r && lasted(r.startedAt, r.finishedAt ?? now.value); return x ? t('release.took', { time: x }) : '' })
/** 什么时候开始的、用了多久，写在一起 */
const time = computed(() => [stamp(props.run?.startedAt), took.value].filter(Boolean).join(' · '))
const note = computed(() => (props.run ? noteOf(props.run) : ''))
const looks = computed(() => { const r = props.run; return r ? r.steps.slice(0, r.stepCount).map((s) => lookOf(s.state, r)) : [] })
const busy = ref(false)
async function act(action: FlowAction) {
  if (busy.value || !props.run) return
  busy.value = true
  try { await props.source.control(props.run, action) } catch (e) { toast(sayOf(e, 'release.act.failed'), { tone: 'bad' }) } finally { busy.value = false }
  // 被挡回多半是这里看到的已经旧了：重取，由用户看过再点，不替他再发一次
  emit('changed')
}
/** 能点的，从左到右。要用户亲自看、亲自处理的排在前面；停止类总在最右。 */
const buttons = computed(() => {
  const r = props.run
  if (!r) return []
  const list: { key: string; text: string; go: () => void; act?: FlowAction }[] = []
  if (hasCard(r)) list.push({ key: 'card', text: t('release.confirm'), go: () => emit('card', r.runId) })
  if (r.needsUser) list.push({ key: 'settle', text: t('release.settle'), go: () => emit('settle', r.runId) })
  if (r.address && r.state === 'running') list.push({ key: 'visit', text: t('release.open'), go: () => emit('visit', r.address!) })
  if (r.code === 'resource_lost' && props.links) list.push({ key: 'reopen', text: lt(r.step?.next) || t('release.reopen'), go: () => emit('reopen') })
  return [...list, ...buttonsOf(r).map((a) => ({ key: a, text: t(`release.act.${a}`), go: () => void act(a), act: a }))]
})
const ends = (a?: FlowAction) => a === 'stop' || a === 'end_hold'
/** 最该点的只有一个：不是动作的那几种优先，其次继续、重试 */
const lead = computed(() => buttons.value.find((x) => !x.act)?.key ?? buttons.value.find((x) => x.act === 'resume' || x.act === 'retry')?.key)
</script>

<template>
  <section class="rc" :data-state="run?.state" :data-code="run?.code" data-testid="release-card">
    <div class="rc-top">
      <header class="rc-title">
        <template v-if="run && state">
          <b class="rc-state" :data-tone="state.tone" data-testid="release-state">{{ state.text }}</b>
          <span class="rc-version">{{ run.versionLabel }}</span>
        </template>
        <span v-else class="rc-dim">{{ t(`release.kind.${kind}`) }}</span>
      </header>
      <template v-if="run">
        <p class="rc-dim rc-time" data-testid="release-time"><span>{{ t(`release.kind.${kind}`) }}</span><span v-if="time">{{ time }}</span></p>
        <div class="rc-acts" data-testid="release-actions">
          <KButton v-for="x in buttons" :key="x.key" size="sm" :variant="x.key === lead ? 'primary' : 'default'" :class="{ 'is-end': ends(x.act) }" :data-act="x.key" :disabled="!!x.act && busy" @click="x.go()">{{ x.text }}</KButton>
        </div>
      </template>
    </div>
    <p v-if="!run" class="rc-never">{{ t(`release.never.${kind}`) }}</p>
    <template v-else>
      <StepBar class="rc-bar" :looks="looks" :names="run.steps.map((x) => lt(x.label))" :at="run.stepAt" />
      <div class="rc-now">
        <div v-if="run.step" class="rc-step"><StepMark :look="lookOf(run.step.state, run)" /><span class="rc-label">{{ lt(run.step.label) }}</span></div>
        <p class="rc-note" :title="note" data-testid="release-note">{{ note }}</p>
      </div>
      <div class="rc-see">
        <span v-if="run.stepAt" class="rc-dim rc-at">{{ t('release.position', { n: run.stepAt, total: run.stepCount }) }}</span>
        <template v-if="links">
          <button type="button" class="rc-link" data-testid="release-output" :disabled="!run.step?.attempt" @click="run.step && emit('output', run.step.stepId)">{{ t('release.output') }}<span class="k-ico" :style="iconSrc(chevron)" aria-hidden="true"></span></button>
          <button type="button" class="rc-link" data-testid="release-steps" @click="emit('steps')">{{ t('release.steps') }}<span class="k-ico" :style="iconSrc(chevron)" aria-hidden="true"></span></button>
        </template>
      </div>
    </template>
  </section>
</template>

<style scoped>
/* 上：结果和动作同一行；下半块高度固定，步骤和说明在里面上下居中，没有说明也不缺一块 */
.rc { display: grid; grid-template: 'top top' 40px 'bar bar' 22px 'now see' 66px / minmax(0, 1fr) auto; column-gap: 16px; min-width: 0; padding: 14px 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-bg); }
.rc p { margin: 0; }
.rc-top { grid-area: top; display: grid; grid-template: 'title acts' 22px 'time acts' 18px / minmax(0, 1fr) auto; column-gap: 16px; }
.rc-title { grid-area: title; display: flex; align-items: center; gap: 8px; min-width: 0; }
.rc-state { min-width: 0; overflow: hidden; font-size: 15px; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.rc-state[data-tone='ok'] { color: var(--k-ok); }
.rc-state[data-tone='warn'] { color: var(--k-warn); }
.rc-state[data-tone='bad'] { color: var(--k-bad); }
.rc-state[data-tone='info'] { color: var(--k-accent); }
.rc-version { flex: none; font-size: 15px; font-weight: 600; font-variant-numeric: tabular-nums; }
.rc-dim { color: var(--k-text-3); font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.rc-time { grid-area: time; align-self: center; display: flex; gap: 8px; min-width: 0; overflow: hidden; }
.rc-bar { grid-area: bar; margin-top: 8px; }
.rc-now { grid-area: now; display: flex; flex-direction: column; justify-content: center; min-width: 0; margin-top: 8px; }
.rc-step { display: flex; align-items: center; gap: 8px; min-width: 0; height: 22px; }
.rc-label { min-width: 0; overflow: hidden; font-size: 14px; text-overflow: ellipsis; white-space: nowrap; }
/* 和步骤名对齐，看得出说的是这一步 */
.rc-note { display: -webkit-box; padding-left: 26px; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 18px; white-space: pre-line; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.rc-never { grid-row: 2 / -1; grid-column: 1 / -1; place-self: center; color: var(--k-text-3); font-size: 13px; }
/* 看的入口：安静的文字，带一个箭头 */
.rc-see { grid-area: see; display: flex; align-items: center; justify-content: flex-end; gap: 14px; margin-top: 8px; }
.rc-link { display: inline-flex; align-items: center; gap: 2px; min-height: 28px; padding: 0; border: 0; border-radius: 6px; background: none; color: var(--k-text-2); font: inherit; font-size: 13px; white-space: nowrap; cursor: pointer; }
.rc-link:hover:not(:disabled) { color: var(--k-accent); }
.rc-link:disabled { opacity: .5; cursor: not-allowed; }
/* 动作：最该点的带底色，其余描边；停止类不描边，隔一道线，悬停才变红，文字和右边缘对齐 */
.rc-acts { grid-area: acts; align-self: center; display: flex; align-items: center; justify-content: flex-end; gap: 8px; }
.rc-acts :deep(.k-btn) { min-width: 80px; }
.rc-acts :deep(.k-btn.is-end) { position: relative; min-width: 0; margin-right: -12px; border-color: transparent; background: none; color: var(--k-text-2); }
.rc-acts :deep(.k-btn.is-end:not(:first-child)) { margin-left: 9px; }
.rc-acts :deep(.k-btn.is-end:not(:first-child))::before { content: ''; position: absolute; top: 6px; bottom: 6px; left: -9px; border-left: var(--k-bw) solid var(--k-line); }
.rc-acts :deep(.k-btn.is-end:hover:not(:disabled)) { background: var(--k-bad-bg); color: var(--k-bad); }
@media (max-width: 680px) {
  .rc { grid-template: 'title' 22px 'time' 18px 'bar' 22px 'now' 58px 'see' 28px 'acts' 32px / minmax(0, 1fr); }
  .rc-top { display: contents; }
  .rc-now, .rc-see { margin-top: 0; }
  .rc-at { margin-right: auto; }
  .rc-acts { align-self: end; }
  .rc-acts :deep(.k-btn:not(.is-end)) { flex: 1 1 0; min-width: 0; }
  .rc-acts :deep(.k-btn.is-end) { margin-left: auto; }
}
</style>
