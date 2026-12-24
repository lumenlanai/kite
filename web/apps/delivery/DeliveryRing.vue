<script setup lang="ts">
// 四段首尾相接成一个环，从右上顺时针走到左上。当前那一段整段着一层浅色；刚走到、还没有进度时，起点上有一个圆点。
// 有人在干活时，有一点光沿着当前那一段走。
import { iconSrc } from './icon'
import { t } from './i18n'
import { STAGE, type Mood } from './home'
import type { Stage } from './work'
defineProps<{ stages: Stage[]; mood: Mood; phase: number; busy: boolean; /** 环心已经写着这一段的数字 */ told: boolean; loading?: boolean }>()
const emit = defineEmits<{ enter: [s: Stage['key']] }>()
</script>
<template>
  <div class="dr" :data-tone="mood" data-testid="home-chart">
    <i v-for="(s, i) in stages" :key="s.key" class="dr-arc" :class="{ 'is-now': i === phase && !loading }" :data-mark="s.mark" :style="{ '--from': `${i * 90 + 3}deg`, '--arc': `${s.fill * 84}deg` }" aria-hidden="true"></i>
    <i v-if="!loading && !stages[phase].fill" class="dr-here" :style="{ '--a': `${phase * 90 + 6}deg` }" data-testid="home-here" aria-hidden="true"></i>
    <i v-if="busy" class="dr-run" :style="{ '--a': `${phase * 90 + 5}deg`, '--b': `${phase * 90 + 85}deg` }" aria-hidden="true"></i>
    <button v-for="(s, i) in stages" :key="s.key" type="button" class="dr-stage" :class="{ 'is-now': i === phase && !loading }" :data-at="i" :data-mark="s.mark" @click="emit('enter', s.key)"><i class="k-ico" :style="iconSrc(STAGE[s.key])" aria-hidden="true"></i><b>{{ t(`delivery.phase.${s.key}`) }}</b><i v-if="loading" class="delivery-bone" aria-hidden="true"></i><small v-else>{{ told && i === phase && s.mark === 'now' ? '' : s.text }}</small></button>
    <div class="dr-in"><slot></slot></div>
  </div>
</template>
<style scoped>
@property --arc { syntax: '<angle>'; inherits: false; initial-value: 0deg; }
.dr { --size: clamp(220px, 36vh, 328px); --w: 18px; position: relative; width: var(--size); height: var(--size); margin: 0 100px; --tone: var(--k-accent-solid); }
.dr[data-tone='mine'] { --tone: var(--k-warn-solid); }
.dr[data-tone='stuck'] { --tone: var(--k-bad-solid); }
.dr[data-tone='done'] { --tone: var(--k-ok-solid); }
.dr[data-tone='lost'] { --tone: var(--k-text-3); }
.dr-arc { position: absolute; inset: 0; border-radius: 50%; background: conic-gradient(from var(--from), var(--ink) 0 var(--arc), var(--track, var(--k-surface-2)) 0 84deg, transparent 0); --ink: var(--k-accent-soft); -webkit-mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); transition: --arc .9s cubic-bezier(.3, .7, .2, 1); }
.dr-arc.is-now { --track: color-mix(in srgb, var(--tone) 24%, var(--k-surface)); }
.dr-arc.is-now, .dr[data-tone='done'] .dr-arc { --ink: var(--tone); }
.dr-here { position: absolute; inset: 0; transform: rotate(var(--a)); }
.dr-here::before { content: ''; position: absolute; top: calc(var(--w) / 2 - 12px); left: calc(50% - 12px); width: 24px; height: 24px; border: 6px solid var(--tone); border-radius: 50%; background: var(--k-surface); }
.dr-stage:focus-visible { outline: 2px solid var(--k-ring); }
.dr-run { position: absolute; inset: 0; transform: rotate(var(--a)); animation: dr-run 3.6s cubic-bezier(.45, 0, .55, 1) infinite; }
.dr-run::before { content: ''; position: absolute; top: calc(var(--w) / 2 - 5px); left: calc(50% - 5px); width: 10px; height: 10px; border-radius: 50%; background: #fff; box-shadow: 0 0 0 3px color-mix(in srgb, var(--tone) 45%, transparent), 0 0 12px 3px var(--tone); }
@keyframes dr-run { 0% { transform: rotate(var(--a)); opacity: 0; } 14%, 80% { opacity: 1; } 100% { transform: rotate(var(--b)); opacity: 0; } }
.dr-stage { position: absolute; display: flex; flex-direction: column; align-items: center; gap: 3px; width: 116px; height: 90px; padding: 0; border: 0; border-radius: 10px; background: none; color: var(--k-text-3); cursor: pointer; }
.dr-stage:hover { color: var(--k-text); }
.dr-stage .k-ico { width: 22px; height: 22px; }
.dr-stage b { font-size: 13.5px; font-weight: 500; line-height: 19px; }
.dr-stage small { font-size: 12px; line-height: 16px; font-variant-numeric: tabular-nums; text-wrap: balance; }
.dr-stage.is-now { color: var(--k-text); }
.dr-stage.is-now b { font-weight: 650; }
.dr-stage[data-mark='wait'] small { color: var(--k-warn); }
.dr-stage[data-mark='stuck'] small { color: var(--k-bad); }
.dr-stage[data-at='0'], .dr-stage[data-at='1'] { left: calc(85.4% + 8px); }
.dr-stage[data-at='2'], .dr-stage[data-at='3'] { right: calc(85.4% + 8px); }
.dr-stage[data-at='0'], .dr-stage[data-at='3'] { top: calc(14.6% - 48px); }
.dr-stage[data-at='1'], .dr-stage[data-at='2'] { bottom: calc(14.6% - 56px); }
.dr-in { position: absolute; inset: calc(var(--w) * 2.2); display: flex; flex-direction: column; align-items: center; justify-content: center; }
@media (max-height: 800px) { .dr { --size: clamp(200px, 33vh, 328px); } }
@media (max-width: 680px) { .dr { --size: clamp(180px, 27vh, 228px); --w: 15px; margin: 0 40px; } .dr-stage { width: 98px; } .dr-stage small { font-size: 11.5px; line-height: 15px; } }
</style>
