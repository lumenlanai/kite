<script setup lang="ts">
// 选日期：样子和 KSelect 一致，按钮点开一张月历浮层。原生日期框的格式跟浏览器语言走、不跟界面语言，所以不用它。
// 值是本地日期 YYYY-MM-DD；显示格式、月份、星期和一周从哪天开始都跟界面语言。
// 键盘：方向键移动一天 / 一周，PageUp / PageDown 换月，回车选中，Esc 收起。
import { computed, nextTick, ref } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { locale, t } from '../../i18n'
import { formatDate, localDay as key } from '../../util/datetime'

const props = withDefaults(defineProps<{ modelValue: string; min?: string; label: string; testid?: string }>(), { min: '', testid: '' })
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()

const btn = ref<HTMLButtonElement | null>(null)
const grid = ref<HTMLElement | null>(null)
const open = ref(false)
const day = (s: string) => new Date(`${s}T00:00:00`)
const cursor = ref(new Date())
const cursorKey = computed(() => key(cursor.value))
const tag = computed(() => (locale.value === 'zh' ? 'zh-CN' : 'en-US'))
const weekStart = computed(() => (locale.value === 'zh' ? 1 : 0))
const text = computed(() => (props.modelValue ? formatDate(day(props.modelValue)) : t('kdate.pick')))
const month = computed(() => cursor.value.toLocaleDateString(tag.value, { year: 'numeric', month: 'long' }))
const weekdays = computed(() => Array.from({ length: 7 }, (_, i) => new Date(2023, 0, 1 + weekStart.value + i).toLocaleDateString(tag.value, { weekday: 'narrow' })))
// 固定六行，换月时浮层高度不变。
const days = computed(() => {
  const y = cursor.value.getFullYear(), mo = cursor.value.getMonth()
  const lead = (new Date(y, mo, 1).getDay() - weekStart.value + 7) % 7
  return Array.from({ length: 42 }, (_, i) => {
    const d = new Date(y, mo, 1 - lead + i)
    return { k: key(d), n: d.getDate(), out: d.getMonth() !== mo, off: !!props.min && key(d) < props.min, full: d.toLocaleDateString(tag.value, { dateStyle: 'full' }) }
  })
})
const prevOff = computed(() => !!props.min && key(new Date(cursor.value.getFullYear(), cursor.value.getMonth(), 0)) < props.min)

function moveTo(d: Date, focus = false) {
  cursor.value = props.min && key(d) < props.min ? day(props.min) : d
  if (focus) void nextTick(() => grid.value?.querySelector<HTMLElement>('[tabindex="0"]')?.focus({ preventScroll: true }))
}
const byDay = (n: number) => { const d = new Date(cursor.value); d.setDate(d.getDate() + n); return d }
function byMonth(n: number) {
  const y = cursor.value.getFullYear(), mo = cursor.value.getMonth() + n
  return new Date(y, mo, Math.min(cursor.value.getDate(), new Date(y, mo + 1, 0).getDate()))
}
function toggle() {
  if (open.value) { open.value = false; return }
  moveTo(props.modelValue ? day(props.modelValue) : new Date())
  open.value = true
  // 等浮层落好位再聚焦，否则它还不可见。
  requestAnimationFrame(() => grid.value?.querySelector<HTMLElement>('[tabindex="0"]')?.focus({ preventScroll: true }))
}
function onKey(e: KeyboardEvent) {
  const d = { ArrowLeft: () => byDay(-1), ArrowRight: () => byDay(1), ArrowUp: () => byDay(-7), ArrowDown: () => byDay(7), PageUp: () => byMonth(-1), PageDown: () => byMonth(1) }[e.key]
  if (!d) return
  e.preventDefault()
  moveTo(d(), true)
}
function set(v: string) { emit('update:modelValue', v); open.value = false }
</script>

<template>
  <span class="kdate" :class="{ open }">
    <button ref="btn" type="button" class="kdate-btn" :class="{ empty: !modelValue }" aria-haspopup="dialog" :aria-expanded="open" :aria-label="`${label}：${text}`" :data-testid="testid || undefined" @click="toggle">
      <span>{{ text }}</span><i class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
    </button>
    <AnchoredPopover :open="open" :anchor="btn" :width="264" :label="label" initial-focus="none" :testid="testid ? `${testid}-pop` : ''" @close="open = false">
      <div class="kdate-pop">
        <div class="kdate-h">
          <button type="button" class="kdate-nav" :disabled="prevOff" :aria-label="t('kdate.prev')" :title="t('kdate.prev')" @click="moveTo(byMonth(-1))"><i class="wb-ico" style="--src: url(/icons/wb/chev-left.svg)" aria-hidden="true"></i></button>
          <b aria-live="polite">{{ month }}</b>
          <button type="button" class="kdate-nav" :aria-label="t('kdate.next')" :title="t('kdate.next')" @click="moveTo(byMonth(1))"><i class="wb-ico" style="--src: url(/icons/chat/chev-right.svg)" aria-hidden="true"></i></button>
        </div>
        <div class="kdate-g kdate-w" aria-hidden="true"><span v-for="(w, i) in weekdays" :key="i">{{ w }}</span></div>
        <div ref="grid" class="kdate-g" @keydown="onKey">
          <button v-for="d in days" :key="d.k" type="button" :class="{ out: d.out, on: d.k === modelValue }" :disabled="d.off" :tabindex="d.k === cursorKey ? 0 : -1" :aria-label="d.full" :aria-pressed="d.k === modelValue" :data-day="d.k" @click="set(d.k)">{{ d.n }}</button>
        </div>
        <div class="kdate-f"><button type="button" :disabled="!modelValue" @click="set('')">{{ t('kdate.clear') }}</button></div>
      </div>
    </AnchoredPopover>
  </span>
</template>

<style scoped>
.kdate { display: flex; width: 100%; min-width: 0; }
.kdate-btn { display: flex; align-items: center; justify-content: space-between; gap: 8px; width: 100%; min-height: 38px; box-sizing: border-box; padding: 5px 12px; font: inherit; font-size: 13.5px; font-variant-numeric: tabular-nums; text-align: left; color: var(--ink); background: var(--kdate-bg, var(--paper-2)); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.kdate-btn:hover { border-color: color-mix(in srgb, var(--azure) 40%, var(--line)); }
.kdate.open .kdate-btn, .kdate-btn:focus-visible { outline: 0; border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 16%, transparent); }
.kdate-btn.empty { color: var(--ink-faint); }
.kdate-btn .wb-ico { flex: none; width: 10px; height: 10px; color: var(--ink); opacity: .65; }
.kdate-pop { padding: 4px; color: var(--ink); }
.kdate-h { display: flex; align-items: center; justify-content: space-between; margin-bottom: 4px; }
.kdate-h b { font-size: 13px; font-weight: 600; }
.kdate-nav { display: grid; place-items: center; width: 28px; height: 28px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--ink-2); cursor: pointer; }
.kdate-nav .wb-ico { width: 16px; height: 16px; }
.kdate-nav:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.kdate-g { display: grid; grid-template-columns: repeat(7, 1fr); gap: 2px; }
.kdate-w span { height: 24px; line-height: 24px; text-align: center; font-size: 11.5px; color: var(--ink-2); }
.kdate-g button { height: 30px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--ink); font: inherit; font-size: 12.5px; font-variant-numeric: tabular-nums; cursor: pointer; }
.kdate-g button.out { color: var(--ink-2); }
.kdate-g button:hover:not(:disabled) { background: var(--paper-3); }
.kdate-g button.on { background: var(--azure-wash); color: var(--azure-ink); font-weight: 600; }
.kdate-f { display: flex; justify-content: flex-end; margin-top: 4px; }
.kdate-f button { padding: 4px 8px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.kdate-f button:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.kdate-pop button:disabled { opacity: .35; cursor: default; }
.kdate-pop button:focus-visible { outline: 2px solid var(--azure); outline-offset: -1px; }
</style>
