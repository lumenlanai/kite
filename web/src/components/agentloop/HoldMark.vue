<script setup lang="ts">
// 答完之后的小图标：在等什么（等观察结果、观察停住、结果已到、定时回来），或没在等时的后台在跑与休息。行首角标、对话结尾、页头共用这一份；休息只用在行首。
// 只画图形，不带文字；休息的月亮与星星动作不同，同一画布两层叠放。悬停与读屏文字由用它的地方给。动作只动 transform；--f（0–1）由行首给，用来错开各行。
import { ref, watch } from 'vue'
import type { HoldKind } from '../../util/watchHolds'
const props = defineProps<{ kind: HoldKind | 'rest' | 'background' }>()
const SRC: Record<HoldKind | 'background', string> = { watching: '/icons/wb/radar.svg', paused: '/icons/wb/radar.svg', handoff: '/icons/wb/radar-done.svg', timer: '/icons/wb/alarm.svg', background: '/icons/wb/bg-gear.svg' }
const el = ref<HTMLElement>()
// 结果到的那一刻弹一下，之后静止；挂载、刷新、换对话都不弹。
watch(() => props.kind, (now, old) => {
  if (now !== 'handoff' || (old !== 'watching' && old !== 'paused')) return
  if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return
  el.value?.animate?.([{ transform: 'scale(.4)' }, { transform: 'scale(1.2)', offset: 0.45 }, { transform: 'scale(.92)', offset: 0.75 }, { transform: 'scale(1)' }], { duration: 480, easing: 'ease-out' })
}, { flush: 'post' })
</script>
<template>
  <i v-if="kind === 'rest'" ref="el" class="hm" data-hold="rest" aria-hidden="true" data-testid="hold-mark"><i class="wb-ico hm-moon" style="--src: url(/icons/wb/rest-moon.svg)"></i><i class="wb-ico hm-star" style="--src: url(/icons/wb/rest-star.svg)"></i></i>
  <i v-else ref="el" class="wb-ico hm" :data-hold="kind" :style="{ '--src': `url(${SRC[kind]})` }" aria-hidden="true" data-testid="hold-mark"></i>
</template>
<style scoped>
.hm { display: block; color: var(--azure); }
.hm[data-hold='watching'] { animation: hm-sweep 3.6s linear calc(var(--f, 0) * -3.6s) infinite; }
.hm[data-hold='paused'] { color: var(--ink-faint); }
.hm[data-hold='timer'] { color: var(--teal-ink); transform-origin: 50% 60%; animation: hm-ring 3.6s ease-in-out calc(var(--f, 0) * -3.6s) infinite; }
/* 休息：月亮绕自身中心正弦摇 ±18°，星星绕自身中心每轮闪两次，只变大小。 */
.hm[data-hold='rest'] { color: var(--teal-ink); }
.hm-moon, .hm-star { position: absolute; inset: 0; width: 100%; height: 100%; }
.hm-moon { transform-origin: 43.75% 56.25%; animation: hm-rock 3.6s calc(var(--f, 0) * -3.6s) infinite; }
.hm-star { transform-origin: 77.5% 23.333%; animation: hm-twinkle 3.6s ease-in-out calc(var(--f, 0) * -3.6s) infinite; }
/* 后台在跑：齿轮匀速转。 */
.hm[data-hold='background'] { color: var(--teal-ink); animation: hm-sweep 3.6s linear calc(var(--f, 0) * -3.6s) infinite; }
@keyframes hm-rock {
  0% { transform: rotate(0); animation-timing-function: cubic-bezier(.39, .575, .565, 1); }
  25% { transform: rotate(18deg); animation-timing-function: cubic-bezier(.445, .05, .55, .95); }
  75% { transform: rotate(-18deg); animation-timing-function: cubic-bezier(.47, 0, .745, .715); }
  100% { transform: rotate(0); }
}
@keyframes hm-twinkle { 0%, 50%, 100% { transform: scale(1); } 25%, 75% { transform: scale(.4); } }
@keyframes hm-sweep { to { transform: rotate(360deg); } }
@keyframes hm-ring { 0%, 24%, 100% { transform: rotate(0); } 4% { transform: rotate(-22deg); } 9% { transform: rotate(22deg); } 14% { transform: rotate(-16deg); } 19% { transform: rotate(10deg); } }
@media (prefers-reduced-motion: reduce) { .hm, .hm-moon, .hm-star { animation: none !important; } }
</style>
