<script setup lang="ts">
// 插件页签右栏的标题行：（可选的返回图标按钮）+ 标题 + 状态胶囊 + 右侧操作。
// 标题允许换行、不截断；状态胶囊定宽不被挤压；右侧操作与关闭键不在同一行（关闭在设置弹框底栏）。
import { pt } from './pluginText'

defineProps<{ title: string; back?: boolean; tag?: { text: string; cls: string } }>()
const emit = defineEmits<{ back: [] }>()
</script>

<template>
  <header class="pph">
    <button v-if="back" type="button" class="pph-back" :title="pt('plugins.add.back')" :aria-label="pt('plugins.add.back')" data-testid="plugin-back" @click="emit('back')">
      <i class="wb-ico" style="--src: url(/icons/wb/chev-left.svg)" aria-hidden="true"></i>
    </button>
    <div class="pph-t">
      <h3 data-testid="plugin-pane-title">{{ title }}</h3>
      <span v-if="tag" class="wb-tag pph-tag" :class="tag.cls" data-testid="plugin-state">{{ tag.text }}</span>
    </div>
    <div v-if="$slots.default" class="pph-r"><slot /></div>
  </header>
</template>

<style scoped>
.pph { display: flex; align-items: flex-start; gap: 10px 8px; flex-wrap: wrap; padding: 14px 18px 12px; border-bottom: 1px solid var(--line-2); }
.pph-back { flex: none; display: grid; place-items: center; width: 28px; height: 28px; margin-left: -6px; padding: 0; border: 0; border-radius: 8px; background: none; color: var(--ink-2); cursor: pointer; }
.pph-back:hover { background: var(--paper-3); color: var(--ink); }
.pph-back:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.pph-back .wb-ico { width: 18px; height: 18px; }
.pph-t { flex: 1 1 200px; min-width: 0; display: flex; align-items: center; flex-wrap: wrap; gap: 4px 10px; min-height: 28px; }
/* 行高 22 + 上下各 3 = 28：标题折成几行，第一行都和返回按钮对齐。 */
.pph-t h3 { margin: 0; padding: 3px 0; min-width: 0; color: var(--ink); font-size: 15px; font-weight: 600; line-height: 22px; overflow-wrap: anywhere; line-break: strict; }
.pph-tag { flex: none; min-width: 4.5em; justify-content: center; }
.pph-r { flex: none; display: flex; align-items: center; gap: 8px; margin-left: auto; }
</style>
