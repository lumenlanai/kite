<script setup lang="ts">
// 锚点浮层：全站唯一的一份。菜单（PopupMenu / ContextMenu）、统一下拉（KSelect）、「+N」悬停浮层、
// 模型 · 深度小卡、变更小条往下长出的变更卡，都是往它里面放内容。外观（圆角、描边、阴影、明暗两套）只在这里定一次。
//   · 挂到 body（锚点在 showModal 打开的 <dialog> 里时挂进那个 dialog——模态 dialog 在浏览器顶层，body 上任何 z-index 都盖不过它，
//     它之外的内容还被置为 inert，点不了），按锚点落位：默认贴锚点下缘，下面放不下就翻到上面，左右夹进视口；锚点也可以是一个点（右键菜单）。
//   · 点外面 / Esc / 锚点所在容器滚动 / 改窗口大小 / Tab 移出即收；点外面与 Esc 经 util/layerStack，只收最上面一层——
//     浮层开在弹框里时，Esc 先收浮层，再按一次才关弹框。
//   · 开着时焦点进浮层（initialFocus），收起后焦点回到锚点（restoreFocus）。
//   · 浮层里的内容、或锚点自己变高变矮（搜索过滤、列表增减、输入框长高）时跟着重新落位，不收。
//   · motion=grow：从锚点底边往下长出来、收起原路收回（变更小条用）。用过渡而不是一次性动画——
//     中途再点，浏览器从当前位置直接反向，不跳帧、不叠动画；收回播完才卸载。
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { isTopLayer, pushLayer, type Layer } from '../util/layerStack'

export type Placement = 'bottom-start' | 'bottom-end' | 'top-start' | 'top-end'

const props = withDefaults(
  defineProps<{
    open: boolean
    /** 贴着它落位；点击它不算「点外面」（开关由它自己切）。 */
    anchor: HTMLElement | null
    /** 没有锚点元素时按一个点落位（右键菜单）；给了就不看 anchor 的位置。 */
    point?: { x: number; y: number } | null
    placement?: Placement
    /** 浮层宽度（px）；不给就按内容。 */
    width?: number
    /** 至少和锚点一样宽（下拉框、变更小条用）。 */
    matchWidth?: boolean
    role?: string
    label?: string
    testid?: string
    /** 打开后焦点去哪：first = 第一个能聚焦的元素（没有就浮层本身）；input = 第一个文本输入框（可搜索的菜单）；none = 不动（焦点留在锚点，如下拉的列表框）。 */
    initialFocus?: 'first' | 'input' | 'none'
    /** 收起时把焦点还给锚点。悬停浮出的提示关掉：还焦点会让锚点因聚焦再浮出一次。 */
    restoreFocus?: boolean
    motion?: 'rise' | 'grow'
    /** 与锚点的间距（px）。 */
    gap?: number
  }>(),
  { point: null, placement: 'bottom-start', width: 0, matchWidth: false, role: 'dialog', label: '', testid: '', initialFocus: 'first', restoreFocus: true, motion: 'rise', gap: 6 },
)
const emit = defineEmits<{ close: [] }>()

const EDGE = 8
const panel = ref<HTMLElement | null>(null)
const pos = ref({ left: 0, top: 0, from: 0 })
const placed = ref(false)
// grow：mounted 管挂不挂（收回播完才摘），shown 管长出 / 收回的那一档。rise 档两者都跟着 open。
const grow = computed(() => props.motion === 'grow')
// 锚点在打开着的 <dialog> 里就挂进它，否则挂 body；每次打开时定一次，grow 收回播动画期间不再换位置。
const host = ref<HTMLElement | 'body'>('body')
watch(
  () => props.open,
  (open) => { if (open) host.value = props.anchor?.closest<HTMLElement>('dialog[open]') ?? 'body' },
  { immediate: true, flush: 'sync' },
)
const mounted = ref(props.open)
const shown = ref(false)

function clamp(n: number, lo: number, hi: number) {
  return Math.min(Math.max(n, lo), Math.max(lo, hi))
}

function anchorRect() {
  const p = props.point
  if (p) return { left: p.x, right: p.x, top: p.y, bottom: p.y, width: 0, height: 0 }
  return props.anchor?.getBoundingClientRect() ?? null
}

function place() {
  const el = panel.value
  const a = anchorRect()
  if (!el || !a) return
  const vw = document.documentElement.clientWidth || window.innerWidth
  const vh = window.innerHeight
  const width = props.matchWidth ? Math.max(a.width, props.width) : props.width
  if (width) el.style.width = `${Math.min(width, vw - EDGE * 2)}px`
  const w = el.offsetWidth
  const h = el.offsetHeight
  const gap = props.point ? 0 : props.gap
  let left = a.left
  if (props.placement.endsWith('end')) {
    left = a.right - w
    // 右缘对齐放不下就改成左缘对齐往右展开。
    if (left < EDGE) left = a.left
  }
  left = clamp(left, EDGE, vw - w - EDGE)
  const below = a.bottom + gap
  const above = a.top - gap - h
  let top = props.placement.startsWith('top') ? above : below
  if (top === above && above < EDGE && below + h <= vh - EDGE) top = below
  if (top === below && below + h > vh - EDGE && above >= EDGE) top = above
  top = clamp(top, EDGE, vh - h - EDGE)
  // 长出来的起点：先露出和锚点一样高的一截，再长到整张卡。
  pos.value = { left, top, from: Math.min(h, Math.round(a.height)) }
  placed.value = true
}

let frame = 0
function schedule() {
  cancelAnimationFrame(frame)
  frame = requestAnimationFrame(place)
}

// 已收起就不再发：收起时把焦点还给锚点会触发一次 focusout，不能让它再收一遍。
function close() {
  if (props.open) emit('close')
}
const inPanel = (n: unknown) => n instanceof Node && !!panel.value?.contains(n)
const inAnchor = (n: unknown) => n instanceof Node && !!props.anchor?.contains(n)

let layer: Layer | null = null
let release: (() => void) | null = null
let ro: ResizeObserver | null = null

// 锚点所在的滚动容器（或整页）滚了，锚点挪走，直接收；capture 才抓得到内层滚动容器。
// 无关的容器滚动不算：浮层自己的内容、对话页消息区自动滚到底（输入框补全开着时会一直滚）都不该把它收掉。
// 按点落位（右键菜单）没有锚点元素可比，任何浮层之外的滚动都收。
// 滚动事件晚一帧才到：打开前刚把锚点滚进视口（键盘聚焦、点被裁掉一截的锚点）的那次滚动不算，锚点位置没变就不收。
let anchorAt: { left: number; top: number } | null = null
const anchorMoved = () => {
  const a = props.anchor?.getBoundingClientRect()
  return !a || !anchorAt || Math.abs(a.left - anchorAt.left) > 0.5 || Math.abs(a.top - anchorAt.top) > 0.5
}
function onScroll(e: Event) {
  const t = e.target
  if (inPanel(t)) return
  if (props.point || !(t instanceof Node) || (t.contains(props.anchor) && anchorMoved())) close()
}
// Tab 把焦点带出浮层就收；落到锚点本身不算（那是在点锚点，开关由它自己切，否则这里先收、紧跟着的点击又把它打开）。
// 只由最上面一层响应：浮层里再开一层浮层时，焦点进了上层，下面这层不能因此收掉。
function onFocusIn(e: FocusEvent) {
  if (!layer || !isTopLayer(layer)) return
  if (inPanel(e.target) || inAnchor(e.target)) return
  close()
}

function start() {
  layer = { inside: () => [panel.value, props.anchor], close }
  release = pushLayer(layer)
  const a = props.anchor?.getBoundingClientRect()
  anchorAt = a ? { left: a.left, top: a.top } : null
  window.addEventListener('scroll', onScroll, true)
  window.addEventListener('resize', close)
  document.addEventListener('focusin', onFocusIn, true)
  if (typeof ResizeObserver !== 'undefined' && panel.value) {
    ro = new ResizeObserver(schedule)
    ro.observe(panel.value)
    // 锚点自己变高变矮（输入框随输入长高）：浮层跟着重新落位。
    if (props.anchor && !props.point) ro.observe(props.anchor)
  }
}
function stop() {
  release?.()
  release = null
  layer = null
  window.removeEventListener('scroll', onScroll, true)
  window.removeEventListener('resize', close)
  document.removeEventListener('focusin', onFocusIn, true)
  ro?.disconnect()
  ro = null
  cancelAnimationFrame(frame)
}

const FOCUSABLE = 'button:not(:disabled), [href], input:not(:disabled), [tabindex]:not([tabindex="-1"])'
function focusIn() {
  const el = panel.value
  if (!el || props.initialFocus === 'none') return
  const sel = props.initialFocus === 'input' ? 'input:not([type=checkbox]):not(:disabled)' : FOCUSABLE
  const target = el.querySelector<HTMLElement>(sel) ?? (props.initialFocus === 'first' ? el : null)
  target?.focus({ preventScroll: true })
}

watch(
  () => props.open,
  async (open, was) => {
    if (open) {
      // 还在收回的半路又点开：已经量好、挂着，直接切回长出那一档，从当前位置反向。
      if (grow.value && mounted.value && placed.value) {
        start()
        shown.value = true
        return
      }
      placed.value = false
      mounted.value = true
      await nextTick()
      start()
      place()
      // 先让「收着」那一档落成样式，再切到长出，过渡才有起点。
      panel.value?.getBoundingClientRect()
      shown.value = true
      await nextTick()
      focusIn()
    } else {
      shown.value = false
      const active = document.activeElement
      const lost = !active || active === document.body || inPanel(active)
      stop()
      if (was && props.restoreFocus && lost) props.anchor?.focus({ preventScroll: true })
      if (!grow.value || !panel.value || !hasFade(panel.value)) mounted.value = false
    }
  },
  { immediate: true },
)

// 收回播完才摘；减少动态效果下也还有淡出，所以等的是透明度这一条。过渡时长为 0（或元素已不在）时当场摘，不靠计时器兜。
function hasFade(el: HTMLElement): boolean {
  const cs = getComputedStyle(el)
  const names = cs.transitionProperty.split(',').map((x) => x.trim())
  const durs = cs.transitionDuration.split(',').map((x) => parseFloat(x) || 0)
  const i = names.findIndex((n) => n === 'opacity' || n === 'all')
  return i >= 0 && (durs[i] ?? durs[0] ?? 0) > 0
}
function onTransitionEnd(e: TransitionEvent) {
  if (e.target !== panel.value || e.propertyName !== 'opacity') return
  if (!props.open && !shown.value) mounted.value = false
}

onBeforeUnmount(stop)
defineExpose({ place })
</script>

<template>
  <Teleport :to="host">
    <div
      v-if="grow ? mounted : open"
      ref="panel"
      class="ap"
      :class="{ placed, grow, shown }"
      :role="role"
      tabindex="-1"
      :aria-label="label || undefined"
      :data-testid="testid || undefined"
      :data-state="grow ? (shown ? 'open' : 'closing') : undefined"
      :style="{ left: `${pos.left}px`, top: `${pos.top}px`, '--ap-from': `${pos.from}px` }"
      @transitionend="onTransitionEnd"
    >
      <slot :close="close" />
    </div>
  </Teleport>
</template>

<style scoped>
/* 浮层总是从当前最上面那一层点开的（弹框、确认框、底部抽屉里都可能有下拉），所以压在它们之上；
   点外面就收（util/layerStack），不会和随后弹出的确认框叠在一起。 */
.ap {
  position: fixed;
  z-index: var(--z-popup);
  box-sizing: border-box;
  max-width: calc(100vw - 16px);
  max-height: calc(100vh - 16px);
  overflow: auto;
  /* 内边距写成变量：要让分节线通到浮层两边的内容（变更卡）按同一个值回抵，两边对不上就会多出滚动条。 */
  --ap-pad: 6px;
  padding: var(--ap-pad);
  color: var(--ink);
  text-align: left;
  font-weight: 400;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 12px;
  box-shadow: 0 16px 40px -16px rgba(var(--shadow-rgb), 0.45);
  outline: 0;
  /* 量完位置之前不画出来，免得先在左上角闪一下。 */
  visibility: hidden;
}
.ap.placed:not(.grow) {
  visibility: visible;
  animation: wb-rise 0.16s ease-out both;
}
/* grow：只动 transform / opacity / clip-path，不动高度，下面的内容不重排。
   收着：上移 4px、透明、只露出锚点那么高的一截；长出 200ms ease-out，收回 150ms ease-in 原路回去。
   展开后的裁切框向外放宽，阴影不被裁掉。收回途中不接收点击。 */
.ap.grow {
  transform-origin: top center;
  transform: translateY(-4px);
  opacity: 0;
  clip-path: inset(0 0 calc(100% - var(--ap-from, 0px)) 0 round 12px);
  pointer-events: none;
  transition: transform 0.15s ease-in, opacity 0.15s ease-in, clip-path 0.15s ease-in;
}
.ap.grow.placed { visibility: visible; }
.ap.grow.shown {
  transform: none;
  opacity: 1;
  clip-path: inset(-12px -40px -48px -40px round 12px);
  pointer-events: auto;
  transition: transform 0.2s ease-out, opacity 0.2s ease-out, clip-path 0.2s ease-out;
}
/* 减少动态效果：只留淡入淡出。全站在这时有一条「* { transition: none !important }」，这里要压过它才留得住这一条淡入淡出。 */
@media (prefers-reduced-motion: reduce) {
  .ap.placed:not(.grow) { animation: none; }
  .ap.grow, .ap.grow.shown { transform: none; clip-path: none; transition: opacity 0.15s ease !important; }
}
</style>
