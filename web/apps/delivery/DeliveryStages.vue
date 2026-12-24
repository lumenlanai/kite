<script setup lang="ts">
// 四段进度：一条细长的进度，写明每段完成多少；点一段可以回看那一段。高度固定。
import { computed } from 'vue'
import alert from './icons/alert.svg'
import check from './icons/check.svg'
import { iconSrc } from './icon'
import { t } from './i18n'
import type { Phase } from './steps'
import type { DeliveryVersion } from './types'
import { stagesOf } from './work'

const props = defineProps<{ version: DeliveryVersion; phase: Phase }>()
const view = defineModel<Phase>('view', { required: true })
const stages = computed(() => stagesOf(props.version))
</script>

<template>
  <nav class="ls" data-testid="delivery-stages">
    <button
      v-for="(s, i) in stages" :key="s.key" type="button" class="ls-one" :class="{ 'is-view': i === view }" :data-mark="s.mark" :data-key="s.key"
      :aria-current="i === phase ? 'step' : undefined" :aria-pressed="i === view" @click="view = i as Phase"
    >
      <span class="ls-text">
        <span class="ls-dot" aria-hidden="true">
          <i v-if="s.mark === 'done'" class="k-ico" :style="iconSrc(check)"></i>
          <i v-else-if="s.mark === 'stuck'" class="k-ico" :style="iconSrc(alert)"></i>
        </span>
        <b>{{ t(`delivery.phase.${s.key}`) }}</b>
        <span class="ls-num">{{ s.text }}</span>
        <span class="ls-stuck">{{ s.mark === 'stuck' || s.mark === 'lost' ? t(`delivery.mark.${s.mark}`) : '' }}</span>
        <span class="delivery-sr">{{ t(`delivery.mark.${s.mark}`) }}</span>
      </span>
      <span class="ls-bar" aria-hidden="true"><i :style="{ width: `${s.fill * 100}%` }"></i></span>
    </button>
  </nav>
</template>

<style scoped>
.ls { flex: none; display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 6px; height: 46px; padding: 6px 10px 0; }
.ls-one { display: flex; flex-direction: column; justify-content: space-between; min-width: 0; padding: 4px 6px 0; border: 0; border-radius: 8px 8px 0 0; background: none; color: var(--k-text-2); font-size: 13px; text-align: left; cursor: pointer; }
.ls-one:hover, .ls-one.is-view { background: var(--k-surface-2); }
.ls-text { display: flex; align-items: center; gap: 6px; min-width: 0; height: 24px; white-space: nowrap; }
.ls-text b { font-weight: 500; }
.ls-one[aria-current] b { color: var(--k-text); font-weight: 600; }
.ls-one[data-mark='todo'] b, .ls-one[data-mark='lost'] b { color: var(--k-text-3); }
.ls-num { color: var(--k-text-2); font-variant-numeric: tabular-nums; }
.ls-one[aria-current] .ls-num { color: var(--k-accent); font-weight: 600; }
.ls-stuck { min-width: 0; overflow: hidden; color: var(--k-text-3); font-size: 12px; text-overflow: ellipsis; }
.ls-one[data-mark='stuck'] .ls-stuck { color: var(--k-warn); }
.ls-dot { flex: none; display: grid; place-items: center; width: 14px; height: 14px; border: 2px solid var(--k-line); border-radius: 50%; color: var(--k-on-accent); }
.ls-dot .k-ico { width: 9px; height: 9px; }
.ls-one[data-mark='done'] .ls-dot { border-color: var(--k-accent-solid); background: var(--k-accent-solid); }
.ls-one[data-mark='now'] .ls-dot { border-width: 4px; border-color: var(--k-accent-solid); }
.ls-one[data-mark='stuck'] .ls-dot { border-color: var(--k-warn-solid); background: var(--k-warn-solid); }
.ls-bar { flex: none; height: 3px; overflow: hidden; border-radius: 2px; background: var(--k-line); }
.ls-bar i { display: block; height: 100%; border-radius: 2px; background: var(--k-accent-solid); }
.ls-one[data-mark='done'] .ls-bar i { background: var(--k-accent-soft); }
.ls-one[data-mark='stuck'] .ls-bar i { background: var(--k-warn-solid); }
@media (max-width: 680px) {
  .ls { gap: 2px; padding-inline: 6px; }
  .ls-text { gap: 4px; }
  .ls-one { font-size: 12.5px; }
  .ls-one:not([aria-current]) .ls-num, .ls-stuck { display: none; }
}
</style>
