<script setup lang="ts">
// 长路：每个主版本占一样长的一段，左旧右新；窄屏竖过来，往上是新的。修复版是两站之间的一串点，越密说明那段修得越多。
// 位置只看是第几站，日期晚到、补上更早的版本时，眼前这一段不动。路画在画布上，只画看得见的。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import DeliveryMark from './DeliveryMark.vue'
import { calm } from './home'
import { t } from './i18n'
import { monthsOf, spans, spoken, when, type Stop } from './journey'
import { narrow } from './narrow'

const props = defineProps<{ stops: Stop[]; /** 选中的主版本 */ main: string; /** 选中的那一版，可能是修复版 */ one: string }>()
const emit = defineEmits<{ pick: [id: string]; open: [version: string] }>()

const box = ref<HTMLElement>()
const paper = ref<HTMLCanvasElement>()
const size = ref({ w: 0, h: 0 })
const top = ref(0)
const up = computed(() => narrow.value)
const STEP = computed(() => (up.value ? 104 : 176))
const long = computed(() => (up.value ? size.value.h : size.value.w))
const pad = computed(() => Math.max(0, long.value / 2 - STEP.value / 2))
const extent = computed(() => pad.value * 2 + props.stops.length * STEP.value)
/** 第 u 站在长度方向上的位置；u 可以是小数，落在两站之间 */
const along = (u: number) => pad.value + (up.value ? props.stops.length - 0.5 - u : u + 0.5) * STEP.value
const index = (a: number) => (up.value ? props.stops.length - 0.5 - (a - pad.value) / STEP.value : (a - pad.value) / STEP.value - 0.5)
/** 从最后一站往回数，前面补上更早的版本时弯法不变 */
const across = (u: number) => { const k = u - props.stops.length; return up.value ? 52 + 16 * Math.sin(k * 1.1) : size.value.h * 0.46 + Math.min(74, size.value.h * 0.14) * Math.sin(k * 0.82) }
const spot = (u: number) => (up.value ? { left: `${across(u)}px`, top: `${along(u)}px` } : { left: `${along(u)}px`, top: `${across(u)}px` })

const lineNow = (s: Stop) => s.now || s.fixes.some((f) => f.now)
const now = computed(() => { const i = props.stops.findIndex(lineNow); return i >= 0 ? i : props.stops.map((s) => s.state).lastIndexOf('released') })
const shown = computed(() => {
  const a = index(top.value), b = index(top.value + long.value), lo = Math.floor(Math.min(a, b)) - 1, hi = Math.ceil(Math.max(a, b)) + 1
  return props.stops.map((s, i) => ({ s, i })).filter(({ s, i }) => (i >= lo && i <= hi) || s.id === props.main)
})
const months = computed(() => monthsOf(props.stops))
const dated = computed(() => props.stops.some((s) => s.date))
const reach = (from: number, to: number) => { const a = along(from - 0.5), b = along(to + 0.5); return up.value ? { top: `${Math.min(a, b)}px`, height: `${Math.abs(b - a)}px` } : { left: `${a}px`, width: `${b - a}px` } }
const near = (r: { from: number; to: number }) => { const a = index(top.value), b = index(top.value + long.value); return r.to + 1 >= Math.min(a, b) && r.from - 1 <= Math.max(a, b) }
const years = computed(() => (dated.value ? spans(months.value.map((m, i) => (m === 'next' ? 'next' : m === 'now' ? (months.value[i - 1]?.slice(0, 4) ?? '') : m.slice(0, 4)))).filter((r) => r.key) : []))
const posts = computed(() => (dated.value ? spans(months.value).filter((r) => r.key && r.key !== 'now' && r.key !== 'next') : []))

// ── 画路 ──
let grown = 1, frame = 0
const inks = new Map<string, string>()
const ink = (ctx: CanvasRenderingContext2D, name: string) => { if (!inks.has(name)) inks.set(name, mix(ctx, name)); return inks.get(name)! }
const mix = (ctx: CanvasRenderingContext2D, name: string) => { ctx.fillStyle = '#888888'; ctx.fillStyle = getComputedStyle(box.value!).getPropertyValue(name).trim(); return String(ctx.fillStyle).slice(0, 7) }
const alpha = (hex: string, a: number) => hex + Math.round(Math.max(0, Math.min(1, a)) * 255).toString(16).padStart(2, '0')
function draw() {
  frame = 0
  const el = paper.value, ctx = el?.getContext('2d'), { w, h } = size.value
  if (!el || !ctx || !w || !props.stops.length) return
  const dpr = devicePixelRatio || 1
  if (el.width !== Math.round(w * dpr) || el.height !== Math.round(h * dpr)) { el.width = Math.round(w * dpr); el.height = Math.round(h * dpr) }
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
  ctx.clearRect(0, 0, w, h)
  const at = (u: number): [number, number] => { const a = along(u) - top.value; return up.value ? [across(u), a] : [a, across(u)] }
  const ends = [index(top.value - 40), index(top.value + long.value + 40)]
  const from = Math.max(-0.62, Math.min(...ends)), to = Math.min(props.stops.length - 0.4, Math.max(...ends))
  const line = (a: number, b: number) => { ctx.beginPath(); for (let u = a; u < b; u += 0.04) ctx.lineTo(...at(u)); ctx.lineTo(...at(b)) }
  const main = ink(ctx, '--k-accent-solid'), soft = ink(ctx, '--k-text-3'), back = ink(ctx, '--k-surface'), edge = ink(ctx, '--k-line')
  const end = from + (Math.min(now.value, to) - from) * grown
  // 越往前越淡，路的起点从无到有
  const lit = (u: number) => Math.max(0.34, 1 - (now.value - u) * 0.085) * Math.min(1, Math.max(0, (u + 0.62) / 0.5))
  if (end > from) {
    const shade = (k: number) => { const g = ctx.createLinearGradient(...at(from), ...at(end)); for (let i = 0; i <= 8; i++) g.addColorStop(i / 8, alpha(main, lit(from + ((end - from) * i) / 8) * k)); return g }
    ctx.lineCap = 'round'
    ctx.lineJoin = 'round'
    for (const [wide, k] of [[30, 0.05], [18, 0.08], [3, 0.9]]) { ctx.lineWidth = wide; ctx.strokeStyle = shade(k); line(from, end); ctx.stroke() }
  }
  if (to > now.value && grown === 1) {
    ctx.lineWidth = 2
    ctx.strokeStyle = edge
    ctx.setLineDash([3, 8])
    line(Math.max(from, now.value), to)
    ctx.stroke()
    ctx.setLineDash([])
  }
  if (now.value >= from - 1 && now.value <= to + 1 && grown === 1) {
    const [x, y] = at(now.value), g = ctx.createRadialGradient(x, y, 0, x, y, up.value ? 76 : 150)
    g.addColorStop(0, alpha(main, 0.24)); g.addColorStop(0.45, alpha(main, 0.08)); g.addColorStop(1, alpha(main, 0))
    ctx.fillStyle = g
    ctx.fillRect(0, 0, w, h)
  }
  for (const { s, i } of shown.value) for (const b of beads(s, i)) {
    if (b.u > end && grown < 1) continue
    const [x, y] = at(b.u), on = b.f.id === props.one
    ctx.beginPath()
    ctx.arc(x, y, on ? 6 : b.r, 0, 7)
    ctx.fillStyle = on ? main : back
    ctx.fill()
    ctx.lineWidth = on ? 3 : 1.5
    ctx.strokeStyle = on ? back : b.f.state === 'released' ? alpha(main, Math.max(0.5, lit(b.u))) : soft
    ctx.stroke()
  }
}
/** 两站之间那串点：留出两头的环，中间匀开 */
function beads(s: Stop, i: number) {
  const gap = up.value ? 0.26 : 0.17, room = (1 - gap * 2) * STEP.value, most = Math.floor(room / 5)
  const list = s.fixes.length > most ? Array.from({ length: most }, (_, k) => s.fixes[Math.round((k * (s.fixes.length - 1)) / (most - 1))]) : s.fixes
  const each = Math.min(14, room / Math.max(1, list.length))
  return list.map((f, k) => ({ f, u: i + gap + ((k + 0.5) * each) / STEP.value, r: Math.min(3.6, Math.max(1.8, each / 2 - 0.7)) }))
}
const redraw = () => { if (!frame) frame = requestAnimationFrame(draw) }
function grow() {
  grown = 1
  if (calm() || document.hidden) return
  grown = 0
  const start = performance.now()
  const tick = (time: number) => { const p = Math.min(1, (time - start) / 1100); grown = 1 - (1 - p) ** 3; draw(); if (p < 1 && box.value) requestAnimationFrame(tick); else grown = 1 }
  requestAnimationFrame(tick)
}
const first = ref(true)
/** 站点跟着路一个个亮起来 */
const late = (i: number) => { const from = Math.max(0, now.value - (long.value / STEP.value) * 0.7); return i > now.value ? 1000 : Math.max(0, 1 - (1 - (i - from) / Math.max(1, now.value - from)) ** 0.4) * 850 }

// ── 滚动、拖动 ──
/** 当前版本放在偏右（窄屏偏上）的地方，多露出走过来的那一段 */
const share = (i: number) => (i !== now.value || props.stops.length < 4 ? 0.5 : up.value ? 0.3 : 0.7)
const seek = (a: number, smooth = false, part = 0.5) => { const to = a - long.value * part; box.value?.scrollTo({ [up.value ? 'top' : 'left']: to, behavior: smooth && !calm() ? 'smooth' : 'instant' }) }
const chosen = computed(() => props.stops.findIndex((s) => s.id === props.main))
const read = () => { const el = box.value; if (el) top.value = up.value ? el.scrollTop : el.scrollLeft; redraw() }
function wheel(e: WheelEvent) {
  if (up.value || Math.abs(e.deltaX) >= Math.abs(e.deltaY) || e.ctrlKey) return
  e.preventDefault()
  box.value!.scrollLeft += e.deltaY * (e.deltaMode ? 32 : 1)
}
let held: { x: number; left: number } | undefined, moved = false
function down(e: PointerEvent) { moved = false; if (e.pointerType === 'mouse' && e.button === 0 && !up.value) held = { x: e.clientX, left: box.value!.scrollLeft } }
function drag(e: PointerEvent) {
  if (!held) return
  if (Math.abs(e.clientX - held.x) > 4) moved = true
  if (moved) box.value!.scrollLeft = held.left - (e.clientX - held.x)
}
const drop = () => { held = undefined }
function hit(e: MouseEvent) {
  if (moved) { e.preventDefault(); e.stopPropagation(); moved = false; return }
  if ((e.target as Element).closest('[data-stop]')) return
  const r = box.value!.getBoundingClientRect(), u = index((up.value ? e.clientY - r.top : e.clientX - r.left) + top.value)
  const off = Math.abs(across(u) - (up.value ? e.clientX - r.left : e.clientY - r.top)), i = Math.floor(u), s = props.stops[i]
  if (!s || off > 16) return
  const near = beads(s, i).map((b) => ({ id: b.f.id, d: Math.abs(b.u - u) * STEP.value })).sort((a, b) => a.d - b.d)[0]
  if (near && near.d < 14) emit('pick', near.id)
}
function key(e: KeyboardEvent) {
  const n = props.stops.length, i = chosen.value
  const to = { ArrowRight: i + 1, ArrowUp: i + 1, ArrowLeft: i - 1, ArrowDown: i - 1, Home: 0, End: n - 1 }[e.key]
  if (e.key === 'Enter') emit('open', props.stops[i]?.version)
  else if (to === undefined) return
  else if (props.stops[to]) emit('pick', props.stops[to].id)
  e.preventDefault()
}
const away = computed(() => { const a = along(now.value) - top.value; return now.value < 0 || !long.value || (a > -20 && a < long.value + 20) ? '' : a < 0 ? 'before' : 'after' })
const focus = () => box.value?.focus({ preventScroll: true })
defineExpose({ focus })

let ro: ResizeObserver | undefined, mo: MutationObserver | undefined
function measure() {
  const el = box.value
  if (el) size.value = { w: el.clientWidth, h: el.clientHeight }
}
onMounted(async () => {
  measure()
  await nextTick()
  seek(along(Math.max(0, chosen.value)), false, share(chosen.value))
  read()
  grow()
  setTimeout(() => { first.value = false }, 1600)
  ro = new ResizeObserver(async () => {
    const u = index(top.value + long.value / 2)
    measure()
    await nextTick()
    seek(along(u))
    read()
  })
  ro.observe(box.value!)
  mo = new MutationObserver(() => { inks.clear(); redraw() })
  mo.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme', 'style'] })
  box.value!.addEventListener('wheel', wheel, { passive: false })
})
onBeforeUnmount(() => { ro?.disconnect(); mo?.disconnect(); cancelAnimationFrame(frame) })
// 清单变了（补上更早的版本、显示放弃的）：以选中的一站为准，它在屏幕上的位置不变
watch(() => props.stops, (next, was) => {
  const id = was.some((s) => s.id === props.main) && next.some((s) => s.id === props.main) ? props.main : next.find((s) => was.some((x) => x.id === s.id))?.id
  const a = was.findIndex((s) => s.id === id), b = next.findIndex((s) => s.id === id)
  const shift = up.value ? next.length - b - (was.length - a) : b - a
  if (box.value && shift) { box.value[up.value ? 'scrollTop' : 'scrollLeft'] = top.value + shift * STEP.value; read() }
  redraw()
}, { flush: 'post' })
watch(() => props.main, async () => {
  await nextTick()
  const a = along(chosen.value) - top.value
  if (chosen.value >= 0 && (a < STEP.value * 0.6 || a > long.value - STEP.value * 0.6)) seek(along(chosen.value), true)
})
watch(() => props.one, redraw)
</script>

<template>
  <div class="ro" :class="{ 'is-up': up, 'is-first': first }">
    <div ref="box" class="ro-box" role="listbox" tabindex="0" :aria-orientation="up ? 'vertical' : 'horizontal'" :aria-label="t('delivery.journey')" :aria-activedescendant="`stop-${main}`" data-testid="journey-scroll" @scroll.passive="read" @pointerdown="down" @pointermove="drag" @pointerup="drop" @pointerleave="drop" @click.capture="hit" @keydown="key">
      <div class="ro-long" :style="up ? { height: `${extent}px` } : { width: `${extent}px` }">
        <div v-for="y in years.filter(near)" :key="`${y.key}@${y.from}`" class="ro-year" :data-key="y.key" :style="reach(y.from, y.to)" aria-hidden="true"><b>{{ y.key === 'next' ? t('delivery.journey.next') : y.key }}</b></div>
        <div v-for="m in posts.filter(near)" :key="`${m.key}@${m.from}`" class="ro-month" :style="{ ...reach(m.from, m.from), ...(up ? {} : { height: `${size.h - across(m.from - 0.5) - 14}px` }) }" aria-hidden="true"><span>{{ when(`${m.key}-01`, 'month') }}</span></div>
        <canvas ref="paper" aria-hidden="true"></canvas>
        <div v-for="{ s, i } in shown" :id="`stop-${s.id}`" :key="s.id" class="ro-stop" role="option" data-stop :data-id="s.id" :data-state="s.state" :class="{ 'is-on': s.id === main, 'is-now': lineNow(s) }" :style="{ ...spot(i), '--late': `${first ? late(i) : 0}ms` }" :aria-selected="s.id === main" :aria-setsize="stops.length" :aria-posinset="i + 1" :aria-label="spoken(s)" data-testid="journey-main" @click="emit('pick', s.id)">
          <DeliveryMark :stop="s" />
          <span class="ro-say"><b>{{ s.version }}</b><small>{{ s.short }}</small><time v-if="s.date">{{ when(s.date, 'day') }}</time></span>
        </div>
      </div>
    </div>
    <button v-if="away" type="button" class="ro-back" :data-at="away" data-testid="journey-now" @click="seek(along(now), true, share(now))">{{ t('delivery.journey.toNow') }}</button>
  </div>
</template>

<style scoped>
.ro { position: relative; flex: 1 1 0; display: flex; min-height: 0; overflow: hidden; }
.ro-box { flex: 1 1 0; min-width: 0; overflow: auto hidden; scrollbar-width: none; cursor: grab; outline: none; user-select: none; }
.ro-box:active { cursor: grabbing; }
.ro-box::-webkit-scrollbar { display: none; }
.ro:not(.is-up) .ro-box { -webkit-mask: linear-gradient(90deg, transparent, #000 56px calc(100% - 56px), transparent); mask: linear-gradient(90deg, transparent, #000 56px calc(100% - 56px), transparent); }
.ro-long { position: relative; height: 100%; overflow: clip; }
canvas { position: sticky; left: 0; top: 0; z-index: 1; display: block; width: v-bind("`${size.w}px`"); height: v-bind("`${size.h}px`"); pointer-events: none; }
.ro-year { position: absolute; top: 0; bottom: 0; pointer-events: none; }
.ro-year + .ro-year { border-left: 1px solid var(--k-line); }
.ro-year b { position: sticky; left: 40px; display: inline-block; margin: 10px 28px 0; color: var(--k-text); font-size: clamp(56px, 11vh, 104px); font-weight: 700; line-height: 1.1; letter-spacing: -.02em; opacity: .07; white-space: nowrap; font-variant-numeric: tabular-nums; }
.ro-year[data-key='next'] { border-left: 0; }
.ro-year[data-key='next'] b { display: none; }
.ro-month { position: absolute; bottom: 0; pointer-events: none; color: var(--k-text-3); font-size: 12.5px; }
.ro-month::before { content: ''; position: absolute; left: 0; top: 0; bottom: 10px; width: 1px; background: linear-gradient(transparent, var(--k-line) 30%, var(--k-text-3)); }
.ro-month span { position: absolute; left: 9px; bottom: 8px; white-space: nowrap; line-height: 20px; }
.ro-stop { position: absolute; z-index: 2; width: 0; height: 0; cursor: pointer; }
.ro-stop .dm { --dm: 32px; position: absolute; left: calc(var(--dm) / -2); top: calc(var(--dm) / -2); box-shadow: 0 0 0 5px var(--k-surface); transition: box-shadow .16s, transform .16s; }
.ro-stop.is-now .dm { --dm: 52px; }
.ro-stop:hover .dm { transform: scale(1.08); }
.ro-stop.is-on .dm { box-shadow: 0 0 0 5px var(--k-surface), 0 0 0 7.5px var(--k-accent-solid); }
.ro-box:focus-visible .is-on .dm { box-shadow: 0 0 0 5px var(--k-surface), 0 0 0 9px var(--k-accent-solid), 0 0 0 14px var(--k-ring); }
.ro-say { position: absolute; left: -80px; top: 30px; display: flex; flex-direction: column; align-items: center; width: 160px; text-align: center; }
.is-now .ro-say { top: 40px; }
.ro-say b { font-size: 14px; font-weight: 600; line-height: 21px; font-variant-numeric: tabular-nums; }
.is-now .ro-say b { font-size: 17px; font-weight: 650; line-height: 24px; }
.ro-say small { display: -webkit-box; overflow: hidden; color: var(--k-text-2); font-size: 12.5px; line-height: 18px; text-wrap: balance; overflow-wrap: anywhere; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.ro-say time { color: var(--k-text-3); font-size: 12px; line-height: 19px; }
[data-state='planned'] :is(b, small) { color: var(--k-text-3); font-weight: 500; }
[data-state='abandoned'] :is(b, small) { color: var(--k-text-3); font-weight: 400; text-decoration: line-through; }
.ro-back { position: absolute; top: 14px; z-index: 3; height: 30px; padding: 0 14px; border: var(--k-bw) solid var(--k-line); border-radius: 15px; background: var(--k-surface); box-shadow: var(--k-shadow-sm); color: var(--k-accent); font-size: 12.5px; cursor: pointer; }
.ro-back[data-at='after'] { right: 20px; }
.ro-back[data-at='before'] { left: 20px; }
.is-first .ro-stop { animation: ro-lit .42s ease-out var(--late) backwards; }
.is-first :is(.ro-year, .ro-month) { animation: ro-lit .9s ease-out .2s backwards; }
@keyframes ro-lit { from { opacity: 0; } }
/* 窄屏：路竖着走，往上是新的 */
.is-up .ro-box { overflow: hidden auto; cursor: auto; user-select: auto; }
.is-up .ro-long { height: auto; }
.is-up .ro-year { inset-inline: 0; bottom: auto; text-align: right; }
.is-up .ro-year + .ro-year { border-top: 0; border-left: 0; }
.is-up .ro-year b { top: 8px; left: auto; margin: 6px 58px 0; font-size: 46px; }
.is-up .ro-month { right: 14px; bottom: auto; }
.is-up .ro-month::before { display: none; }
.is-up .ro-month span { position: absolute; left: auto; right: 0; top: calc(50% - 10px); bottom: auto; }
.is-up .ro-stop .dm { --dm: 28px; }
.is-up .ro-stop.is-now .dm { --dm: 40px; }
.is-up .ro-say { left: 34px; top: -22px; align-items: flex-start; width: calc(100vw - 168px); text-align: left; }
.is-up .is-now .ro-say { left: 42px; top: -24px; }
.is-up .ro-say small { text-wrap: wrap; }
.is-up .ro-back { top: auto; right: 14px; bottom: 12px; left: auto; }
</style>
