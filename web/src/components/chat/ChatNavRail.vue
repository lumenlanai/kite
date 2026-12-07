<script setup lang="ts">
// 对话页右侧的刻度条（设计，返工 1 按用户评审重做浮层）：每根刻度是用户本人的一句话，纵向位置按两句之间的对话长度
// 等比例摆放（不是均匀分布）。平时只显刻度、不显文字；鼠标移上去（或键盘聚焦）120ms 内展开浮层，移开 150ms 后收回。
// 浮层只放鼠标附近的一段（最多 VISIBLE 行）：指着的那一行正对它的刻度，挤在一起的其余各行向上下让开，并用细引线连回各自的刻度。
// 浮层上滚轮 / 触控板 / 上下键把这一段往上或往下挪；上面、下面还有时各出一个淡色小箭头。没有原生滚动条。
// 刻度贴着正文栏右边，浮层一律向左（朝正文）弹出（返工 2）：右边缘紧靠刻度条、文字右对齐贴向刻度，不压到右侧的面板。
// 全部在 .chv-gutter 里绝对定位（与刻度同一坐标系：.cnr 的左上角），不推动正文排版。点刻度或标签交给对话页跳转（emit go）。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { spreadLabels, tickPositions, type NavTick } from '../../util/chatNav'

const props = defineProps<{
  ticks: NavTick[]
  total: number
  /** 在可视区里的发言（id）：刻度与标签用强调色。 */
  active: Set<string>
  /** 正在跳过去的那一条（seq）：刻度强调并呼吸。 */
  jumping?: number
}>()
const emit = defineEmits<{ go: [seq: number, id: string] }>()

/** 轨道上下内缩。 */
const INSET = 8
/** 浮层里一行占的高度（标签 24 高 + 上下各 3 的空）。 */
const ROW = 30
const LABEL_H = 24
/** 浮层最多同时放几行。 */
const VISIBLE = 8
/** 浮层上下内边距（放「上面 / 下面还有」的小箭头）。 */
const PAD_Y = 16
const OPEN_MS = 120
const CLOSE_MS = 150
// 轨道与刻度的横向位置（.cnr 坐标）：轨道 left 6、宽 20；画出来的短横线在 11–21。
const TRACK_LEFT = 6
const TICK_X0 = 11
/** 浮层右边缘到刻度条左边缘的空隙。 */
const CARD_GAP = 2
/** 浮层左右内边距（标签列到浮层边）。 */
const CARD_PAD = 10
const LABEL_MAX = 208
const LABEL_MIN = 120

const root = ref<HTMLElement | null>(null)
/** w / h：刻度条（右侧空白）的宽高；colLeft：正文栏左缘在刻度条坐标里的横坐标（量不到时不限制）。 */
const size = ref({ w: 0, h: 0, colLeft: -Infinity })
let ro: ResizeObserver | null = null
function measure() {
  const el = root.value
  if (!el) return
  const col = el.closest('.chv-body')?.querySelector('.chv-scroll .chv-col')?.getBoundingClientRect()
  const colLeft = col && col.width > 0 ? col.left - el.getBoundingClientRect().left : -Infinity
  size.value = { w: el.clientWidth, h: el.clientHeight, colLeft }
}

const n = computed(() => props.ticks.length)
const ys = computed(() => tickPositions(props.ticks.map((t) => t.off), props.total, Math.max(0, size.value.h - INSET * 2)))
/** 刻度短横线的竖直中线。 */
const centerOf = (i: number) => ys.value[i]! + 1
const rows = computed(() => Math.max(1, Math.min(VISIBLE, Math.floor((size.value.h - PAD_Y * 2) / ROW))))

// 浮层里放第 start 条起的 rows 条（刻度变少时夹回范围内）。
function clampStart(s: number) {
  return Math.max(0, Math.min(s, n.value - rows.value))
}
const want = ref(0)
const start = computed({ get: () => clampStart(want.value), set: (v: number) => (want.value = clampStart(v)) })
const end = computed(() => Math.min(n.value, start.value + rows.value))
/** 浮层里行中线能放的上下界（.cnr 坐标）。 */
const lo = () => PAD_Y + ROW / 2
const hi = () => size.value.h - PAD_Y - ROW / 2
// 以第 i 条为准排这一段：尽量让它居中，但它上面 / 下面放的行数不超过它到上下界之间放得下的行数，
// 这样靠近顶端或底端时它仍能正对自己的刻度（不会被上面那几行顶下去）。
function centerOn(i: number) {
  const c = centerOf(i)
  const r = rows.value
  const maxAbove = Math.max(0, Math.floor((c - lo()) / ROW + 1e-6))
  const maxBelow = Math.max(0, Math.floor((hi() - c) / ROW + 1e-6))
  const above = Math.min(Math.max(Math.floor(r / 2), r - 1 - maxBelow), maxAbove)
  start.value = i - above
}
function reveal(i: number) {
  if (i < start.value) start.value = i
  else if (i >= end.value) start.value = i - rows.value + 1
  if (!fits(i)) centerOn(i)
}
/** 第 i 条在这一段里、且它上面 / 下面的行都放得下（它能正对自己的刻度）。 */
function fits(i: number) {
  if (i < start.value || i >= end.value) return false
  const c = centerOf(i)
  return c >= lo() + (i - start.value) * ROW - 0.5 && c <= hi() - (end.value - 1 - i) * ROW + 0.5
}

// 横向：浮层在刻度条左边，右边缘离刻度条左边缘 CARD_GAP；标签列宽 LABEL_MAX，左边不越过正文栏左缘（正文栏再窄也留 LABEL_MIN）。
const geom = computed(() => {
  const cardRight = TRACK_LEFT - CARD_GAP
  const colRight = cardRight - CARD_PAD
  const room = colRight - (size.value.colLeft + CARD_PAD)
  const colW = Math.max(LABEL_MIN, Math.min(LABEL_MAX, room))
  const colLeft = colRight - colW
  return { colLeft, colW, colRight, cardLeft: colLeft - CARD_PAD, cardRight }
})

// 这一段每行的中线：理想位置是各自刻度的中线。指针（或键盘）所在那一行正对它的刻度，挤在一起的其余各行向上下让开；
// 没有指着哪一行时（滚轮挪走了）成组居中让开（I5.4 单行、互不重叠）。
const shown = computed(() => {
  const idx: number[] = []
  for (let i = start.value; i < end.value; i++) idx.push(i)
  const a = anchor.value - start.value
  const centers = spreadLabels(idx.map(centerOf), ROW, lo(), hi(), a >= 0 && a < idx.length ? a : undefined)
  const g = geom.value
  return idx.map((i, k) => {
    const c = centers[k]!
    const t = centerOf(i)
    // 引线：从刻度的左端，连到标签（文字右对齐）的右端。
    const ax = TICK_X0 - 2
    const bx = g.colRight
    const dx = bx - ax
    const dy = c - t
    return { i, tick: props.ticks[i]!, c, t, lead: { x: ax, y: t, len: Math.hypot(dx, dy), deg: (Math.atan2(dy, dx) * 180) / Math.PI } }
  })
})
const card = computed(() => {
  const s = shown.value
  if (!s.length) return { top: 0, height: 0 }
  const top = s[0]!.c - ROW / 2 - PAD_Y
  return { top, height: s[s.length - 1]!.c + ROW / 2 + PAD_Y - top }
})

const open = ref(false)
const hover = ref(-1)
/** 这一段以哪一行为准（下标）：只跟刻度条上的指针和键盘走；指针移到标签上时不变，免得标签在指针下来回挪。 */
const anchor = ref(-1)
let timer: ReturnType<typeof setTimeout> | null = null
function later(v: boolean, ms: number) {
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => {
    timer = null
    open.value = v
  }, ms)
}
function cancel() {
  if (timer) clearTimeout(timer)
  timer = null
}
function enter() {
  if (open.value) return cancel()
  later(true, OPEN_MS)
}
function leave() {
  hover.value = -1
  anchor.value = -1
  later(false, CLOSE_MS)
}
/** 离指针最近的那根刻度。 */
function nearest(y: number): number {
  let best = -1
  let d = Infinity
  for (let i = 0; i < n.value; i++) {
    const e = Math.abs(centerOf(i) - y)
    if (e < d) {
      d = e
      best = i
    }
  }
  return best
}
// 指针在刻度上移动：这一段跟着指针走，离指针最近的那根和它的标签一起高亮。
function onTrackMove(e: MouseEvent) {
  const top = root.value?.getBoundingClientRect().top ?? 0
  const i = nearest(e.clientY - top)
  if (i < 0) return
  hover.value = i
  anchor.value = i
  // 指针还在这一段中间时不动（免得一挪就整段滑）；碰到边上那一条才把这一段挪过去、以它为中心。
  if (!open.value || i <= start.value || i >= end.value - 1 || !fits(i)) centerOn(i)
}
function onTrackEnter(e: MouseEvent) {
  onTrackMove(e)
  enter()
}

// 浮层上的滚轮 / 触控板：累计到一行高就挪一行；按行 / 按页的滚动换算成像素。浮层自己消费，不转发给对话流。
let acc = 0
function onWheel(e: WheelEvent) {
  const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaMode === 2 ? e.deltaY * size.value.h : e.deltaY
  acc += dy
  while (Math.abs(acc) >= ROW) {
    const step = Math.sign(acc)
    start.value = start.value + step
    acc -= step * ROW
  }
}

// 键盘：刻度是按钮，Tab 进来就展开；上下键在刻度之间移动（这一段跟着走），Home / End 到头尾，回车跳过去。
const tickEls: HTMLElement[] = []
function focusTick(i: number) {
  const j = Math.max(0, Math.min(n.value - 1, i))
  reveal(j)
  hover.value = j
  anchor.value = j
  tickEls[j]?.focus()
}
function onKey(e: KeyboardEvent) {
  const cur = hover.value >= 0 ? hover.value : start.value
  const to = e.key === 'ArrowDown' ? cur + 1 : e.key === 'ArrowUp' ? cur - 1 : e.key === 'Home' ? 0 : e.key === 'End' ? n.value - 1 : null
  if (to === null) return
  e.preventDefault()
  focusTick(to)
}
function onTickFocus(i: number) {
  cancel()
  open.value = true
  hover.value = i
  anchor.value = i
  reveal(i)
}
function focusOut(e: FocusEvent) {
  if (root.value && e.relatedTarget instanceof Node && root.value.contains(e.relatedTarget)) return
  leave()
}

function go(i: number) {
  const t = props.ticks[i]
  if (t) emit('go', t.seq, t.id)
}

onMounted(() => {
  measure()
  // 还没指过的时候，这一段放在可视区那几句附近（没有就放在最后）。
  const a = props.ticks.findIndex((t) => props.active.has(t.id))
  centerOn(a >= 0 ? a : n.value - 1)
  if (root.value && typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(measure)
    ro.observe(root.value)
  }
})
onBeforeUnmount(() => {
  ro?.disconnect()
  if (timer) clearTimeout(timer)
})
</script>

<template>
  <div ref="root" class="cnr" data-testid="chat-nav-rail" :data-open="open" @mouseleave="leave" @keydown="onKey">
    <Transition name="cnr-card">
      <div
        v-if="open && shown.length"
        class="cnr-card"
        data-testid="chat-nav-panel"
        data-nav-scrollable
        :data-start="start"
        :data-end="end"
        :style="{ left: `${geom.cardLeft}px`, width: `${geom.cardRight - geom.cardLeft}px`, top: `${card.top}px`, height: `${card.height}px` }"
        @mouseenter="enter"
        @wheel.prevent="onWheel"
      >
        <img v-if="start > 0" class="cnr-more up" data-testid="chat-nav-more-up" src="/icons/chat/nav-more-up.svg" alt="" aria-hidden="true" :style="{ left: `${geom.colLeft - geom.cardLeft + geom.colW / 2 - 6}px` }">
        <img v-if="end < n" class="cnr-more down" data-testid="chat-nav-more-down" src="/icons/chat/nav-more-down.svg" alt="" aria-hidden="true" :style="{ left: `${geom.colLeft - geom.cardLeft + geom.colW / 2 - 6}px` }">
      </div>
    </Transition>
    <template v-if="open">
      <i
        v-for="s in shown"
        :key="`l:${s.tick.id}`"
        class="cnr-lead"
        :class="{ on: active.has(s.tick.id), hot: hover === s.i }"
        data-testid="chat-nav-leader"
        :data-id="s.tick.id"
        :style="{ left: `${s.lead.x}px`, top: `${s.lead.y}px`, width: `${s.lead.len}px`, transform: `rotate(${s.lead.deg}deg)` }"
        aria-hidden="true"
      ></i>
      <div
        v-for="s in shown"
        :key="s.tick.id"
        class="cnr-label"
        :class="{ on: active.has(s.tick.id), hot: hover === s.i }"
        data-testid="chat-nav-label"
        :data-id="s.tick.id"
        data-nav-scrollable
        :style="{ top: `${s.c - LABEL_H / 2}px`, left: `${geom.colLeft}px`, width: `${geom.colW}px` }"
        @mouseenter="hover = s.i"
        @wheel.prevent="onWheel"
        @click="go(s.i)"
      >
        <span>{{ s.tick.text }}</span>
      </div>
    </template>
    <div class="cnr-track" @mouseenter="onTrackEnter" @mousemove="onTrackMove" @focusout="focusOut">
      <button
        v-for="(t, i) in ticks"
        :key="t.id"
        :ref="(el) => (tickEls[i] = el as HTMLElement)"
        type="button"
        class="cnr-tick"
        :class="{ on: active.has(t.id), hot: hover === i, jumping: jumping === t.seq }"
        data-testid="chat-nav-tick"
        :data-id="t.id"
        :data-seq="t.seq"
        :aria-label="t.text"
        :style="{ top: `${ys[i]! - 4}px` }"
        @focus="onTickFocus(i)"
        @click="go(i)"
      >
        <i aria-hidden="true"></i>
      </button>
    </div>
  </div>
</template>

<style scoped>
.cnr { position: absolute; inset: 0; pointer-events: none; }
.cnr-track { position: absolute; top: 0; bottom: 0; left: 6px; width: 20px; z-index: 3; pointer-events: auto; }
/* 每根刻度的命中区 20×10，画出来的是 10×2 的短横线。 */
.cnr-tick { position: absolute; left: 0; width: 20px; height: 10px; padding: 0; border: 0; background: none; cursor: pointer; }
.cnr-tick i { position: absolute; left: 5px; top: 4px; width: 10px; height: 2px; border-radius: 1px; background: var(--ink-faint); transition: width .14s ease, left .14s ease, background-color .14s ease; }
.cnr-tick.on i { background: var(--azure); }
.cnr-tick.hot i { width: 14px; left: 3px; background: var(--ink-2); }
.cnr-tick.on.hot i { background: var(--azure); }
.cnr-tick:focus-visible { outline: 2px solid var(--azure); outline-offset: -1px; border-radius: 2px; }
.cnr-tick.jumping i { background: var(--azure); width: 14px; left: 3px; animation: cnr-breathe 1.2s ease-in-out infinite; }
@keyframes cnr-breathe { 50% { opacity: .35; } }

/* 浮层：与云鸢弹出层（AnchoredPopover）同一套底色 / 边框 / 圆角 / 阴影（--shadow-rgb 随主题切换）；位置随这一段平滑移动。 */
.cnr-card {
  position: absolute; z-index: 1; box-sizing: border-box; pointer-events: auto;
  border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2);
  box-shadow: 0 16px 40px -16px rgba(var(--shadow-rgb), 0.45);
  transition: top .16s cubic-bezier(.2, .7, .2, 1), height .16s cubic-bezier(.2, .7, .2, 1);
}
.cnr-card-enter-active { transition: opacity .14s ease-out, transform .14s cubic-bezier(.2, .7, .2, 1); }
.cnr-card-leave-active { transition: opacity .1s ease-in; }
.cnr-card-enter-from { opacity: 0; transform: translateX(4px); }
.cnr-card-leave-to { opacity: 0; }
/* 上面 / 下面还有：淡色小箭头（独立 SVG 文件，中灰描边，明暗主题下都偏淡）。 */
.cnr-more { position: absolute; width: 12px; height: 12px; opacity: .75; pointer-events: none; user-select: none; }
.cnr-more.up { top: 3px; }
.cnr-more.down { bottom: 3px; }

/* 引线：刻度到标签的一根细线，挤开时斜着连回去；与刻度、标签同时高亮。 */
.cnr-lead {
  position: absolute; z-index: 2; height: 1px; margin-top: -0.5px; transform-origin: 0 50%;
  background: var(--line); transition: top .16s cubic-bezier(.2, .7, .2, 1), width .16s cubic-bezier(.2, .7, .2, 1), transform .16s cubic-bezier(.2, .7, .2, 1), background-color .14s ease;
  animation: cnr-in .16s ease-out both;
}
.cnr-lead.on { background: var(--azure-wash, var(--line)); }
.cnr-lead.hot { background: var(--ink-faint); }

/* 标签：单行摘要、超出省略；行高 24，行与行之间至少空 6；字号与悬停底色同弹出菜单（PopupMenu）的条目。 */
.cnr-label {
  position: absolute; z-index: 2; box-sizing: border-box; height: 24px; padding: 0 8px; border-radius: 6px; pointer-events: auto;
  font-size: 12.5px; line-height: 24px; color: var(--ink-2); cursor: pointer;
  transition: top .16s cubic-bezier(.2, .7, .2, 1), background-color .14s ease, color .14s ease;
  animation: cnr-in .16s ease-out both;
}
.cnr-label { text-align: right; }
.cnr-label span { display: block; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; }
.cnr-label.on { color: var(--azure-ink); }
.cnr-label.hot { color: var(--ink); background: var(--paper-3); }
@keyframes cnr-in { from { opacity: 0; } }

@media (prefers-reduced-motion: reduce) {
  .cnr-tick i, .cnr-card, .cnr-lead, .cnr-label { transition: none; animation: none; }
  .cnr-tick.jumping i { animation: none; }
  .cnr-card-enter-active, .cnr-card-leave-active { transition: none; }
}
</style>
