<script setup lang="ts">
// 弹框里的下拉：自己画的选项清单，浮在弹框上面，不挤动内容。上下键移动，回车选中，Esc 只收起清单，敲字母跳到对应的一项。
import { computed, nextTick, onBeforeUnmount, ref, useId } from 'vue'
import down from './icons/down.svg'
import tick from './icons/tick.svg'
import { iconSrc } from './icon'

const props = defineProps<{ modelValue: string; options: { value: string; label: string }[]; /** 没选时显示的字 */ hint: string; /** 可以不选：清单第一项就是它 */ none?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
const id = useId()
const button = ref<HTMLButtonElement>()
const list = ref<HTMLElement>()
const open = ref(false)
const at = ref(0)
const all = computed(() => (props.none ? [{ value: '', label: props.hint }, ...props.options] : props.options))
const chosen = computed(() => props.options.find((o) => o.value === props.modelValue))

async function show() {
  at.value = Math.max(0, all.value.findIndex((o) => o.value === props.modelValue))
  open.value = true
  await nextTick()
  const b = button.value!.getBoundingClientRect(), el = list.value!
  const below = innerHeight - b.bottom - 12, above = b.top - 12
  const up = below < Math.min(el.scrollHeight, 264) && above > below
  Object.assign(el.style, { left: `${b.left}px`, width: `${b.width}px`, maxHeight: `${Math.min(264, up ? above : below)}px`, top: up ? 'auto' : `${b.bottom + 4}px`, bottom: up ? `${innerHeight - b.top + 4}px` : 'auto' })
  el.showPopover?.()
  reveal()
  addEventListener('pointerdown', outside, true)
  addEventListener('scroll', outside, true)
  addEventListener('resize', hide)
}
function hide() {
  open.value = false
  removeEventListener('pointerdown', outside, true)
  removeEventListener('scroll', outside, true)
  removeEventListener('resize', hide)
}
onBeforeUnmount(hide)
const outside = (e: Event) => { if (!list.value?.contains(e.target as Node) && !button.value?.contains(e.target as Node)) hide() }
const reveal = () => nextTick(() => list.value?.children[at.value]?.scrollIntoView({ block: 'nearest' }))
function choose(value: string) {
  emit('update:modelValue', value)
  hide()
  button.value?.focus()
}
let typed = '', last = 0
function key(e: KeyboardEvent) {
  const n = all.value.length
  if (!open.value) {
    if (['ArrowDown', 'ArrowUp', 'Enter', ' '].includes(e.key)) { e.preventDefault(); void show() }
    return
  }
  const to = { ArrowDown: Math.min(n - 1, at.value + 1), ArrowUp: Math.max(0, at.value - 1), Home: 0, End: n - 1 }[e.key]
  if (to !== undefined) at.value = to
  else if (e.key === 'Enter' || e.key === ' ') choose(all.value[at.value].value)
  else if (e.key === 'Escape') { e.stopPropagation(); hide() }
  else if (e.key === 'Tab') return hide()
  else if (e.key.length === 1 && !e.ctrlKey && !e.metaKey) {
    typed = (e.timeStamp - last < 700 ? typed : '') + e.key.toLowerCase()
    last = e.timeStamp
    const hit = all.value.findIndex((o) => o.label.toLowerCase().startsWith(typed))
    if (hit >= 0) at.value = hit
  } else return
  e.preventDefault()
  void reveal()
}
</script>

<template>
  <button ref="button" type="button" class="delivery-input dk" :class="{ 'is-none': !chosen }" role="combobox" aria-haspopup="listbox" :aria-expanded="open" :aria-controls="id" :aria-activedescendant="open ? `${id}-${at}` : undefined" data-testid="delivery-picker" @click="open ? hide() : show()" @keydown="key">
    <span>{{ chosen?.label ?? hint }}</span><i class="k-ico" :style="iconSrc(down)" aria-hidden="true"></i>
  </button>
  <ul v-if="open" :id="id" ref="list" class="dk-list" popover="manual" role="listbox" @click.prevent>
    <li v-for="(o, i) in all" :id="`${id}-${i}`" :key="o.value" role="option" :aria-selected="o.value === modelValue" :class="{ 'is-at': i === at }" :data-value="o.value" @pointermove="at = i" @click.prevent.stop="choose(o.value)"><span>{{ o.label }}</span><i v-if="o.value === modelValue" class="k-ico" :style="iconSrc(tick)" aria-hidden="true"></i></li>
  </ul>
</template>

<style scoped>
.dk { display: flex; align-items: center; gap: 8px; text-align: left; cursor: pointer; }
.dk:hover, .dk[aria-expanded='true'] { border-color: var(--k-accent-solid); }
.dk span, .dk-list span { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dk .k-ico { color: var(--k-text-3); transition: transform .15s; }
.dk[aria-expanded='true'] .k-ico { transform: rotate(180deg); }
.dk.is-none span { color: var(--k-text-3); }
.dk-list { position: fixed; inset: auto; z-index: 5; margin: 0; padding: 5px; overflow-y: auto; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); color: var(--k-text); font-size: 13px; list-style: none; }
.dk-list li { display: flex; align-items: center; gap: 8px; min-height: 34px; padding: 0 10px; border-radius: 7px; cursor: pointer; }
.dk-list li.is-at { background: var(--k-accent-bg); }
.dk-list li[aria-selected='true'] { font-weight: 600; }
.dk-list .k-ico { color: var(--k-accent); }
</style>
