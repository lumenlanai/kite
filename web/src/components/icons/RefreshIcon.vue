<script setup lang="ts">
// 刷新图标（line 风格）。size + currentColor，与 GearIcon 同一套画法。
withDefaults(defineProps<{ size?: number | string }>(), { size: 14 })
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="1.9"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
  >
    <path d="M20 11a8 8 0 1 0-.6 4" />
    <path d="M20 4v7h-7" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
