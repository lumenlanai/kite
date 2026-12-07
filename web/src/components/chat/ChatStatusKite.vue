<script setup lang="ts">
// 对话页状态行风筝。
// 图形：品牌 mark 同一份 SVG——一张裁掉尾巴当身子、一张只留尾巴。风筝本体始终是刚体，不缩放不变形。
// 状态：preparing 试风 / working 在风里（绕提线点摆 + 浅 8 字 + 尾巴慢半拍）/ waiting 停稳亮金色信标环 /
//       compacting 括线收拢：两侧括线往里收、本体轻点一下头、尾巴轻摆。
// 过渡：所有循环以静止姿态开头结尾；换状态时把每一层「此刻的样子」用 --km-dur-settle 平滑交到新状态的静止样子，新循环在交接结束那一刻起步。
import { onMounted, ref, watch } from 'vue'
import mark from '../../../shared/kite-mark.svg'

export type KiteState = 'preparing' | 'working' | 'compacting' | 'waiting'
const props = withDefaults(defineProps<{ state: KiteState; size?: number; takeoff?: boolean }>(), { size: 16, takeoff: true })
const root = ref<HTMLElement>()
const handing = ref(false)

// 交接对象：三层风筝（transform）与各附件层（transform + opacity）。
const PARTS = '.sk-drift, .sk-fly, .sk-tail, .sk-br, .sk-beacon'
type Pose = { transform: string; opacity: string }
let snap: { el: HTMLElement; from: Pose }[] = []
const reduced = () => !!window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
const token = (k: string) => (root.value ? getComputedStyle(root.value).getPropertyValue(k).trim() : '')
const ms = (v: string) => (v.endsWith('ms') ? parseFloat(v) : parseFloat(v) * 1000)
const pose = (el: HTMLElement): Pose => { const cs = getComputedStyle(el); return { transform: cs.transform, opacity: cs.opacity } }

// 先记下旧状态下每一层此刻的样子（DOM 还没换）；换完后从这一帧平滑过渡到新状态的静止样子。
watch(() => props.state, () => {
  if (!root.value || reduced()) return
  snap = [...root.value.querySelectorAll<HTMLElement>(PARTS)].map((el) => ({ el, from: pose(el) }))
  handing.value = true
}, { flush: 'pre' })
watch(() => props.state, () => {
  if (!root.value || !snap.length || typeof Element.prototype.animate !== 'function') return
  const duration = ms(token('--km-dur-settle'))
  if (!(Number.isFinite(duration) && duration > 0)) { snap = []; return } // 样式没载入：跳过交接，不抛错
  const easing = token('--km-ease-out')
  for (const { el, from } of snap) {
    if (!el.isConnected) continue
    const to = pose(el)
    if (from.transform !== to.transform || from.opacity !== to.opacity) el.animate([from, to], { duration, easing })
  }
  snap = []
}, { flush: 'post' })

onMounted(() => {
  if (!props.takeoff || reduced() || typeof Element.prototype.animate !== 'function') return
  const duration = ms(token('--km-dur-takeoff'))
  if (!(Number.isFinite(duration) && duration > 0)) return // 样式没载入：跳过起飞，不抛错
  root.value?.querySelector<HTMLElement>('.sk-stage')?.animate(
    [{ transform: 'translateY(3px) scale(.7)', opacity: 0 }, { transform: 'none', opacity: 1 }],
    { duration, easing: token('--km-ease-spring') })
})
</script>

<template>
  <span ref="root" class="sk" data-testid="chat-status-kite" :data-state="state" :data-handoff="handing ? '' : undefined" :style="{ '--sk-w': `${size}px` }" aria-hidden="true">
    <span class="sk-stage">
      <span class="sk-beacon" />
      <span class="sk-br sk-br-l" />
      <span class="sk-br sk-br-r" />
      <span class="sk-drift">
        <span class="sk-fly">
          <img class="sk-tail" :src="mark" alt="" draggable="false">
          <img class="sk-body" :src="mark" alt="" draggable="false">
        </span>
      </span>
    </span>
  </span>
</template>

<style>
/* 框比风筝宽 2px；风筝图是 28 格，身子在 x 6–22、y 3–21，提线点 (14, 21)，身子中心约 (14, 11)。 */
.sk { position: relative; display: inline-block; flex: none; width: calc(var(--sk-w) + 2px); height: calc(var(--sk-w) + 2px); vertical-align: middle; }
.sk-stage, .sk-drift, .sk-fly { position: absolute; inset: 0; display: block; }
.sk-fly img { position: absolute; left: 1px; top: 0; width: var(--sk-w); height: var(--sk-w); user-select: none; }
.sk-body { clip-path: inset(0 0 25% 0); }
.sk-tail { clip-path: inset(75% 0 0 0); transform-origin: 50% 75%; }
.sk-fly { transform-origin: 50% 42%; }

/* 新循环在交接结束那一刻起步（首次挂载不延迟） */
.sk { --sk-delay: 0s; }
.sk[data-handoff] { --sk-delay: var(--km-dur-settle); }

/* 工作中 / 准备中 */
.sk[data-state='working'] .sk-fly { animation: km-fly var(--km-fly-period) var(--km-ease-sway) var(--sk-delay) infinite; }
.sk[data-state='working'] .sk-drift { animation: km-drift var(--km-drift-period) linear var(--sk-delay) infinite; }
.sk[data-state='working'] .sk-tail { animation: km-tail var(--km-fly-period) var(--km-ease-sway) calc(var(--sk-delay) + var(--km-tail-lag)) infinite; }
.sk[data-state='preparing'] { --km-fly-tilt: 3deg; --km-tail-swing: 7deg; --km-drift-y: .7px; --km-drift-x: .4px; }
.sk[data-state='preparing'] .sk-stage { opacity: .62; }
.sk[data-state='preparing'] .sk-fly { animation: km-fly var(--km-prep-period) var(--km-ease-sway) var(--sk-delay) infinite; }
.sk[data-state='preparing'] .sk-drift { animation: km-drift calc(var(--km-prep-period) * 2) linear var(--sk-delay) infinite; }
.sk[data-state='preparing'] .sk-tail { animation: km-tail var(--km-prep-period) var(--km-ease-sway) calc(var(--sk-delay) + var(--km-tail-lag)) infinite; }

/* 压缩上下文：风筝本体不变形，尾巴轻摆 */
.sk[data-state='compacting'] { --km-tail-swing: var(--km-compact-tail); }
.sk[data-state='compacting'] .sk-tail { animation: km-tail var(--km-compact-period) var(--km-ease-sway) var(--sk-delay) infinite; }

/* 压缩上下文 · 括线收拢 */
.sk-br { position: absolute; top: calc(var(--sk-w) * 4 / 28); width: calc(var(--sk-w) * 5 / 28); height: calc(var(--sk-w) * 14 / 28); background: var(--azure); -webkit-mask: url(/icons/status/kite-bracket.svg) center / contain no-repeat; mask: url(/icons/status/kite-bracket.svg) center / contain no-repeat; opacity: 0; transition: opacity var(--km-dur-fade) var(--km-ease-out); }
.sk-br-l { left: calc(var(--sk-w) * 2 / 28); }
.sk-br-r { right: calc(var(--sk-w) * 2 / 28); scale: -1 1; }
.sk[data-state='compacting'] .sk-br { opacity: .45; animation: km-bracket var(--km-compact-period) var(--km-ease-sway) var(--sk-delay) infinite; }
.sk[data-state='compacting'] .sk-fly { animation: km-nod var(--km-compact-period) var(--km-ease-sway) var(--sk-delay) infinite; }

/* 等你回复：身子大小的金色菱环，从身子中心扩散 */
.sk-beacon { position: absolute; left: calc(1px + var(--sk-w) * 7 / 28); top: calc(var(--sk-w) * 3 / 28); width: calc(var(--sk-w) * 14 / 28); height: calc(var(--sk-w) * 17 / 28); background: var(--gold); -webkit-mask: url(/icons/status/kite-beacon.svg) center / contain no-repeat; mask: url(/icons/status/kite-beacon.svg) center / contain no-repeat; opacity: 0; transform-origin: 50% 45%; transition: opacity var(--km-dur-fade); }
.sk[data-state='waiting'] .sk-beacon { animation: km-beacon var(--km-beacon-period) var(--km-ease-out) var(--sk-delay) infinite; }

/* 减少动态效果：静态也分得清，风筝一律摆正、不变形 */
@media (prefers-reduced-motion: reduce) {
  .sk * { animation: none !important; }
  .sk[data-state='compacting'] .sk-br { opacity: 1; transform: translateX(1px); }
  .sk[data-state='waiting'] .sk-beacon { opacity: .55; transform: scale(1.45); }
  .sk-br, .sk-beacon { transition: opacity 120ms linear; }
}
</style>
