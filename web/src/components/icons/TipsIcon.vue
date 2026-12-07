<script setup lang="ts">
// 使用小技巧图标（灯泡 line 风格，单色 currentColor + :size）—— 终端工具栏「小技巧」入口。
// 与 BellIcon / GearIcon 同一 line 图标族（禁 emoji，独立 SVG 组件、不内联）。
withDefaults(defineProps<{ size?: number | string }>(), { size: 15 })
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
    <path d="M9 18h6" />
    <path d="M10 21h4" />
    <path d="M12 3a6 6 0 0 0-4 10.5c.7.7 1 1.2 1 2.5h6c0-1.3.3-1.8 1-2.5A6 6 0 0 0 12 3Z" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
