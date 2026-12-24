<script setup lang="ts">
// 四段进度与下一步：高度固定，换到任何一步都不挤动下面的表格；主按钮的位置和宽度不变。
import { computed } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import alert from './icons/alert.svg'
import check from './icons/check.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { PHASES, actLabel, marksOf, stepOf, titleKey } from './steps'
import type { DeliveryAct, DeliveryVersion } from './types'

const props = defineProps<{ version: DeliveryVersion; environment: string; busy?: boolean }>()
const emit = defineEmits<{ act: [act: DeliveryAct] }>()

const step = computed(() => stepOf(props.version))
const marks = computed(() => marksOf(props.version))
const passed = computed(() => props.version.items.filter((i) => i.status === 'passed').length)
/** 每一段下面的一个事实；没有就留空行，高度不变。 */
const details = computed(() => {
  const v = props.version
  if (v.step === 'unreachable') return ['', '', '', '']
  return [
    v.criteria ? t('delivery.phase.criteria', { n: v.criteria }) : '',
    v.candidate ?? '',
    passed.value ? t('delivery.phase.accepted', { a: passed.value, b: v.items.length }) : '',
    lt(v.releasedAt),
  ]
})
const title = computed(() => t(titleKey(props.version.step), { n: props.version.n ?? 0, name: props.version.target ?? '', source: lt(props.version.source) }))
const redlines = computed(() => props.version.fixes.filter((f) => f.redline).length)
const sub = computed(() => {
  const v = props.version
  const n = v.items.length
  switch (v.step) {
    case 'startDev': case 'developing': return t('delivery.sub.criteria', { n: v.criteria })
    case 'draft': case 'mismatch': case 'environment': return t('delivery.sub.candidate', { c: v.candidate ?? '' })
    case 'confirm': case 'rejected': return t('delivery.sub.plan', { n, r: v.redlines })
    case 'verify': return `${t('delivery.sub.submitted', { a: n - (v.n ?? 0), b: n })} · ${host.value}`
    case 'review': return v.byDev ? t('delivery.sub.byDev', { n: v.byDev }) : t('delivery.sub.review', { n })
    case 'supplement': return t('delivery.sub.supplement', { n: v.n ?? 0 })
    case 'passed': return t('delivery.sub.passed', { n })
    case 'releasable': return t('delivery.sub.releasable')
    case 'blocked': return redlines.value ? t('delivery.sub.redline', { n: redlines.value }) : t('delivery.sub.candidate', { c: v.candidate ?? '' })
    case 'done': return v.noRecord ? t('delivery.sub.noRecord') : passed.value < n ? t('delivery.phase.accepted', { a: passed.value, b: n }) : t('delivery.sub.passed', { n })
    default: return ''
  }
})
const host = computed(() => { try { return new URL(props.environment).host } catch { return '' } })
const TONE = { you: 'warn', agent: 'info', done: 'ok', failed: 'bad' } as const
</script>

<template>
  <section class="lp" data-testid="delivery-progress">
    <ol class="lp-steps" data-testid="delivery-steps">
      <li v-for="(p, i) in PHASES" :key="p" class="lp-step" :data-mark="marks[i]" :aria-current="marks[i] !== 'done' && marks[i] !== 'todo' ? 'step' : undefined">
        <span class="lp-dot" aria-hidden="true">
          <i v-if="marks[i] === 'done'" class="k-ico" :style="iconSrc(check)"></i>
          <i v-else-if="marks[i] === 'warn' || marks[i] === 'bad'" class="k-ico" :style="iconSrc(alert)"></i>
        </span>
        <span class="lp-name">{{ t(`delivery.phase.${p}`) }}<span class="delivery-sr">{{ t(`delivery.mark.${marks[i]}`) }}</span></span>
        <span class="lp-detail">{{ details[i] }}</span>
      </li>
    </ol>
    <div class="lp-next" :data-who="step.who" data-testid="delivery-next">
      <KTag class="lp-who" :tone="TONE[step.who]">{{ t(`delivery.who.${step.who}`) }}</KTag>
      <div class="lp-text">
        <h3 data-testid="delivery-next-title">{{ title }}</h3>
        <p :class="{ 'is-warn': version.step === 'review' && version.byDev }" data-testid="delivery-next-sub">{{ sub }}</p>
      </div>
      <div class="lp-acts">
        <KButton v-if="step.second" class="lp-second" :disabled="busy" data-testid="delivery-second" @click="emit('act', step.second)">{{ t(actLabel(step.second)) }}</KButton>
        <KButton variant="primary" class="lp-main" :disabled="busy" data-testid="delivery-main" @click="emit('act', step.act)">{{ t(actLabel(step.act)) }}</KButton>
      </div>
    </div>
  </section>
</template>

<style scoped>
.lp { flex: none; display: flex; flex-direction: column; gap: 14px; padding: 16px 16px 12px; }
.lp-steps { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); height: 62px; margin: 0; padding: 0; list-style: none; }
.lp-step { position: relative; display: flex; flex-direction: column; align-items: center; min-width: 0; text-align: center; }
.lp-step + .lp-step::before { content: ''; position: absolute; top: 10px; right: calc(50% + 17px); width: calc(100% - 34px); height: 2px; border-radius: 1px; background: var(--k-line); }
.lp-step[data-mark='done']::before, .lp-step[data-mark='now']::before, .lp-step[data-mark='warn']::before, .lp-step[data-mark='bad']::before { background: var(--k-accent-soft); }
.lp-dot { display: grid; place-items: center; width: 22px; height: 22px; border: 2px solid var(--k-line); border-radius: 50%; background: var(--k-surface); color: var(--k-on-accent); }
.lp-dot .k-ico { width: 12px; height: 12px; }
.lp-step[data-mark='done'] .lp-dot { border-color: var(--k-accent-solid); background: var(--k-accent-solid); }
.lp-step[data-mark='now'] .lp-dot { border-color: var(--k-accent-solid); box-shadow: 0 0 0 4px var(--k-accent-bg), inset 0 0 0 4px var(--k-surface); background: var(--k-accent-solid); }
.lp-step[data-mark='warn'] .lp-dot { border-color: var(--k-warn-solid); background: var(--k-warn-solid); box-shadow: 0 0 0 4px var(--k-warn-bg); }
.lp-step[data-mark='bad'] .lp-dot { border-color: var(--k-bad-solid); background: var(--k-bad-solid); box-shadow: 0 0 0 4px var(--k-bad-bg); }
.lp-name { margin-top: 3px; color: var(--k-text); font-size: 13px; line-height: 20px; }
.lp-step[data-mark='todo'] .lp-name { color: var(--k-text-3); }
.lp-step[aria-current] .lp-name { font-weight: 600; }
.lp-detail { width: 100%; height: 17px; overflow: hidden; color: var(--k-text-3); font-size: 12px; line-height: 17px; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.lp-next { display: flex; align-items: center; gap: 14px; height: 76px; padding: 0 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-bg); }
.lp-next[data-who='you'] { border-color: var(--k-accent-soft); background: color-mix(in srgb, var(--k-accent-bg) 55%, var(--k-surface)); }
.lp-who { flex: none; justify-content: center; width: 104px; }
.lp-text { flex: 1 1 auto; min-width: 0; }
.lp-text h3 { margin: 0; overflow: hidden; font-size: 16px; font-weight: 600; line-height: 24px; text-overflow: ellipsis; white-space: nowrap; }
.lp-text p { height: 20px; margin: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.lp-text p.is-warn { color: var(--k-warn); }
.lp-acts { flex: none; display: flex; gap: 8px; }
.lp-main { width: 184px; min-height: 36px; }
.lp-main.is-primary { border-color: var(--k-accent-solid); background: var(--k-accent-solid); color: var(--k-on-accent); }
.lp-main.is-primary:hover:not(:disabled) { background: color-mix(in srgb, var(--k-accent-solid) 88%, #000); color: var(--k-on-accent); }
.lp-second { min-height: 36px; }
@media (max-width: 1080px) {
  .lp-next { display: grid; grid-template-columns: minmax(0, 1fr); align-content: space-between; justify-items: start; gap: 0; height: 150px; padding: 12px; }
  .lp-text { width: 100%; }
  .lp-acts { width: 100%; flex-direction: row-reverse; justify-content: flex-end; }
}
@media (max-width: 680px) {
  .lp { gap: 10px; padding: 14px 12px 10px; }
  .lp-next { height: 170px; }
  .lp-text { height: 66px; }
  .lp-text h3 { display: -webkit-box; font-size: 15px; line-height: 22px; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
  .lp-main, .lp-second { flex: 1 1 0; width: auto; }
}
</style>
