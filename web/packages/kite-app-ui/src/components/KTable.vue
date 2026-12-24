<script setup lang="ts">
// 表格：整块高度由外面给定，只在表体内滚动；滚到底触发一次 more，由使用者取下一页（行追加或换新后才会再触发）。
// clickable 时整行可点，也能用 Tab 走到、按回车触发同一个 rowClick。
import { nextTick, ref, watch } from 'vue'
import type { KTableColumn, KTableRow } from '../types'

const props = withDefaults(defineProps<{
  columns: KTableColumn[]
  rows: KTableRow[]
  rowKey?: string | ((row: KTableRow) => string)
  hasMore?: boolean
  loading?: boolean
  clickable?: boolean
  threshold?: number
}>(), { rowKey: 'id', threshold: 80 })
const emit = defineEmits<{ more: []; rowClick: [row: KTableRow] }>()

const scroller = ref<HTMLElement>()
let asked = false
const keyOf = (row: KTableRow) => (typeof props.rowKey === 'function' ? props.rowKey(row) : String(row[props.rowKey]))
function ask() {
  if (asked || props.loading || !props.hasMore) return
  asked = true
  emit('more')
}
// 只认焦点在行本身时的回车：行里另有按钮时由按钮自己处理；按住不放只算一次。
// 拦下默认动作：打开后焦点常会移到新页面的按钮上，不拦的话同一次按键会接着把那个按钮也按下去。
function onEnter(event: KeyboardEvent, row: KTableRow) {
  if (!props.clickable) return
  event.preventDefault()
  if (!event.repeat) emit('rowClick', row)
}
function onScroll(event: Event) {
  const el = event.target as HTMLElement
  if (el.scrollTop + el.clientHeight < el.scrollHeight - props.threshold) return
  ask()
}
// 新一页回来（或换了内容）之后才允许再取；内容不够一屏、没法滚动时直接补取。
watch([() => props.rows, () => props.rows.length, () => props.hasMore, () => props.loading], async () => {
  asked = false
  await nextTick()
  const el = scroller.value
  if (el && el.clientHeight > 0 && el.scrollHeight <= el.clientHeight) ask()
}, { flush: 'post' })
</script>

<template>
  <div class="k-table" data-testid="k-table">
    <div v-if="!rows.length" class="k-table-empty" data-testid="k-table-empty"><slot name="empty" /></div>
    <div v-else ref="scroller" class="k-table-scroll" data-testid="k-table-scroll" @scroll.passive="onScroll">
      <table>
        <thead>
          <tr>
            <th v-for="c in columns" :key="c.key" :class="{ 'is-right': c.align === 'right' }" :style="c.width ? { width: c.width } : undefined">{{ c.label }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in rows" :key="keyOf(row)" :class="{ 'is-click': clickable }" :tabindex="clickable ? 0 : undefined" data-testid="k-table-row" @click="clickable && emit('rowClick', row)" @keydown.enter.self="onEnter($event, row)">
            <td v-for="c in columns" :key="c.key" :class="{ 'is-right': c.align === 'right', 'is-nowrap': c.nowrap }">
              <slot :name="`cell-${c.key}`" :row="row" :value="row[c.key]">{{ row[c.key] }}</slot>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <footer v-if="$slots.foot" class="k-table-foot"><slot name="foot" /></footer>
  </div>
</template>
