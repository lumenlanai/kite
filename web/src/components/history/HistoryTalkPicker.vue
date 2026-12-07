<script setup lang="ts">
// 对话选择浮层：已结束行动里成员 / 前任主持很多时，从按钮上往下展开一张清单（挂到 body，不进文档流）。
// 清单每次渲染 40 条，在浮层里滚到底再加 40 条；可按名称筛选。落位、点外面 / Esc 收起都在 AnchoredPopover。
import { computed, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { t } from '../../i18n'

export interface TalkPickItem {
  id: string
  label: string
  sub?: string
}

const props = defineProps<{ open: boolean; anchor: HTMLElement | null; items: TalkPickItem[]; current?: string; filterable?: boolean; testid?: string }>()
const emit = defineEmits<{ pick: [id: string]; close: [] }>()

const PAGE = 40
const query = ref('')
const shown = ref(PAGE)
watch(
  () => props.open,
  (open) => { if (open) { query.value = ''; shown.value = PAGE } },
)
watch(query, () => { shown.value = PAGE })

const matched = computed(() => {
  const q = query.value.trim().toLowerCase()
  return q ? props.items.filter((i) => i.label.toLowerCase().includes(q)) : props.items
})
const visible = computed(() => matched.value.slice(0, shown.value))

function onScroll(e: Event) {
  const el = e.currentTarget as HTMLElement
  if (el.scrollTop + el.clientHeight >= el.scrollHeight - 8 && shown.value < matched.value.length) shown.value += PAGE
}
</script>

<template>
  <AnchoredPopover :open="open" :anchor="anchor" :width="340" :testid="testid" initial-focus="input" role="listbox" @close="emit('close')">
    <div class="htp">
      <input v-if="filterable" v-model="query" class="htp-filter" type="text" :placeholder="t('history.record.filter')" :aria-label="t('history.record.filter')" data-testid="history-talk-filter" />
      <ul class="htp-list" @scroll="onScroll">
        <li v-for="i in visible" :key="i.id">
          <button type="button" class="htp-item" :class="{ on: i.id === current }" role="option" :aria-selected="i.id === current" data-testid="history-talk-item" @click="emit('pick', i.id)">
            <span class="htp-name">{{ i.label }}</span>
            <span v-if="i.sub" class="htp-sub">{{ i.sub }}</span>
          </button>
        </li>
        <li v-if="!visible.length" class="htp-none" data-testid="history-talk-nomatch">{{ t('history.record.noMatch') }}</li>
      </ul>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.htp { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.htp-filter { box-sizing: border-box; width: 100%; padding: 5px 9px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font-size: 12px; }
.htp-list { margin: 0; padding: 0; list-style: none; max-height: min(320px, 50vh); overflow-y: auto; }
.htp-item { display: flex; flex-direction: column; gap: 1px; width: 100%; padding: 6px 9px; border: 0; border-radius: 8px; background: transparent; color: var(--ink); text-align: left; font-size: 12px; cursor: pointer; }
.htp-item:hover, .htp-item:focus-visible { background: var(--paper-3); }
.htp-item.on { color: var(--azure-strong); }
.htp-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.htp-sub { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-faint); font-size: 11px; }
.htp-none { padding: 10px 9px; color: var(--ink-faint); font-size: 12px; }
</style>
