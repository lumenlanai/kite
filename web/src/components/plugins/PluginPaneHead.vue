<script setup lang="ts">
// 插件页签右栏的标题行：（可选的「‹ 返回」）+ 标题 + 状态胶囊 + 右侧操作。
// 标题允许换行、不截断；状态胶囊定宽不被挤压；右侧操作与关闭键不在同一行（关闭在设置弹框底栏）。
import { pt } from './pluginText'

defineProps<{ title: string; back?: boolean; tag?: { text: string; cls: string } }>()
const emit = defineEmits<{ back: [] }>()
</script>

<template>
  <header class="pph">
    <button v-if="back" type="button" class="pph-back" data-testid="plugin-back" @click="emit('back')">
      <span class="pph-chev" aria-hidden="true">‹</span>{{ pt('plugins.add.back') }}
    </button>
    <div class="pph-t">
      <h3 data-testid="plugin-pane-title">{{ title }}</h3>
      <span v-if="tag" class="wb-tag pph-tag" :class="tag.cls" data-testid="plugin-state">{{ tag.text }}</span>
    </div>
    <div v-if="$slots.default" class="pph-r"><slot /></div>
  </header>
</template>

<style scoped>
.pph { display: flex; align-items: flex-start; gap: 10px 12px; flex-wrap: wrap; padding: 14px 18px 12px; border-bottom: 1px solid var(--line-2); }
.pph-back { flex: none; display: inline-flex; align-items: center; gap: 2px; height: 28px; margin-left: -6px; padding: 0 8px 0 4px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.pph-back:hover { background: var(--paper-3); color: var(--ink); }
.pph-chev { font-size: 18px; line-height: 1; }
.pph-t { flex: 1 1 200px; min-width: 0; display: flex; align-items: center; flex-wrap: wrap; gap: 4px 10px; min-height: 28px; }
.pph-t h3 { margin: 0; min-width: 0; color: var(--ink); font-size: 15px; font-weight: 600; line-height: 1.45; overflow-wrap: anywhere; line-break: strict; }
.pph-tag { flex: none; min-width: 4.5em; justify-content: center; }
.pph-r { flex: none; display: flex; align-items: center; gap: 8px; margin-left: auto; }
</style>
