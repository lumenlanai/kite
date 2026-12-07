<script setup lang="ts">
// 信封图标：内联 SVG 单一来源 + currentColor 随主题（与 icons/ 既有约定一致）。
// 用于顶栏常驻「联系我们」入口。
withDefaults(defineProps<{ size?: number | string }>(), { size: 16 })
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
    <rect x="3" y="5" width="18" height="14" rx="2" />
    <path d="M3.5 7l8.5 6 8.5-6" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
