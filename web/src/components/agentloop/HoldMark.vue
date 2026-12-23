<script setup lang="ts">
// 「在等什么」的小图标：等观察结果、观察停住、结果已到、定时回来。行首角标、对话结尾、页头三处共用这一份。
// 只画图形，不带文字；悬停与读屏文字由用它的地方给。动作只动 transform；--f（0–1）由行首给，用来错开各行。
import { ref, watch } from 'vue'
import type { HoldKind } from '../../util/watchHolds'
const props = defineProps<{ kind: HoldKind }>()
const SRC: Record<HoldKind, string> = { watching: '/icons/wb/radar.svg', paused: '/icons/wb/radar.svg', handoff: '/icons/wb/radar-done.svg', timer: '/icons/wb/alarm.svg' }
const el = ref<HTMLElement>()
// 结果到的那一刻弹一下，之后静止；挂载、刷新、换对话都不弹。
watch(() => props.kind, (now, old) => {
  if (now !== 'handoff' || (old !== 'watching' && old !== 'paused')) return
  if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return
  el.value?.animate?.([{ transform: 'scale(.4)' }, { transform: 'scale(1.2)', offset: 0.45 }, { transform: 'scale(.92)', offset: 0.75 }, { transform: 'scale(1)' }], { duration: 480, easing: 'ease-out' })
}, { flush: 'post' })
</script>
<template><i ref="el" class="wb-ico hm" :data-hold="kind" :style="{ '--src': `url(${SRC[kind]})` }" aria-hidden="true" data-testid="hold-mark"></i></template>
<style scoped>
.hm { display: block; color: var(--azure); }
.hm[data-hold='watching'] { animation: hm-sweep 3.6s linear calc(var(--f, 0) * -3.6s) infinite; }
.hm[data-hold='paused'] { color: var(--ink-faint); }
.hm[data-hold='timer'] { color: var(--teal-ink); transform-origin: 50% 60%; animation: hm-ring 3.6s ease-in-out calc(var(--f, 0) * -3.6s) infinite; }
@keyframes hm-sweep { to { transform: rotate(360deg); } }
@keyframes hm-ring { 0%, 24%, 100% { transform: rotate(0); } 4% { transform: rotate(-22deg); } 9% { transform: rotate(22deg); } 14% { transform: rotate(-16deg); } 19% { transform: rotate(10deg); } }
@media (prefers-reduced-motion: reduce) { .hm { animation: none !important; } }
</style>
