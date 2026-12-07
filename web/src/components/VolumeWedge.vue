<script setup lang="ts">
// 梯形音量滑块：底边齐平、从左到右逐渐变高的楔形（默认切成 16 格，一格一档），整块可点可拖。
// 颜色按位置表达响度：左端浅青、中段长空青、最右几格转牵丝金；未填部分是同形的浅底。
// 拖动中只发 drag（改本地数字与填色），松手才发 commit；键盘改动按「松手」处理（停手 400ms 后 commit）。
// 屏幕阅读器与键盘走一个视觉隐藏、仍可聚焦的原生 range；保存中只忽略操作，不禁用控件（不丢焦点、不闪烁）。
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useReducedMotion } from '../composables/useReducedMotion'

defineOptions({ inheritAttrs: false })

const props = withDefaults(defineProps<{
  modelValue: number
  min?: number
  max?: number
  step?: number
  token?: string
  disabled?: boolean
  ariaLabel?: string
  saved?: number
  /** bars：分格（默认）；ramp：连续斜坡，仅供挑选方向时对照。 */
  variant?: 'bars' | 'ramp'
}>(), { min: 20, max: 100, step: 5, token: '', disabled: false, ariaLabel: '', saved: 0, variant: 'bars' })

const emit = defineEmits<{
  drag: [token: string, value: number]
  commit: [token: string, value: number]
}>()

const KEY_BIG = 15
const KEY_DEBOUNCE_MS = 400
const reduced = useReducedMotion()
const box = ref<HTMLElement | null>(null)
const dragging = ref(false)
const bubble = ref(false)
const pulsing = ref(false)
let pending: number | null = null
let keyTimer: ReturnType<typeof setTimeout> | undefined
let bubbleTimer: ReturnType<typeof setTimeout> | undefined

const pct = computed(() => {
  const span = props.max - props.min
  return span <= 0 ? 0 : Math.max(0, Math.min(100, ((props.modelValue - props.min) / span) * 100))
})
// 分格数 = 档位数（20–100 每 5 一档 → 16 格），值总落在格缝上。
const segs = computed(() => Math.max(1, Math.round((props.max - props.min) / props.step)))
// 响度色带的锚点（位置 0–1），颜色取自设计变量，见样式里的 --v0…--v5。
// 前六成是长空青一族（越往右越实 / 越亮），之后转牵丝金一族；0.6 处是硬分界，冷暖不互混。
const ANCHORS: [number, string][] = [[0, '--v0'], [0.3, '--v1'], [0.6, '--v2'], [0.6, '--v3'], [0.85, '--v4'], [1, '--v5']]
function tone(t: number): string {
  let i = 0
  while (i < ANCHORS.length - 2 && t >= ANCHORS[i + 1][0]) i++
  const [a, ca] = ANCHORS[i], [b, cb] = ANCHORS[i + 1]
  const k = b > a ? Math.round(Math.max(0, Math.min(1, (t - a) / (b - a))) * 100) : 100
  return `color-mix(in oklab, var(${cb}) ${k}%, var(${ca}))`
}
// 分格版每格一种纯色（取格中点的颜色），格内不再渐变。
const bands = computed(() => {
  const n = segs.value
  const w = 100 / n
  return `linear-gradient(90deg, ${Array.from({ length: n }, (_, i) => `${tone((i + 0.5) / n)} ${(i * w).toFixed(4)}% ${((i + 1) * w).toFixed(4)}%`).join(', ')})`
})
const clamp = (v: number) => Math.max(props.min, Math.min(props.max, v))
const snap = (v: number) => clamp(props.min + Math.round((v - props.min) / props.step) * props.step)

function valueAt(clientX: number): number {
  const r = box.value?.getBoundingClientRect()
  if (!r || r.width <= 0) return props.modelValue
  return snap(props.min + ((clientX - r.left) / r.width) * (props.max - props.min))
}
function change(v: number) { emit('drag', props.token, v) }
function showBubble(hold: boolean) {
  clearTimeout(bubbleTimer)
  bubble.value = true
  if (!hold) bubbleTimer = setTimeout(() => { bubble.value = false }, 900)
}

function onDown(e: PointerEvent) {
  if (props.disabled || (e.pointerType === 'mouse' && e.button !== 0)) return
  box.value?.setPointerCapture?.(e.pointerId)
  pending = valueAt(e.clientX)
  change(pending)
  showBubble(true)
}
function onMove(e: PointerEvent) {
  if (pending === null) return
  dragging.value = true
  pending = valueAt(e.clientX)
  change(pending)
}
function onUp() {
  if (pending === null) return
  const v = pending
  pending = null
  dragging.value = false
  showBubble(false)
  emit('commit', props.token, v)
}

function onKey(e: KeyboardEvent) {
  if (props.disabled) return
  const cur = pending ?? props.modelValue
  let next: number
  switch (e.key) {
    case 'ArrowRight': case 'ArrowUp': next = cur + props.step; break
    case 'ArrowLeft': case 'ArrowDown': next = cur - props.step; break
    case 'PageUp': next = cur + KEY_BIG; break
    case 'PageDown': next = cur - KEY_BIG; break
    case 'Home': next = props.min; break
    case 'End': next = props.max; break
    default: return
  }
  e.preventDefault()
  pending = clamp(next)
  change(pending)
  showBubble(false)
  clearTimeout(keyTimer)
  keyTimer = setTimeout(flushKeys, KEY_DEBOUNCE_MS)
}
function flushKeys() {
  clearTimeout(keyTimer)
  keyTimer = undefined
  if (pending === null || dragging.value) return
  const v = pending
  pending = null
  emit('commit', props.token, v)
}
function onBlur() { if (keyTimer) flushKeys() }

// 保存成功后右缘亮一下（≤300ms）；减少动效时不做。
watch(() => props.saved, async (n, o) => {
  if (reduced.value || n === o || !n) return
  pulsing.value = false
  await nextTick()
  pulsing.value = true
})

onBeforeUnmount(() => { clearTimeout(bubbleTimer); if (keyTimer) flushKeys() })
</script>

<template>
  <div
    ref="box"
    class="wedge"
    :class="[variant, { dragging, smooth: !reduced && !dragging, busy: disabled }]"
    :style="{ '--p': pct / 100, '--segs': segs, ...(variant === 'bars' ? { '--ramp': bands } : {}) }"
    data-testid="volume-wedge"
    @pointerdown="onDown"
    @pointermove="onMove"
    @pointerup="onUp"
    @pointercancel="onUp"
  >
    <div class="wedge-glow" aria-hidden="true"><div class="wedge-glow-shape"><i :style="{ width: `${pct}%` }" /></div></div>
    <div class="wedge-shape" aria-hidden="true">
      <div class="wedge-fill" :style="{ width: `${pct}%` }">
        <i v-if="pulsing" class="wedge-pulse" @animationend="pulsing = false" />
      </div>
    </div>
    <i class="wedge-knob" :style="{ left: `clamp(2px, ${pct}%, calc(100% - 2px))` }" aria-hidden="true" />
    <span class="wedge-bubble" :class="{ on: bubble, smooth: !reduced }" :style="{ left: `clamp(19px, ${pct}%, calc(100% - 19px))` }" aria-hidden="true">{{ modelValue }}%</span>
    <input
      v-bind="$attrs"
      class="wedge-input"
      type="range"
      :min="min"
      :max="max"
      :step="step"
      :value="modelValue"
      :aria-label="ariaLabel || undefined"
      :aria-valuetext="`${modelValue}%`"
      :aria-disabled="disabled || undefined"
      @keydown="onKey"
      @blur="onBlur"
    >
  </div>
</template>

<style scoped>
/* 尺寸：左端 4px、右端 28px（约 1:7），底边齐平——一眼读出「往右越响」。 */
.wedge {
  --hl: 4px; --hr: 28px; --gap: 2px;
  /* 响度色带：淡青 → 长空青 → 实青｜浅暖金 → 牵丝金 → 深暖金。按整条轨道的位置取色（不是按填色长度），
     同一个音量永远是同一种颜色；冷暖在六成处直接换族，不混出发灰的过渡色。 */
  --v0: color-mix(in oklab, var(--azure) 42%, var(--paper-2));
  --v1: var(--azure);
  --v2: var(--azure-strong);
  --v3: color-mix(in oklab, var(--gold) 62%, var(--paper-2));
  --v4: var(--gold);
  --v5: color-mix(in oklab, var(--gold) 82%, var(--vermilion));
  --ramp: linear-gradient(90deg in oklab, var(--v0) 0%, var(--v1) 30%, var(--v2) 57%, var(--v3) 63%, var(--v4) 85%, var(--v5) 100%);
  --off: color-mix(in oklab, var(--ink-faint) 22%, var(--paper-2));
  position: relative; height: 42px; padding-top: 11px; box-sizing: border-box; cursor: pointer;
  touch-action: none; user-select: none; -webkit-user-select: none; border-radius: 6px;
}
:root[data-theme='dark'] .wedge { --v0: color-mix(in oklab, var(--azure) 50%, var(--paper-2)); --v2: var(--azure-ink); --v3: color-mix(in oklab, var(--gold) 86%, var(--paper-2)); --off: color-mix(in oklab, var(--ink-faint) 20%, var(--paper-2)); }
.wedge.busy { cursor: default; }
.wedge:has(.wedge-input:focus-visible) { outline: 2px solid var(--azure); outline-offset: 4px; }

/* 楔形：右上角与左端各收一点圆；分格版再用遮罩切出格缝。轨道与填色共用这一个形状。 */
.wedge-shape, .wedge-glow-shape {
  clip-path: polygon(0 calc(100% - var(--hl)), calc(100% - 2px) 0, 100% 1.5px, 100% 100%, 0 100%);
}
.wedge-shape { position: relative; height: var(--hr); background: var(--off); border-radius: 0 0 2px 2px; container-type: inline-size; }
.wedge.bars .wedge-shape, .wedge.bars .wedge-glow-shape {
  -webkit-mask: repeating-linear-gradient(90deg, #000 0 calc(100% / var(--segs) - var(--gap)), transparent 0 calc(100% / var(--segs)));
  mask: repeating-linear-gradient(90deg, #000 0 calc(100% / var(--segs) - var(--gap)), transparent 0 calc(100% / var(--segs)));
}
.wedge-fill { position: absolute; inset: 0 auto 0 0; overflow: hidden; background: var(--ramp); background-size: 100cqw 100%; }
/* 连续版顶边一道细高光，让斜坡有一点立体感。 */
.wedge.ramp .wedge-fill::after { content: ''; position: absolute; inset: 0; background: linear-gradient(180deg, rgba(255, 255, 255, .22), transparent 45%); }
.wedge.smooth .wedge-fill, .wedge.smooth .wedge-glow i { transition: width .16s ease-out; }

/* 光晕：同形的填色副本放大模糊后垫在底下——只在深色下出现，拖动时更亮。 */
.wedge-glow { position: absolute; left: 0; right: 0; bottom: 0; height: var(--hr); filter: blur(7px); opacity: 0; pointer-events: none; }
.wedge-glow-shape { position: absolute; inset: 0; container-type: inline-size; }
.wedge-glow i { position: absolute; inset: 0 auto 0 0; background: var(--ramp); background-size: 100cqw 100%; }
:root[data-theme='dark'] .wedge-glow { opacity: .38; }
:root[data-theme='dark'] .wedge.dragging .wedge-glow { opacity: .6; }

/* 当前位置的细把手：高度跟着楔形走，拖动时加宽并带一圈光。 */
.wedge-knob {
  position: absolute; bottom: -3px; width: 4px; border-radius: 2px; transform: translateX(-50%);
  height: calc(var(--hl) + (var(--hr) - var(--hl)) * var(--p) + 6px);
  background: var(--paper-2); box-shadow: 0 0 0 1px rgba(var(--shadow-rgb), .22), 0 1px 3px rgba(var(--shadow-rgb), .28);
  pointer-events: none;
}
:root[data-theme='dark'] .wedge-knob { background: var(--ink); box-shadow: 0 0 0 1px rgba(0, 0, 0, .5), 0 1px 4px rgba(0, 0, 0, .5); }
.wedge.smooth .wedge-knob { transition: left .16s ease-out, height .16s ease-out, width .12s ease-out, box-shadow .12s ease-out; }
.wedge.dragging .wedge-knob, .wedge:active:not(.busy) .wedge-knob { width: 6px; box-shadow: 0 0 0 1px rgba(var(--shadow-rgb), .22), 0 0 0 4px color-mix(in oklab, var(--azure) 28%, transparent); }
.wedge:hover:not(.busy) .wedge-knob { width: 5px; }

.wedge-pulse { position: absolute; top: 0; right: 0; bottom: 0; width: 22px; background: linear-gradient(to right, transparent, rgba(255, 255, 255, .8)); opacity: 0; animation: wedge-pulse .28s ease-out; pointer-events: none; }
@keyframes wedge-pulse { 0% { opacity: 0; } 35% { opacity: 1; } 100% { opacity: 0; } }

/* 数值气泡：底下带一个小尖角指向把手。 */
.wedge-bubble {
  position: absolute; top: -10px; min-width: 38px; padding: 1px 7px; border-radius: 6px; background: var(--ink); color: var(--paper-2);
  font-size: 11.5px; font-weight: 600; line-height: 18px; text-align: center; font-variant-numeric: tabular-nums; white-space: nowrap; pointer-events: none;
  transform: translate(-50%, 4px); left: 0; opacity: 0; box-shadow: 0 2px 6px rgba(var(--shadow-rgb), .2);
}
.wedge-bubble::after { content: ''; position: absolute; left: 50%; bottom: -3px; width: 6px; height: 6px; background: inherit; transform: translateX(-50%) rotate(45deg); border-radius: 1px; }
.wedge-bubble.smooth { transition: opacity .18s ease-out, transform .18s ease-out; }
.wedge-bubble.on { opacity: 1; transform: translate(-50%, 0); }
/* 视觉隐藏但仍可聚焦、可被读屏识别。 */
.wedge-input { position: absolute; width: 1px; height: 1px; margin: -1px; padding: 0; border: 0; overflow: hidden; clip: rect(0 0 0 0); clip-path: inset(50%); white-space: nowrap; opacity: 0; }
@media (prefers-reduced-motion: reduce) {
  .wedge-fill, .wedge-glow i, .wedge-knob, .wedge-bubble { transition: none !important; }
  .wedge-pulse { animation: none; opacity: 0; }
}
</style>
