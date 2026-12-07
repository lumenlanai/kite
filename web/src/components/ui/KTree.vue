<script setup lang="ts">
// 共享的树（归仓 STORE-WEB）：知识页的文档目录、记忆库的文件夹、会话档案的文件面板用的是同一棵。
// 只管「画」和「键盘」：调用方给一份拍平的行（含缩进深度、开合状态），树不拥有数据，也不记开合——
// 点箭头 emit toggle、点行 emit select，开合和选中怎么落由调用方定（各页的规则不一样：知识页按项目、档案面板按会话记忆）。
//   · 图标按 kind 出：project / folder（开合两态）/ doc；要换成别的图标（记忆库的色点）用 icon 插槽。
//   · trail 插槽：行尾一直在的东西（文件数、定稿标记）；actions 插槽：悬停 / 聚焦这一行才出现的操作（「⋯」菜单）。
//   · 键盘：↑↓ 在行间移动，→ 展开（已展开则进第一个子行），← 收起（已收起则回到上一级），Enter / 空格选中。
import { computed, nextTick, ref, TransitionGroup } from 'vue'

export interface KTreeRow {
  key: string
  label: string
  depth: number
  kind: 'project' | 'folder' | 'doc'
  /** 能展开（有子行，或还没读过、点开才读）。 */
  expandable?: boolean
  open?: boolean
  /** 悬停提示；缺省用 label。 */
  title?: string
}

const props = withDefaults(defineProps<{
  rows: KTreeRow[]
  selected?: string
  label: string
  /** 每一行的 data-testid；缺省不加。 */
  testid?: (row: KTreeRow) => string
  /** 行进出时的淡入淡出（用户偏好减少动效时由样式关掉）。 */
  animate?: boolean
}>(), { selected: '', testid: undefined, animate: true })
const emit = defineEmits<{ select: [row: KTreeRow]; toggle: [row: KTreeRow] }>()

const root = ref<HTMLElement | null>(null)
// 只有一行在 Tab 顺序里：选中的那行，没有选中就第一行。
const tabKey = computed(() => (props.rows.some((r) => r.key === props.selected) ? props.selected : props.rows[0]?.key ?? ''))

function rowEls(): HTMLElement[] {
  return Array.from(root.value?.querySelectorAll<HTMLElement>('[role="treeitem"]') ?? [])
}
function focusRow(el: HTMLElement | undefined) {
  el?.focus({ preventScroll: false })
}

function onKey(e: KeyboardEvent, row: KTreeRow, index: number) {
  if (e.target !== e.currentTarget) return // 行内的按钮（「⋯」）自己处理按键
  const els = rowEls()
  if (e.key === 'ArrowDown') { e.preventDefault(); focusRow(els[index + 1]) }
  else if (e.key === 'ArrowUp') { e.preventDefault(); focusRow(els[index - 1]) }
  else if (e.key === 'Home') { e.preventDefault(); focusRow(els[0]) }
  else if (e.key === 'End') { e.preventDefault(); focusRow(els[els.length - 1]) }
  else if (e.key === 'ArrowRight') {
    e.preventDefault()
    if (row.expandable && !row.open) emit('toggle', row)
    else if (row.open && props.rows[index + 1]?.depth > row.depth) focusRow(els[index + 1])
  } else if (e.key === 'ArrowLeft') {
    e.preventDefault()
    if (row.expandable && row.open) emit('toggle', row)
    else {
      for (let i = index - 1; i >= 0; i--) if (props.rows[i].depth < row.depth) { focusRow(els[i]); break }
    }
  } else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); emit('select', row) }
}

/** 调用方在选中项变了（深链、搜索）之后把它滚进可视范围、并把焦点留在原处。 */
function reveal(key: string) {
  void nextTick(() => root.value?.querySelector<HTMLElement>(`[data-key="${CSS.escape(key)}"]`)?.scrollIntoView({ block: 'nearest' }))
}
defineExpose({ reveal })
</script>

<template>
  <div ref="root" class="kt" role="tree" :aria-label="label">
    <component :is="animate ? TransitionGroup : 'div'" v-bind="animate ? { tag: 'div', name: 'dt', class: 'kt-list' } : { class: 'kt-list' }">
      <div
        v-for="(r, i) in rows" :key="r.key" role="treeitem" class="wb-tree-row" :data-kind="r.kind" :data-key="r.key"
        :class="{ on: r.key === selected, open: !!r.open }" :style="{ '--d': r.depth }" :title="r.title ?? r.label"
        :aria-level="r.depth + 1" :aria-expanded="r.expandable ? !!r.open : undefined" :aria-selected="r.key === selected"
        :aria-current="r.key === selected ? 'true' : undefined" :tabindex="r.key === tabKey ? 0 : -1"
        :data-testid="testid?.(r)" @click="emit('select', r)" @keydown="onKey($event, r, i)"
      >
        <span class="chev" :class="{ open: !!r.open, none: !r.expandable }" aria-hidden="true" @click.stop="r.expandable && emit('toggle', r)"></span>
        <slot name="icon" :row="r"><i class="ic" aria-hidden="true"></i></slot>
        <span class="lb">{{ r.label }}</span>
        <span class="kt-trail"><slot name="trail" :row="r" /></span>
        <span class="kt-actions" @click.stop><slot name="actions" :row="r" /></span>
      </div>
    </component>
  </div>
</template>

<style scoped>
.kt-list { display: flex; flex-direction: column; gap: 1px; }
/* 不设定位到容器上：左栏选中块按行相对滚动区量位置，容器一定位就整体偏上一个表头。 */
.wb-tree-row {
  position: relative; z-index: 1; display: flex; align-items: center; gap: 6px; width: 100%; min-height: 30px;
  padding: 3px 6px 3px calc(6px + var(--d) * 14px); box-sizing: border-box;
  border-radius: 7px; font-size: 12.5px; color: var(--ink-2); text-align: left; cursor: pointer;
  transition: background-color .15s, color .15s;
  /* 每一层祖先一条竖向参考线 */
  background-image: repeating-linear-gradient(to right, transparent 0 12px, color-mix(in srgb, var(--azure-soft) 45%, var(--line)) 12px 13px, transparent 13px 14px);
  background-size: calc(var(--d) * 14px) 100%; background-repeat: no-repeat; background-position: 0 0;
}
.wb-tree-row:hover { background-color: color-mix(in srgb, var(--paper-3) 70%, transparent); }
.wb-tree-row.on { background-color: var(--azure-wash); color: var(--azure-strong); font-weight: 600; }
.wb-tree-row[data-kind="project"] { color: var(--ink); font-weight: 500; }
.wb-tree-row.on[data-kind="project"] { color: var(--azure-strong); font-weight: 600; }
.wb-tree-row:focus-visible { outline: 2px solid var(--azure-ghost); outline-offset: -2px; }
.lb { min-width: 0; flex: 1 1 auto; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.kt-trail { flex: none; display: inline-flex; align-items: center; gap: 6px; color: var(--ink-faint); font-size: 11px; font-weight: 400; font-variant-numeric: tabular-nums; }
.kt-trail:empty { display: none; }
/* 操作按钮：平时不占位置的透明度，悬停 / 聚焦到这一行才出现；触屏没有悬停，窄屏一直显示。 */
.kt-actions { flex: none; display: inline-flex; align-items: center; opacity: 0; transition: opacity .15s; }
.kt-actions:empty { display: none; }
.wb-tree-row:hover .kt-actions, .wb-tree-row:focus-within .kt-actions, .wb-tree-row.on .kt-actions { opacity: 1; }
@media (max-width: 760px), (hover: none) { .kt-actions { opacity: 1; } }
.chev { flex: none; width: 10px; height: 10px; position: relative; cursor: pointer; transition: transform .25s cubic-bezier(.34,1.56,.64,1); }
.chev::before { content: ''; position: absolute; left: 2px; top: 1px; width: 5px; height: 5px; border-right: 1.5px solid var(--ink-faint); border-bottom: 1.5px solid var(--ink-faint); transform: rotate(-45deg); }
.chev.open { transform: rotate(90deg); }
.chev.none { visibility: hidden; }
/* 目录图标：项目 / 文件夹（开合两态）/ 文档各一个，图形在 public/icons/wb/*.svg，这里只用 mask 着色。 */
.ic { flex: none; width: 15px; height: 15px; background: var(--ink-faint); -webkit-mask: var(--ic) center / contain no-repeat; mask: var(--ic) center / contain no-repeat; transition: background-color .15s; }
[data-kind="project"] .ic { --ic: url(/icons/wb/project.svg); background: var(--azure); }
[data-kind="folder"] .ic { --ic: url(/icons/wb/folder.svg); }
.wb-tree-row.open[data-kind="folder"] .ic { --ic: url(/icons/wb/folder-open.svg); }
[data-kind="doc"] .ic { --ic: url(/icons/wb/doc.svg); width: 14px; height: 14px; }
.wb-tree-row.on .ic, .wb-tree-row:hover .ic { background: var(--azure); }
.dt-enter-active, .dt-leave-active { transition: opacity .2s, transform .25s cubic-bezier(.22,1,.36,1); }
.dt-enter-from, .dt-leave-to { opacity: 0; transform: translateY(-4px); }
.dt-leave-active { position: absolute; width: 100%; }
@media (prefers-reduced-motion: reduce) { .wb-tree-row, .chev, .ic, .kt-actions, .dt-enter-active, .dt-leave-active { transition: none; } }
</style>
