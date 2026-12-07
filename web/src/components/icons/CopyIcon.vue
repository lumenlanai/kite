<script setup lang="ts">
// 复制图标：定制内联 SVG（对齐 icons/ 既有图标组件范式，如 FolderIcon.vue），
// size + currentColor 随主题。check=true 时切换为对勾（复制成功瞬时反馈）。
withDefaults(defineProps<{ size?: number | string; check?: boolean }>(), { size: 15, check: false })
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="1.7"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
  >
    <path v-if="check" d="M4 12.5 9 17.5 20 6.5" />
    <template v-else>
      <rect x="9" y="9" width="11" height="11" rx="2" />
      <path d="M6 15H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h8a2 2 0 0 1 2 2v1" />
    </template>
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
