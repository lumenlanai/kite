<script setup lang="ts">
// 折叠/展开箭头图标：内联 SVG 单一来源 + currentColor 随主题（与 icons/ 既有约定一致，
// 替换裸字符 ◀/▶）。dir 控制朝向，旋转基准为右向 chevron。
withDefaults(defineProps<{ size?: number | string; dir?: 'left' | 'right' | 'up' | 'down' }>(), {
  size: 16,
  dir: 'right',
})
const rot: Record<'left' | 'right' | 'up' | 'down', number> = { right: 0, down: 90, left: 180, up: 270 }
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="2"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
    :style="{ transform: `rotate(${rot[dir]}deg)` }"
  >
    <path d="M9 6l6 6-6 6" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
