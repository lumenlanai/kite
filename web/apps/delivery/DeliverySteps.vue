<script setup lang="ts">
// 方案二的图：四级台阶，越走越高。走过的填满，当前这一级从左往右填，上面的标记站在走到的地方；有人在干活时标记有起伏。
import DeliveryDays from './DeliveryDays.vue'
import { iconSrc } from './icon'
import { t } from './i18n'
import { STAGE, type Mood } from './home'
import type { Stage } from './work'
defineProps<{ stages: Stage[]; mood: Mood; phase: number; busy: boolean; days?: number[] }>()
</script>
<template>
  <div class="ds" :data-tone="mood" data-testid="home-chart">
    <div v-for="(s, i) in stages" :key="s.key" class="ds-one" :class="{ 'is-now': i === phase }" :data-mark="s.mark" :style="{ '--h': `${34 + i * 16}%`, '--fill': s.fill }" role="img" :aria-label="`${t(`delivery.phase.${s.key}`)}${t('delivery.colon')}${t(`delivery.mark.${s.mark}`)}`">
      <i class="ds-fill"></i>
      <span v-if="i === phase" class="ds-mark" :class="{ 'is-busy': busy }"></span>
      <span class="ds-name"><i class="k-ico" :style="iconSrc(STAGE[s.key])"></i><small>{{ t(`delivery.phase.${s.key}`) }}</small></span>
      <DeliveryDays v-if="s.key === 'develop' && days && s.mark !== 'lost'" class="ds-days" :days="days" />
    </div>
  </div>
</template>
<style scoped>
.ds { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); align-items: end; gap: 6px; min-height: 0; --tone: var(--k-accent-solid); --soft: var(--k-accent-bg); }
.ds[data-tone='mine'] { --tone: var(--k-warn-solid); --soft: var(--k-warn-bg); }
.ds[data-tone='stuck'] { --tone: var(--k-bad-solid); --soft: var(--k-bad-bg); }
.ds[data-tone='done'] { --tone: var(--k-ok-solid); --soft: var(--k-ok-bg); }
.ds[data-tone='idle'], .ds[data-tone='lost'] { --tone: var(--k-text-3); --soft: var(--k-surface-2); }
.ds-one { position: relative; height: var(--h); border-top: 5px solid var(--k-line); border-radius: 4px 4px 10px 10px; background: var(--k-surface-2); }
.ds-fill { position: absolute; inset: -5px 0 0; border-top: 5px solid var(--k-accent-soft); border-radius: inherit; background: var(--k-accent-bg); clip-path: inset(0 calc((1 - var(--fill)) * 100%) 0 0); transition: clip-path .9s cubic-bezier(.3, .7, .2, 1); }
.is-now .ds-fill, .ds[data-tone='done'] .ds-fill { border-color: var(--tone); background: var(--soft); }
.ds-mark { position: absolute; top: -27px; left: clamp(9px, calc(var(--fill) * 100%), calc(100% - 9px)); width: 18px; height: 18px; margin-left: -9px; border: 5px solid var(--tone); border-radius: 50%; background: var(--k-surface); transition: left .9s cubic-bezier(.3, .7, .2, 1); }
.ds-mark.is-busy { animation: ds-hop 1.8s ease-in-out infinite; }
.ds-mark.is-busy::after { content: ''; position: absolute; inset: -5px; border-radius: 50%; border: 2px solid var(--tone); animation: ds-wave 1.8s ease-out infinite; }
@keyframes ds-hop { 50% { transform: translateY(-5px); } }
@keyframes ds-wave { from { opacity: .7; } to { opacity: 0; transform: scale(2.1); } }
.ds-name { position: absolute; top: 16px; left: 16px; display: flex; align-items: center; gap: 8px; color: var(--k-text-3); }
.ds-name .k-ico { width: 20px; height: 20px; }
.ds-name small { font-size: 14px; }
.is-now .ds-name { color: var(--k-text); font-weight: 600; }
.ds-days { position: absolute; right: 16px; bottom: 14px; left: 16px; height: min(38%, 72px); }
@media (max-width: 680px) {
  .ds { gap: 4px; }
  .ds-name { top: 9px; left: 0; right: 0; flex-direction: column; gap: 2px; }
  .ds-name small { font-size: 12px; }
  .ds-days { right: 10px; bottom: 8px; left: 10px; height: 34%; }
}
</style>
