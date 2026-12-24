<script setup lang="ts">
// 编年：新的在上，左边是年和月，右边一版一行；修复版收成一行，点开才逐个列出。每一行的高度固定，只画看得见的。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import DeliveryMark from './DeliveryMark.vue'
import { calm } from './home'
import down from './icons/down.svg'
import { iconSrc } from './icon'
import { t } from './i18n'
import { monthsOf, spans, spoken, when, type Stop } from './journey'
import { narrow } from './narrow'

const props = defineProps<{ stops: Stop[]; main: string; one: string }>()
const emit = defineEmits<{ pick: [id: string]; open: [version: string] }>()
interface Row { key: string; kind: 'main' | 'more' | 'fix'; s: Stop; i: number; y: number; h: number }
const box = ref<HTMLElement>()
const size = ref(0)
const slim = ref(false)
const top = ref(0)
const open = ref(new Set(props.one !== props.main ? [props.main] : []))
const rows = computed(() => {
  const out: Row[] = []
  let y = 10
  const put = (kind: Row['kind'], s: Stop, i: number, h: number) => { out.push({ key: kind + s.id, kind, s, i, y, h }); y += h }
  for (let i = props.stops.length - 1; i >= 0; i--) {
    const s = props.stops[i]
    put('main', s, i, 60)
    if (s.fixes.length) put('more', s, i, 34)
    if (open.value.has(s.id)) for (const f of [...s.fixes].reverse()) put('fix', f, i, 38)
  }
  return out
})
const all = computed(() => (rows.value.length ? rows.value[rows.value.length - 1].y + rows.value[rows.value.length - 1].h + 24 : 0))
const shown = computed(() => rows.value.filter((r) => (r.y + r.h > top.value - 200 && r.y < top.value + size.value + 200) || (r.kind !== 'more' && r.s.id === props.one)))
const dated = computed(() => props.stops.some((s) => s.date))
const months = computed(() => monthsOf(props.stops))
const groups = computed(() => {
  const mains = rows.value.filter((r) => r.kind === 'main')
  const edge = (from: number, to: number) => { const a = mains[from].y, b = mains[to + 1]?.y ?? all.value - 24; return { top: `${a}px`, height: `${b - a}px` } }
  const keys = mains.map((r) => months.value[r.i])
  const real = (k: string) => /^\d/.test(k) && dated.value
  return {
    months: spans(keys).filter((g) => g.key === 'next' || g.key === 'now' || real(g.key)).map((g) => ({ ...g, style: edge(g.from, g.to), text: g.key === 'next' || g.key === 'now' ? t(`delivery.journey.${g.key as 'next'}`) : when(`${g.key}-01`, 'month') })),
    years: spans(keys.map((k) => (/^\d/.test(k) ? k.slice(0, 4) : k))).filter((g) => real(g.key)).map((g) => ({ ...g, style: edge(g.from, g.to) })),
  }
})
const now = computed(() => rows.value.find((r) => r.kind === 'main' && r.s.now))
const away = computed(() => (!now.value || !size.value ? '' : now.value.y + 50 < top.value ? 'before' : now.value.y + 10 > top.value + size.value ? 'after' : ''))
const mine = (r: Row) => (r.kind === 'fix' ? r.s.id === props.one : r.s.id === props.one || (r.s.id === props.main && !open.value.has(r.s.id)))
const many = (s: Stop) => (s.fixes.length === 1 ? t('delivery.journey.fixesOne') : t('delivery.journey.fixes', { n: s.fixes.length }))

const seek = (y: number, smooth = false) => box.value?.scrollTo({ top: y, behavior: smooth && !calm() ? 'smooth' : 'instant' })
const read = () => { if (box.value) top.value = box.value.scrollTop }
const toNow = (smooth = false) => { if (now.value) seek(now.value.y - size.value * 0.3, smooth) }
function toggle(id: string, on = !open.value.has(id)) {
  const next = new Set(open.value)
  if (on) next.add(id); else next.delete(id)
  open.value = next
}
function key(e: KeyboardEvent) {
  const list = rows.value.filter((r) => r.kind !== 'more'), at = list.findIndex((r) => r.s.id === props.one), r = list[Math.max(0, at)]
  const go = (n: number) => { const x = list[Math.max(0, Math.min(list.length - 1, n))]; if (x) emit('pick', x.s.id) }
  if (e.key === 'ArrowDown') go(at + 1)
  else if (e.key === 'ArrowUp') go(at - 1)
  else if (e.key === 'Home') go(0)
  else if (e.key === 'End') go(list.length - 1)
  else if (e.key === 'ArrowRight' && r?.s.fixes.length) toggle(r.s.id, true)
  else if (e.key === 'ArrowLeft' && r) { toggle(props.main, false); if (r.kind === 'fix') emit('pick', props.main) }
  else if (e.key === 'Enter' && r) emit('open', r.s.version)
  else return
  e.preventDefault()
}
const focus = () => box.value?.focus({ preventScroll: true })
defineExpose({ focus })
let ro: ResizeObserver | undefined
const first = ref(true)
onMounted(async () => {
  size.value = box.value!.clientHeight
  await nextTick()
  const r = rows.value.find((x) => x.kind !== 'more' && x.s.id === props.one)
  if (r && !r.s.now) seek(r.y - size.value * 0.4); else toNow()
  read()
  ro = new ResizeObserver(() => { size.value = box.value!.clientHeight; slim.value = box.value!.clientWidth < 700 })
  ro.observe(box.value!)
  setTimeout(() => { first.value = false }, 1300)
})
onBeforeUnmount(() => ro?.disconnect())
// 清单变了：以选中的一行为准，它在屏幕上的位置不变
watch(() => props.stops, (next, was) => {
  if (next === was) return
  const id = props.one, r = rows.value.find((x) => x.kind !== 'more' && x.s.id === id), y = held.get(id)
  if (box.value && r && y !== undefined && y !== r.y) { box.value.scrollTop = top.value + r.y - y; read() }
}, { flush: 'post' })
let held = new Map<string, number>()
watch(rows, (_, was) => { held = new Map(was.filter((r) => r.kind !== 'more').map((r) => [r.s.id, r.y])) }, { flush: 'sync' })
watch(() => props.one, async () => {
  if (props.one !== props.main && !open.value.has(props.main)) toggle(props.main, true)
  await nextTick()
  const r = rows.value.find((x) => x.kind !== 'more' && x.s.id === props.one)
  if (!r) return
  if (r.y < top.value) seek(r.y - 12, true)
  else if (r.y + r.h > top.value + size.value) seek(r.y + r.h - size.value + 12, true)
})
</script>

<template>
  <div class="dy" :class="{ 'is-first': first }">
    <div ref="box" class="dy-box" role="tree" tabindex="0" :aria-label="t('delivery.journey')" :aria-activedescendant="`row-${one}`" data-testid="journey-scroll" @scroll.passive="read" @keydown="key">
      <div class="dy-all" :style="{ height: `${all}px` }">
        <div v-for="g in groups.years" :key="g.key + g.from" class="dy-year" :style="g.style" aria-hidden="true"><b>{{ g.key }}</b></div>
        <div v-for="g in groups.months" :key="g.key + g.from" class="dy-month" :data-key="g.key" :style="g.style" aria-hidden="true"><b>{{ g.text }}</b></div>
        <template v-for="r in shown" :key="r.key">
          <button v-if="r.kind === 'more'" type="button" class="dy-more" tabindex="-1" aria-hidden="true" :class="{ 'is-open': open.has(r.s.id) }" :style="{ top: `${r.y}px` }" data-testid="journey-more" @click="toggle(r.s.id)"><i class="k-ico" :style="iconSrc(down)"></i>{{ many(r.s) }}</button>
          <div v-else :id="`row-${r.s.id}`" class="dy-row" role="treeitem" :data-kind="r.kind" :data-id="r.s.id" :data-state="r.s.state" :class="{ 'is-on': mine(r), 'is-now': r.s.now }" :style="{ top: `${r.y}px`, height: `${r.h}px` }" :aria-level="r.kind === 'fix' ? 2 : 1" :aria-selected="r.s.id === one" :aria-expanded="r.s.fixes.length ? open.has(r.s.id) : undefined" :aria-label="spoken(r.s)" :data-testid="r.kind === 'fix' ? 'journey-fix-row' : 'journey-main'" @click="emit('pick', r.s.id)">
            <span class="dy-dot"><DeliveryMark v-if="r.kind === 'main'" :stop="r.s" /><i v-else></i></span>
            <b>{{ r.s.version }}</b>
            <span class="dy-name" :title="r.s.name">{{ narrow || slim ? r.s.short : r.s.name }}</span>
            <time>{{ r.s.date ? when(r.s.date, 'day') : '' }}</time>
            <span class="dy-days">{{ r.s.days === undefined ? '' : r.s.days ? t('delivery.journey.days', { n: r.s.days }) : t('delivery.journey.sameDay') }}</span>
            <span class="dy-met">{{ r.s.total ? `${r.s.met}/${r.s.total}` : '' }}</span>
          </div>
        </template>
      </div>
    </div>
    <button v-if="away" type="button" class="dy-back" :data-at="away" data-testid="journey-now" @click="toNow(true)">{{ t('delivery.journey.toNow') }}</button>
  </div>
</template>

<style scoped>
.dy { position: relative; flex: 1 1 0; display: flex; min-width: 0; min-height: 0; }
.dy-box { flex: 1 1 0; min-width: 0; overflow: hidden auto; outline: none; }
.dy-all { position: relative; margin: 0 16px 0 0; }
.dy-year, .dy-month { position: absolute; pointer-events: none; }
.dy-year { left: 18px; width: 70px; }
.dy-month { left: 88px; width: 48px; }
.dy-year b { position: sticky; top: 13px; display: block; font-size: 27px; font-weight: 700; line-height: 54px; letter-spacing: -.01em; font-variant-numeric: tabular-nums; }
.dy-month b { position: sticky; top: 13px; display: block; color: var(--k-text-2); font-size: 13px; font-weight: 500; line-height: 54px; white-space: nowrap; }
.dy-month:is([data-key='next'], [data-key='now']) { left: 18px; width: 118px; }
.dy-month[data-key='now'] b { color: var(--k-accent); font-weight: 600; }
.dy-year:not(:first-child)::before { content: ''; position: absolute; top: 0; left: 0; width: 112px; border-top: 1px solid var(--k-line); }
.dy-row { position: absolute; left: 136px; right: 0; display: grid; grid-template-columns: 44px 74px minmax(0, 1fr) 82px 74px 46px; align-items: center; gap: 8px; padding: 0 14px 0 8px; border-radius: 12px; font-size: 13.5px; cursor: pointer; white-space: nowrap; font-variant-numeric: tabular-nums; }
.dy-row:hover { background: color-mix(in srgb, var(--k-surface-2) 60%, transparent); }
.dy-row.is-on { background: var(--k-accent-bg); }
.dy-box:focus-visible .is-on { box-shadow: 0 0 0 2px var(--k-ring); }
.dy-dot { position: relative; display: grid; place-items: center; height: 100%; }
/* 从旧到新的一条线，把每一版串起来 */
.dy-dot::before { content: ''; position: absolute; inset: 0 auto; left: calc(50% - 1px); width: 2px; background: color-mix(in srgb, var(--k-accent-solid) 38%, var(--k-surface)); }
.dy-row[data-state='planned'] .dy-dot::before { width: 0; border-left: 2px dashed var(--k-line); background: none; }
.dy-row.is-now .dy-dot::before { top: 50%; }
.dy-row .dm { --dm: 28px; box-shadow: 0 0 0 4px var(--k-surface); }
.dy-row.is-now .dm { --dm: 38px; box-shadow: 0 0 0 4px var(--k-surface), 0 0 26px 8px color-mix(in srgb, var(--k-accent-solid) 26%, transparent); }
.dy-row b { font-size: 14.5px; font-weight: 600; }
.dy-row.is-now b { font-size: 16px; }
.dy-name { overflow: hidden; text-overflow: ellipsis; }
.dy-row :is(time, .dy-days, .dy-met) { color: var(--k-text-3); font-size: 12.5px; text-align: right; }
.dy-row time { color: var(--k-text-2); }
.dy-row[data-state='planned'] :is(b, .dy-name) { color: var(--k-text-3); font-weight: 500; }
.dy-row[data-state='abandoned'] :is(b, .dy-name) { color: var(--k-text-3); font-weight: 400; text-decoration: line-through; }
.dy-row[data-kind='fix'] { font-size: 13px; }
.dy-row[data-kind='fix'] b { font-size: 13px; font-weight: 500; }
.dy-row[data-kind='fix'] .dy-name { color: var(--k-text-2); }
.dy-dot i { z-index: 1; width: 8px; height: 8px; border: 1.5px solid var(--k-accent-solid); border-radius: 50%; background: var(--k-surface); }
.is-on .dy-dot i { background: var(--k-accent-solid); }
.dy-more { position: absolute; left: 136px; display: flex; align-items: center; gap: 4px; height: 34px; padding: 0 12px 0 60px; border: 0; background: none; color: var(--k-text-3); font-size: 12.5px; cursor: pointer; }
.dy-more::before { content: ''; position: absolute; inset: 0 auto; left: 29px; border-left: 2px dotted color-mix(in srgb, var(--k-accent-solid) 60%, var(--k-surface)); }
.dy-more:hover { color: var(--k-text); }
.dy-more .k-ico { transform: rotate(-90deg); transition: transform .15s; }
.dy-more.is-open .k-ico { transform: none; }
.dy-back { position: absolute; left: 50%; z-index: 3; height: 30px; padding: 0 14px; border: var(--k-bw) solid var(--k-line); border-radius: 15px; background: var(--k-surface); box-shadow: var(--k-shadow-sm); color: var(--k-accent); font-size: 12.5px; transform: translateX(-50%); cursor: pointer; }
.dy-back[data-at='before'] { top: 12px; }
.dy-back[data-at='after'] { bottom: 12px; }
.is-first :is(.dy-row, .dy-more) .dy-dot::before, .is-first .dy-more::before { animation: dy-line .9s ease-out; transform-origin: bottom; }
@keyframes dy-line { from { transform: scaleY(0); } }
@media (max-width: 1240px) {
  .dy-year { left: 14px; width: 62px; }
  .dy-year b { font-size: 22px; }
  .dy-month { left: 78px; width: 46px; }
  .dy-month:is([data-key='next'], [data-key='now']) { left: 14px; }
  .dy-row, .dy-more { left: 126px; }
  .dy-row { grid-template-columns: 44px 70px minmax(0, 1fr) 80px 78px 46px; gap: 6px; padding-right: 8px; }
}
@media (max-width: 680px) {
  .dy-all { margin-right: 8px; }
  .dy-year { left: 12px; width: 48px; }
  .dy-year b { top: 8px; font-size: 15px; line-height: 20px; }
  .dy-month, .dy-month:is([data-key='next'], [data-key='now']) { left: 12px; width: 50px; }
  .dy-month b { top: 30px; padding-top: 22px; font-size: 12.5px; line-height: 18px; white-space: normal; }
  .dy-month:is([data-key='next'], [data-key='now']) b { top: 10px; padding-top: 12px; }
  .dy-row, .dy-more { left: 58px; }
  .dy-row { grid-template-columns: 42px auto minmax(0, 1fr) auto; grid-template-rows: 1fr 1fr; gap: 0 8px; padding: 6px 10px 6px 2px; }
  .dy-dot { grid-row: 1 / 3; height: calc(100% + 12px); }
  .dy-row b { align-self: end; }
  .dy-name { grid-area: 2 / 2 / 3 / 5; align-self: start; color: var(--k-text-2); font-size: 12.5px; }
  .dy-row time { grid-area: 1 / 3; align-self: end; text-align: left; font-size: 12px; }
  .dy-met { grid-area: 1 / 4; align-self: end; font-size: 12px !important; }
  .dy-days { display: none; }
  .dy-row[data-kind='fix'] { padding-block: 0; }
  .dy-row[data-kind='fix'] .dy-dot { height: 100%; }
  .dy-row[data-kind='fix'] :is(b, .dy-name, time) { line-height: 17px; }
  .dy-more { padding-left: 50px; }
  .dy-more::before { left: 22px; }
}
</style>
