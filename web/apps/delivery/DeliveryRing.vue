<script setup lang="ts">
// 方案一的图：四段首尾相接成一个环，从右上顺时针走到左上。有人在干活时，当前那一段有一点光沿着它走。
import { iconSrc } from './icon'
import { t } from './i18n'
import { STAGE, type Mood } from './home'
import type { Stage } from './work'
defineProps<{ stages: Stage[]; mood: Mood; phase: number; busy: boolean }>()
</script>
<template>
  <div class="dr" :data-tone="mood" data-testid="home-chart">
    <i v-for="(s, i) in stages" :key="s.key" class="dr-arc" :class="{ 'is-now': i === phase }" :data-mark="s.mark" :style="{ '--from': `${i * 90 + 3}deg`, '--fill': `${Math.max(s.fill, i === phase ? .04 : 0) * 84}deg` }" aria-hidden="true"></i>
    <i v-if="busy" class="dr-run" :style="{ '--a': `${phase * 90 + 5}deg`, '--b': `${phase * 90 + 85}deg` }" aria-hidden="true"></i>
    <span v-for="(s, i) in stages" :key="s.key" class="dr-stage" :class="{ 'is-now': i === phase }" :data-at="i" :aria-label="`${t(`delivery.phase.${s.key}`)}${t('delivery.colon')}${t(`delivery.mark.${s.mark}`)}`" role="img"><i class="k-ico" :style="iconSrc(STAGE[s.key])"></i><small>{{ t(`delivery.phase.${s.key}`) }}</small></span>
    <div class="dr-in"><slot></slot></div>
  </div>
</template>
<style scoped>
@property --fill { syntax: '<angle>'; inherits: false; initial-value: 0deg; }
.dr { --size: clamp(220px, 36vh, 328px); --w: 18px; position: relative; width: var(--size); height: var(--size); margin: 0 84px; --tone: var(--k-accent-solid); }
.dr[data-tone='mine'] { --tone: var(--k-warn-solid); }
.dr[data-tone='stuck'] { --tone: var(--k-bad-solid); }
.dr[data-tone='done'] { --tone: var(--k-ok-solid); }
.dr[data-tone='idle'], .dr[data-tone='lost'] { --tone: var(--k-text-3); }
.dr-arc { position: absolute; inset: 0; border-radius: 50%; background: conic-gradient(from var(--from), var(--ink) 0 var(--fill), var(--k-surface-2) 0 84deg, transparent 0); --ink: var(--k-accent-soft); -webkit-mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); transition: --fill .9s cubic-bezier(.3, .7, .2, 1); }
.dr-arc.is-now, .dr[data-tone='done'] .dr-arc { --ink: var(--tone); }
.dr-run { position: absolute; inset: 0; transform: rotate(var(--a)); animation: dr-run 3.6s cubic-bezier(.45, 0, .55, 1) infinite; }
.dr-run::before { content: ''; position: absolute; top: calc(var(--w) / 2 - 5px); left: calc(50% - 5px); width: 10px; height: 10px; border-radius: 50%; background: #fff; box-shadow: 0 0 0 3px color-mix(in srgb, var(--tone) 45%, transparent), 0 0 12px 3px var(--tone); }
@keyframes dr-run { 0% { transform: rotate(var(--a)); opacity: 0; } 14%, 80% { opacity: 1; } 100% { transform: rotate(var(--b)); opacity: 0; } }
.dr-stage { position: absolute; display: grid; justify-items: center; gap: 3px; width: 72px; color: var(--k-text-3); }
.dr-stage .k-ico { width: 20px; height: 20px; }
.dr-stage small { font-size: 12.5px; }
.dr-stage.is-now { color: var(--k-text); font-weight: 600; }
.dr-stage[data-at='0'], .dr-stage[data-at='1'] { left: calc(85.4% + 6px); }
.dr-stage[data-at='2'], .dr-stage[data-at='3'] { right: calc(85.4% + 6px); }
.dr-stage[data-at='0'], .dr-stage[data-at='3'] { top: calc(14.6% - 34px); }
.dr-stage[data-at='1'], .dr-stage[data-at='2'] { bottom: calc(14.6% - 34px); }
.dr-in { position: absolute; inset: var(--w); display: flex; flex-direction: column; align-items: center; justify-content: center; }
@media (max-width: 680px) { .dr { --size: clamp(180px, 27vh, 228px); --w: 15px; } }
</style>
