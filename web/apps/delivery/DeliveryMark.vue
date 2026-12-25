<script setup lang="ts">
// 一版走到哪：发布了是完整的绿环，做完没发布的缺最后一段，正在做的就是首页那个环的缩小版，没开始的是虚线环，放弃的是划掉的空环。
import { computed } from 'vue'
import type { Stop } from './journey'
const props = defineProps<{ stop: Stop }>()
const arcs = computed(() => [0, 1, 2, 3].map((i) => {
  const r = props.stop.ring, share = props.stop.total ? (props.stop.met ?? 0) / props.stop.total : 0
  return props.stop.state === 'released' ? 1 : props.stop.state === 'closed' ? +(i < 3) : r ? r.fills[i] : i === 0 ? 1 : i === 1 ? share : 0
}))
const phase = computed(() => (props.stop.state === 'active' ? (props.stop.ring?.phase ?? 1) : -1))
</script>
<template>
  <span class="dm" :data-state="stop.state" :data-tone="stop.ring?.mood" aria-hidden="true"><template v-if="stop.state !== 'planned' && stop.state !== 'abandoned'"><i v-for="(a, i) in arcs" :key="i" :class="{ 'is-now': i === phase }" :style="{ '--from': `${i * 90 + 5}deg`, '--to': `${a * 80}deg` }"></i></template></span>
</template>
<style scoped>
.dm { --w: calc(var(--dm, 32px) * .13); position: relative; flex: none; display: block; width: var(--dm, 32px); height: var(--dm, 32px); border-radius: 50%; background: var(--k-surface); --tone: var(--k-accent-solid); }
.dm[data-tone='mine'] { --tone: var(--k-warn-solid); }
.dm[data-tone='stuck'] { --tone: var(--k-bad-solid); }
.dm[data-state='released'] { --tone: var(--k-ok-solid); }
.dm i { position: absolute; inset: 0; border-radius: 50%; --ink: var(--k-accent-soft); background: conic-gradient(from var(--from), var(--ink) 0 var(--to), var(--track, var(--k-surface-2)) 0 80deg, transparent 0); -webkit-mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); mask: radial-gradient(closest-side, transparent calc(100% - var(--w)), #000 calc(100% - var(--w) + .5px)); }
.dm i.is-now { --ink: var(--tone); --track: color-mix(in srgb, var(--tone) 26%, var(--k-surface)); }
.dm[data-state='released'] i { --ink: var(--tone); }
.dm[data-state='planned'] { border: 1.5px dashed var(--k-text-3); }
.dm[data-state='abandoned'] { border: 1.5px solid var(--k-line); }
.dm[data-state='abandoned']::after { content: ''; position: absolute; top: calc(50% - .75px); left: 15%; width: 70%; border-top: 1.5px solid var(--k-text-3); transform: rotate(-45deg); }
</style>
