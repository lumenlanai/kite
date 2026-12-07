<script setup lang="ts">
// 会员中心入口图标（皇冠，line 风格）。size + currentColor，与 Chart/Gear/Bell 同体系单色 SVG。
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
    <path d="M3 7l4 4 5-7 5 7 4-4-2 12H5L3 7z" />
    <path d="M5 20h14" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
