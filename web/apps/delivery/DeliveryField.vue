<script setup lang="ts">
// 表单的一行：标签、输入、一行固定高度的错误位（报错前后下面的内容不动）。
defineProps<{ label: string; error?: string }>()
</script>

<template>
  <label class="lf">
    <span class="lf-label">{{ label }}</span>
    <slot />
    <span class="lf-err" role="alert">{{ error }}</span>
  </label>
</template>

<style scoped>
.lf { display: block; }
.lf-label { display: block; margin-bottom: 4px; color: var(--k-text-2); font-size: 12.5px; font-weight: 500; }
.lf-err { display: block; height: 18px; overflow: hidden; color: var(--k-bad); font-size: 12px; line-height: 18px; text-overflow: ellipsis; white-space: nowrap; }
</style>
