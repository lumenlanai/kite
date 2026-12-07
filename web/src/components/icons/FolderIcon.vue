<script setup lang="ts">
// 文件夹图标：定制内联 SVG，替换原 📁 emoji。size + currentColor 随主题。
withDefaults(defineProps<{ size?: number | string; open?: boolean }>(), { size: 16, open: false })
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
    <path
      v-if="open"
      d="M3 7a2 2 0 0 1 2-2h3.6a2 2 0 0 1 1.4.6L11.6 7H19a2 2 0 0 1 2 2v.5H7.5a2 2 0 0 0-1.9 1.4L3.2 18Z"
    />
    <path v-else d="M3 6a2 2 0 0 1 2-2h3.6a2 2 0 0 1 1.4.6L11.6 6H19a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2Z" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
