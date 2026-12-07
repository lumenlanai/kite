<script setup lang="ts">
// 记忆列表左侧的目录树：展开 / 收起、缩进竖线、顶层区域同星图的色点、右对齐条数与待复核标记。
// 树本身是共享的 ui/KTree：这里只管哪些文件夹开着、选中谁，以及色点和条数这两处自己的画法。
import { computed, nextTick, ref, watch } from 'vue'
import KTree, { type KTreeRow } from './ui/KTree.vue'
import { REGION_TONES_DARK, REGION_TONES_LIGHT, regionToneIndex } from '../api/memoryPalette'
import { t } from '../i18n'

const props = defineProps<{
  folders: string[]
  counts: Record<string, number>
  selected: string
  total: number
  label: (value: string) => string
  names?: Record<string, string>
}>()
const emit = defineEmits<{ select: [folder: string] }>()

interface Row { folder: string; name: string; depth: number; hasChildren: boolean }
const tops = computed(() => props.folders.filter(folder => !folder.includes('/')))
const childrenOf = computed(() => {
  const map = new Map<string, string[]>()
  for (const folder of props.folders) {
    const parent = folder.includes('/') ? folder.slice(0, folder.lastIndexOf('/')) : ''
    map.set(parent, [...(map.get(parent) ?? []), folder])
  }
  for (const list of map.values()) list.sort((a, b) => a.localeCompare(b))
  return map
})
// 默认展开顶层；选中一项时连同它的祖先一起展开，选中项与它的下一层总看得见。
const expanded = ref(new Set<string>())
watch(tops, value => { for (const folder of value) expanded.value.add(folder) }, { immediate: true })
watch(() => props.selected, folder => {
  const parts = folder.split('/')
  for (let i = 1; i <= parts.length; i++) expanded.value.add(parts.slice(0, i).join('/'))
}, { immediate: true })
// 选中项滚进目录栏的可视范围（只滚目录栏自己，不带动整页）。
const root = ref<HTMLElement | null>(null)
watch(() => props.selected, folder => {
  void nextTick(() => {
    const row = root.value?.querySelector<HTMLElement>(`[data-key="${CSS.escape(folder)}"]`)
    let pane = root.value?.parentElement ?? null
    while (pane && !/(auto|scroll)/.test(getComputedStyle(pane).overflowY)) pane = pane.parentElement
    if (!row || !pane || pane === document.scrollingElement) return
    const top = row.getBoundingClientRect().top - pane.getBoundingClientRect().top + pane.scrollTop
    if (top < pane.scrollTop || top + row.offsetHeight > pane.scrollTop + pane.clientHeight) pane.scrollTop = Math.max(0, top - pane.clientHeight / 2)
  })
})
const rows = computed(() => {
  const out: Row[] = []
  const walk = (parent: string, depth: number) => {
    for (const folder of childrenOf.value.get(parent) ?? []) {
      const hasChildren = (childrenOf.value.get(folder) ?? []).length > 0
      out.push({ folder, name: props.names?.[folder] ?? folder.split('/').at(-1) ?? folder, depth, hasChildren })
      if (hasChildren && expanded.value.has(folder)) walk(folder, depth + 1)
    }
  }
  walk('', 0)
  return out
})
const treeRows = computed<KTreeRow[]>(() =>
  rows.value.map((row) => ({ key: row.folder, label: props.label(row.name), depth: row.depth, kind: 'folder', expandable: row.hasChildren, open: expanded.value.has(row.folder) })),
)
function toggle(folder: string) {
  const next = new Set(expanded.value)
  if (next.has(folder)) next.delete(folder)
  else next.add(folder)
  expanded.value = next
}
function toneVars(folder: string) {
  const index = regionToneIndex(folder, tops.value)
  return { '--tone-light': REGION_TONES_LIGHT[index], '--tone-dark': REGION_TONES_DARK[index] }
}
</script>

<template>
  <nav ref="root" class="tree" :aria-label="t('memory.library.folder')">
    <button type="button" class="tree-all" :class="{ on: !selected }" :aria-current="!selected ? 'true' : undefined" @click="emit('select', '')">
      <span class="tree-glyph" aria-hidden="true"></span>
      <span class="tree-name">{{ t('memory.graph.root') }}</span>
      <span class="tree-count">{{ total }}</span>
    </button>
    <KTree
      :rows="treeRows" :selected="selected" :label="t('memory.library.folder')" :animate="false"
      :testid="(r) => `memory-folder-${r.key}`" @select="(r) => emit('select', r.key)" @toggle="(r) => toggle(r.key)"
    >
      <template #icon="{ row }"><span class="tree-dot" :class="{ small: row.depth > 0 }" :style="toneVars(row.key)" aria-hidden="true"></span></template>
      <template #trail="{ row }"><span class="tree-count">{{ counts[row.key] ?? 0 }}</span></template>
    </KTree>
  </nav>
</template>

<style scoped>
.tree{display:flex;flex-direction:column;gap:2px;min-width:0}
.tree-all{display:flex;align-items:center;gap:2px;width:100%;min-height:32px;text-align:start;padding:0 8px 0 6px;border:0;border-radius:8px;background:transparent;font:inherit;font-size:13px;font-weight:600;color:var(--ink);cursor:pointer;margin-bottom:4px}
.tree-all:hover{background:rgba(var(--scrollbar-rgb),.08)}
.tree-all.on{background:var(--azure-wash)}
.tree-glyph{width:10px;height:10px;margin:0 7px 0 4px;border-radius:50%;flex-shrink:0;background:radial-gradient(circle at 35% 35%,#fff,#F6C877 70%);box-shadow:0 0 8px rgba(246,200,119,.7)}
.tree-dot{--tone:var(--tone-light);width:9px;height:9px;border-radius:50%;flex-shrink:0;background:radial-gradient(circle at 35% 35%,color-mix(in srgb,var(--tone) 40%,#fff),var(--tone) 70%);box-shadow:0 0 6px color-mix(in srgb,var(--tone) 60%,transparent)}
.tree-dot.small{width:6px;height:6px;box-shadow:none;opacity:.85}
:root[data-theme='dark'] .tree-dot{--tone:var(--tone-dark)}
.tree-name{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.tree-count{margin-left:auto;padding-left:6px;font-size:11px;color:var(--ink-faint);font-variant-numeric:tabular-nums;font-weight:400}
.tree button:focus-visible{outline:2px solid var(--azure);outline-offset:-2px}
</style>
