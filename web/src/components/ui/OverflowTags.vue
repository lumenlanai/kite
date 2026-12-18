<script setup lang="ts">
// 一行放不下的标签，只显示前几个再加「+N」。
// 不原地展开撑开卡片，也没有「收起」——鼠标悬停或键盘聚焦在「+N」上时，用公用浮层浮出全部条目，
// 卡片尺寸不变；触屏点一下「+N」浮出、点空白收起，Esc 也收。
// 设备卡片上的智能体与用途、右栏的用途与智能体清单都用它，样子一致。
// 标签只有一种样子：悬停不加描边、不变色，只把鼠标变成手形。
// 卡片本身是一个按钮，所以这里的可点元素用 span role=button，不套按钮；点击不冒泡到卡片。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import AnchoredPopover from '../AnchoredPopover.vue'

export interface TagItem {
  key: string
  label: string
  /** 配色：dev / env / prod / custom（用户自建）/ none（虚线空态）/ unknown（暂时读不到）/ plain（智能体等普通标签）。 */
  tone?: string
}

const props = withDefaults(defineProps<{ items: TagItem[]; clickable?: boolean; align?: 'start' | 'end'; label?: string; testid?: string }>(), {
  clickable: false,
  align: 'start',
  label: '',
  testid: '',
})
const emit = defineEmits<{ pick: [key: string, el: HTMLElement] }>()

const box = ref<HTMLElement | null>(null)
const shown = ref(props.items.length)
const hidden = computed(() => props.items.length - shown.value)
const GAP = 4

function measure() {
  const el = box.value
  if (!el) return
  const chips = [...el.querySelectorAll<HTMLElement>('[data-tag]')]
  const more = el.querySelector<HTMLElement>('[data-more]')
  const width = el.clientWidth
  if (!width || !chips.length) {
    shown.value = props.items.length
    return
  }
  const widths = chips.map((c) => c.offsetWidth)
  const total = widths.reduce((s, w) => s + w + GAP, -GAP)
  if (total <= width) {
    shown.value = props.items.length
    return
  }
  const moreW = (more?.offsetWidth ?? 30) + GAP
  let used = 0
  let k = 0
  while (k < widths.length && used + widths[k]! + (k ? GAP : 0) + moreW <= width) {
    used += widths[k]! + (k ? GAP : 0)
    k++
  }
  shown.value = Math.max(1, k)
}

let ro: ResizeObserver | undefined
onMounted(() => {
  void nextTick(measure)
  if (typeof ResizeObserver !== 'undefined' && box.value) {
    ro = new ResizeObserver(() => measure())
    ro.observe(box.value)
  }
  void document.fonts?.ready.then(measure)
})
onBeforeUnmount(() => {
  ro?.disconnect()
  clearTimeout(leaveTimer)
})
watch(() => props.items.map((i) => i.key + i.label).join('\n'), () => {
  shown.value = props.items.length
  void nextTick(measure)
})

// 全部条目的浮层：悬停 / 聚焦即出；鼠标从「+N」挪进浮层的那一小段路上不收（留 140ms）。
const moreEl = ref<HTMLElement | null>(null)
const tip = ref(false)
const tipId = `otg-tip-${Math.random().toString(36).slice(2, 9)}`
let leaveTimer: ReturnType<typeof setTimeout> | undefined
// 浮层朝哪边开：「+N」落在这一行的右半边就右对齐它、往左开，尽量盖在卡片自己身上，不越到旁边去。
const tipEnd = ref(props.align === 'end')
function showTip() {
  clearTimeout(leaveTimer)
  if (hidden.value <= 0) return
  const m = moreEl.value?.getBoundingClientRect()
  const b = box.value?.getBoundingClientRect()
  if (m && b && b.width) tipEnd.value = m.left + m.width / 2 > b.left + b.width / 2
  tip.value = true
}
function hideSoon() {
  clearTimeout(leaveTimer)
  leaveTimer = setTimeout(() => (tip.value = false), 140)
}
function onMoreBlur(e: FocusEvent) {
  const to = e.relatedTarget as Node | null
  if (to && document.getElementById(tipId)?.contains(to)) return
  hideSoon()
}
// 只有可点的标签才截住点击：不可点的只是展示，点击要照常落到外层（成员行、电脑卡片），不能被吞掉。
function pick(i: TagItem, e: Event) {
  if (!props.clickable) return
  e.stopPropagation()
  if (e instanceof KeyboardEvent) e.preventDefault()
  emit('pick', i.key, e.currentTarget as HTMLElement)
}
// 浮层里点某一项：浮层先收，交出去的落位元素用「+N」，浮层收了以后它还在原处。
function pickInTip(i: TagItem) {
  if (!props.clickable) return
  tip.value = false
  if (moreEl.value) emit('pick', i.key, moreEl.value)
}
</script>

<template>
  <span class="otg" :class="[`al-${align}`, { clickable }]" :data-testid="testid || undefined">
    <span class="otg-sr">{{ label ? `${label}: ` : '' }}{{ items.map((i) => i.label).join(', ') }}</span>
    <span ref="box" class="otg-row">
      <span
        v-for="(i, n) in items" :key="i.key" data-tag class="otg-tag" :class="{ off: n >= shown }" :data-tone="i.tone ?? 'plain'"
        :role="clickable ? 'button' : undefined" :tabindex="clickable ? (n < shown ? 0 : -1) : undefined" :aria-hidden="clickable ? undefined : 'true'"
        @click="pick(i, $event)" @keydown.enter="pick(i, $event)" @keydown.space="pick(i, $event)"
      >{{ i.label }}</span>
      <span
        ref="moreEl" data-more class="otg-tag otg-more" :class="{ off: hidden <= 0 }" role="button" :tabindex="hidden > 0 ? 0 : -1"
        :aria-label="t('tags.moreAria', { n: Math.max(1, hidden) })" :aria-expanded="tip" :aria-controls="tip ? tipId : undefined"
        :data-testid="testid ? `${testid}-more` : undefined"
        @mouseenter="showTip" @mouseleave="hideSoon" @focus="showTip" @blur="onMoreBlur"
        @click.stop="showTip" @keydown.enter.stop.prevent="showTip" @keydown.space.stop.prevent="showTip"
      >+{{ Math.max(1, hidden) }}</span>
    </span>
    <AnchoredPopover
      :open="tip" :anchor="moreEl" :placement="tipEnd ? 'bottom-end' : 'bottom-start'"
      :role="clickable ? 'group' : 'tooltip'" :restore-focus="false" initial-focus="none" :label="label" :testid="testid ? `${testid}-tip` : 'otg-tip'" @close="tip = false"
    >
      <span :id="tipId" class="otg-tip" @mouseenter="showTip" @mouseleave="hideSoon" @click.stop>
        <span
          v-for="i in items" :key="i.key" class="otg-tag" :data-tone="i.tone ?? 'plain'"
          :role="clickable ? 'button' : undefined" :tabindex="clickable ? 0 : undefined"
          @click.stop="pickInTip(i)" @keydown.enter.stop.prevent="pickInTip(i)" @keydown.space.stop.prevent="pickInTip(i)"
        >{{ i.label }}</span>
      </span>
    </AnchoredPopover>
  </span>
</template>

<style scoped>
.otg { position: relative; display: block; min-width: 0; }
.otg-row { position: relative; display: flex; flex-wrap: nowrap; gap: 4px; align-items: center; min-width: 0; height: 20px; overflow: hidden; }
.al-end .otg-row { justify-content: flex-end; }
.otg-tag {
  flex: none; display: inline-block; max-width: 100%; box-sizing: border-box; overflow: hidden; text-overflow: ellipsis;
  padding: 0 8px; font-size: 11px; line-height: 18px; white-space: nowrap; border: 1px solid transparent; border-radius: 999px;
  background: var(--paper-3); color: var(--ink-2);
}
/* 放不下的移出排版（仍可量宽度）且看不见：留在排版里会占位，靠右对齐时把第一枚挤出左边。「+N」排在可见标签之后。 */
.otg-tag.off { position: absolute; top: 0; left: 0; visibility: hidden; order: 3; }
.otg-more { order: 1; color: var(--ink-2); background: transparent; border-color: var(--line); cursor: pointer; }
.otg-more.off { order: 4; }
.clickable .otg-tag { cursor: pointer; }
/* 标签行是 overflow:hidden 的一行，焦点环画在标签里面，不然右缘那一截会被裁掉（v6 截图抓出）。 */
.otg-tag:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.otg-tag[data-tone='dev'] { background: var(--azure-wash); color: var(--azure-ink); }
.otg-tag[data-tone='env'] { background: var(--gold-wash); color: var(--gold-ink); }
.otg-tag[data-tone='prod'] { background: color-mix(in srgb, var(--vermilion) 12%, transparent); color: var(--verm-ink, var(--vermilion)); }
.otg-tag[data-tone='custom'] { background: color-mix(in srgb, var(--teal) 14%, transparent); color: var(--ink); }
.otg-tag[data-tone='unknown'] { background: var(--gold-wash); color: var(--gold-ink); }
.otg-tag[data-tone='none'] { background: transparent; border: 1px dashed var(--line); color: var(--ink-faint); }
.otg-tip { display: flex; flex-wrap: wrap; gap: 4px; max-width: 280px; padding: 2px; }
.otg-tip .otg-tag { max-width: 264px; }
.clickable .otg-tip .otg-tag, .otg-tip .otg-tag[role='button'] { cursor: pointer; }
.otg-sr { position: absolute; width: 1px; height: 1px; margin: -1px; padding: 0; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; border: 0; }
</style>
