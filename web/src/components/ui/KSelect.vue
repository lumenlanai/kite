<script setup lang="ts">
// 全站统一的下拉 / 选择，替换原生下拉框和各页手写的下拉。
// 和新建页的标签菜单是同一套样子：按钮点开一张圆角浮层（components/AnchoredPopover），
// 选项多时顶上一格可搜，当前选中的打勾，明暗两套跟随主题；可单选，也可多选（多选时点了不收起）。
// 键盘：按钮上 ↓ / 回车 / 空格打开；浮层里 ↑↓ 移动、回车选、Esc 收起、Tab 离开即收。
import { computed, nextTick, ref, watch } from 'vue'
import { t } from '../../i18n'
import AnchoredPopover, { type Placement } from '../AnchoredPopover.vue'
import { toast } from '../../composables/useToast'

export interface KOption {
  value: string
  label: string
  /** 选项右侧的灰字（数量、说明）。 */
  sub?: string
  /** 只用来搜索、不显示的别名。 */
  keywords?: string
  disabled?: boolean
  /** 置灰项的原因：悬停显示，点按弹一条角落浮层说明；点了不选中、不收起列表。 */
  hint?: string
  /** 同 group 的选项排在一个小标题下。 */
  group?: string
}

const props = withDefaults(
  defineProps<{
    modelValue: string | string[]
    options: KOption[]
    multiple?: boolean
    /** 'auto'：多于 7 项才出搜索框。 */
    searchable?: boolean | 'auto'
    placeholder?: string
    /** 按钮上值前面的前缀，如「用途：」。 */
    prefix?: string
    /** 读屏用的名字；页面上没有可见标签时必须给。 */
    label?: string
    disabled?: boolean
    /** field：表单里占满一格的样子；pill：工具条里的小胶囊。 */
    variant?: 'field' | 'pill'
    placement?: Placement
    /** 多选时清空一项的说法，如「不限用途」；给了才出这一行。 */
    clearLabel?: string
    /** 多选、选了好几项时按钮上怎么写。 */
    summary?: (n: number) => string
    icon?: string
    testid?: string
    /** 校验没过：落到按钮上，读屏会读「无效输入」。 */
    ariaInvalid?: boolean
    /** 指向错误提示 / 说明文字的 id，落到按钮上。 */
    ariaDescribedby?: string
  }>(),
  {
    multiple: false,
    searchable: 'auto',
    placeholder: '',
    prefix: '',
    label: '',
    disabled: false,
    variant: 'field',
    placement: 'bottom-start',
    clearLabel: '',
    summary: undefined,
    icon: '',
    testid: '',
  },
)
const emit = defineEmits<{ 'update:modelValue': [value: string | string[]]; change: [value: string | string[]] }>()

const btn = ref<HTMLButtonElement | null>(null)
const open = ref(false)
const query = ref('')
const active = ref(-1)

const picked = computed<string[]>(() => (Array.isArray(props.modelValue) ? props.modelValue : props.modelValue ? [props.modelValue] : []))
const isOn = (v: string) => (props.multiple ? picked.value.includes(v) : props.modelValue === v)
const canSearch = computed(() => (props.searchable === 'auto' ? props.options.length > 7 : props.searchable))

const shownText = computed(() => {
  if (!props.multiple) return props.options.find((o) => o.value === props.modelValue)?.label ?? props.placeholder
  const on = props.options.filter((o) => picked.value.includes(o.value))
  if (!on.length) return props.placeholder
  if (on.length === 1) return on[0]!.label
  return props.summary ? props.summary(on.length) : t('kselect.n', { n: on.length })
})
const empty = computed(() => (props.multiple ? !picked.value.length : !props.options.some((o) => o.value === props.modelValue)))

const q = computed(() => query.value.trim().toLowerCase())
const filtered = computed(() => props.options.filter((o) => !q.value || o.label.toLowerCase().includes(q.value) || (o.sub ?? '').toLowerCase().includes(q.value) || (o.keywords ?? '').toLowerCase().includes(q.value)))
const groups = computed(() => {
  const out: { head: string; items: { o: KOption; i: number }[] }[] = []
  filtered.value.forEach((o, i) => {
    const head = o.group ?? ''
    let g = out.find((x) => x.head === head)
    if (!g) out.push((g = { head, items: [] }))
    g.items.push({ o, i })
  })
  return out
})

function show() {
  if (props.disabled) return
  query.value = ''
  open.value = true
  const at = filtered.value.findIndex((o) => isOn(o.value))
  active.value = at >= 0 ? at : filtered.value.findIndex((o) => !o.disabled)
  void nextTick(scrollActive)
}
function hide() {
  open.value = false
}
function toggle() {
  if (open.value) hide()
  else show()
}

// 置灰项点按也出原因（悬停走 title）：弹角落浮层，不在列表里插任何东西。
function choose(o: KOption) {
  if (o.disabled) {
    if (o.hint) toast(o.hint)
    return
  }
  let next: string | string[]
  if (props.multiple) next = picked.value.includes(o.value) ? picked.value.filter((v) => v !== o.value) : [...picked.value, o.value]
  else next = o.value
  emit('update:modelValue', next)
  emit('change', next)
  if (!props.multiple) hide()
}
function clear() {
  emit('update:modelValue', [])
  emit('change', [])
}

const listEl = ref<HTMLElement | null>(null)
function scrollActive() {
  listEl.value?.querySelector<HTMLElement>(`[data-i="${active.value}"]`)?.scrollIntoView?.({ block: 'nearest' })
}
function move(d: number) {
  const list = filtered.value
  if (!list.length) return
  let i = active.value
  for (let n = 0; n < list.length; n++) {
    i = (i + d + list.length) % list.length
    if (!list[i]!.disabled) break
  }
  active.value = i
  void nextTick(scrollActive)
}
function onPanelKey(e: KeyboardEvent) {
  if (e.key === 'ArrowDown') move(1)
  else if (e.key === 'ArrowUp') move(-1)
  else if (e.key === 'Enter') {
    const o = filtered.value[active.value]
    if (o) choose(o)
  } else if (e.key === 'Tab') return hide()
  else return
  e.preventDefault()
}
function onBtnKey(e: KeyboardEvent) {
  // 选项不多时面板里没有搜索框，焦点留在按钮上：打开后的上下键与回车也从这里走。
  if (open.value) return onPanelKey(e)
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault()
    show()
  }
}
watch(q, () => {
  active.value = filtered.value.findIndex((o) => !o.disabled)
})
</script>

<template>
  <span class="ksel" :class="[`ksel-${variant}`, { open, disabled }]">
    <button
      ref="btn" type="button" class="ksel-btn" :class="{ empty, on: multiple && picked.length }" :disabled="disabled"
      aria-haspopup="listbox" :aria-expanded="open" :aria-label="label ? `${label}：${shownText}` : undefined" :data-testid="testid || undefined"
      :aria-invalid="ariaInvalid || undefined" :aria-describedby="ariaDescribedby || undefined"
      @click="toggle" @keydown="onBtnKey"
    >
      <i v-if="icon" class="wb-ico ksel-ico" :style="{ '--src': `url(/icons/wb/${icon}.svg)` }" aria-hidden="true"></i>
      <span class="ksel-val"><span v-if="prefix" class="ksel-pre">{{ prefix }}</span>{{ shownText }}</span>
      <i class="wb-ico ksel-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
    </button>
    <AnchoredPopover
      :open="open" :anchor="btn" :placement="placement" :match-width="variant === 'field'" :width="variant === 'pill' ? 240 : 174"
      role="presentation" :initial-focus="canSearch ? 'input' : 'none'" :testid="testid ? `${testid}-pop` : ''" @close="hide"
    >
      <div class="ksel-pop" @keydown="onPanelKey">
        <label v-if="canSearch" class="ksel-search">
          <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
          <input v-model="query" type="text" :placeholder="t('kselect.search')" :aria-label="t('kselect.search')" :data-testid="testid ? `${testid}-search` : undefined" />
        </label>
        <div ref="listEl" class="ksel-list" role="listbox" :aria-multiselectable="multiple || undefined" :aria-label="label || undefined" tabindex="-1">
          <template v-for="g in groups" :key="g.head">
            <p v-if="g.head" class="ksel-h" role="presentation">{{ g.head }}</p>
            <button
              v-for="{ o, i } in g.items" :key="o.value" type="button" role="option" class="ksel-opt"
              :class="{ on: isOn(o.value), act: i === active, blocked: o.disabled && !!o.hint }" :aria-selected="isOn(o.value)" :disabled="o.disabled && !o.hint" :aria-disabled="o.disabled && o.hint ? true : undefined" :title="o.hint || undefined" :data-i="i"
              :data-testid="testid ? `${testid}-opt-${o.value || 'empty'}` : undefined"
              @click="choose(o)" @mousemove="active = i"
            >
              <span class="ksel-l">{{ o.label }}</span>
              <small v-if="o.sub" class="ksel-s">{{ o.sub }}</small>
              <i class="wb-ico ksel-check" :class="{ show: isOn(o.value) }" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
            </button>
          </template>
          <p v-if="!filtered.length" class="ksel-none">{{ t('kselect.none') }}</p>
        </div>
        <template v-if="multiple && clearLabel">
          <hr class="ksel-hr" />
          <button type="button" class="ksel-opt ksel-clear" :disabled="!picked.length" @click="clear">{{ clearLabel }}</button>
        </template>
      </div>
    </AnchoredPopover>
  </span>
</template>

<style scoped>
.ksel { position: relative; display: inline-flex; min-width: 0; }
.ksel-field { display: flex; width: 100%; }
.ksel-btn {
  display: inline-flex; align-items: center; gap: 6px; min-width: 0; width: 100%; box-sizing: border-box;
  font: inherit; color: var(--ink); text-align: left; cursor: pointer; white-space: nowrap;
}
.ksel-field .ksel-btn { min-height: 32px; padding: 5px 10px; font-size: 13px; background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; }
.ksel-field .ksel-btn:hover:not(:disabled) { border-color: color-mix(in srgb, var(--azure) 40%, var(--line)); }
.ksel-field.open .ksel-btn, .ksel-field .ksel-btn:focus-visible { outline: 0; border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 16%, transparent); }
.ksel-pill .ksel-btn { width: auto; padding: 4px 10px; font-size: 12.5px; color: var(--ink-2); background: transparent; border: 1px solid var(--line); border-radius: 999px; }
.ksel-pill .ksel-btn:hover:not(:disabled), .ksel-pill.open .ksel-btn { color: var(--ink); background: var(--paper-3); }
.ksel-pill .ksel-btn.on { color: var(--azure-ink); border-color: color-mix(in srgb, var(--azure) 45%, var(--line)); background: var(--azure-wash); }
.ksel-pill .ksel-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.ksel-btn.empty .ksel-val { color: var(--ink-faint); }
.ksel-btn:disabled { cursor: not-allowed; opacity: .55; }
.ksel-val { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.ksel-pre { color: var(--ink-2); }
.ksel-ico { flex: none; width: 12px; height: 12px; }
.ksel-caret { flex: none; width: 10px; height: 10px; opacity: .65; transition: transform .15s; }
.ksel.open .ksel-caret { transform: rotate(180deg); }
/* 160px 内容 + 浮层两侧各 6px padding / 1px border，由外壳的 width 给下限。
   field 的 matchWidth 仍会取按钮宽度与此下限的较大者；内容可随视口上限收缩，不反撑外壳。 */
.ksel-pop { display: flex; flex-direction: column; min-width: 0; }
.ksel-search { display: flex; align-items: center; gap: 6px; margin: 0 0 4px; padding: 6px 8px; color: var(--ink-faint); border-bottom: 1px solid var(--line-2); }
.ksel-search .wb-ico { width: 12px; height: 12px; }
.ksel-search input { flex: 1; min-width: 0; padding: 0; font: inherit; font-size: 13px; color: var(--ink); background: transparent; border: 0; outline: 0; }
.ksel-list { max-height: 280px; overflow: auto; outline: 0; }
.ksel-h { margin: 8px 8px 4px; font-size: 11.5px; color: var(--ink-faint); }
.ksel-opt {
  display: flex; align-items: center; gap: 8px; width: 100%; padding: 6px 8px; font: inherit; font-size: 13px; text-align: left;
  color: var(--ink); background: transparent; border: 0; border-radius: 7px; cursor: pointer;
}
.ksel-opt.act:not(:disabled) { background: var(--paper-3); }
.ksel-opt.on { color: var(--azure-ink); font-weight: 600; }
.ksel-opt:disabled, .ksel-opt.blocked { color: var(--ink-faint); cursor: default; }
/* 置灰项写了原因：原因另起一行，长句不撑破浮层。 */
.ksel-opt.blocked { flex-wrap: wrap; }
.ksel-opt.blocked .ksel-s { flex: 1 0 100%; white-space: normal; }
.ksel-opt.blocked .ksel-check { display: none; }
.ksel-l { flex: 1; min-width: 0; overflow-wrap: anywhere; }
.ksel-s { flex: none; font-size: 11.5px; font-weight: 400; color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.ksel-check { flex: none; width: 12px; height: 12px; color: var(--azure); visibility: hidden; }
.ksel-check.show { visibility: visible; }
.ksel-none { margin: 6px 8px; font-size: 12.5px; color: var(--ink-faint); }
.ksel-hr { margin: 4px 0; border: 0; border-top: 1px solid var(--line-2); }
.ksel-clear { color: var(--ink-2); font-weight: 400; }
</style>
