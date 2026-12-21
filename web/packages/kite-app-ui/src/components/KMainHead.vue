<script setup lang="ts">
// 主区标题栏：当前选中的名字、副说明，右侧放合计与操作。
defineProps<{ title: string; sub?: string }>()
</script>

<template>
  <header class="k-main-head" data-testid="k-main-head">
    <h2 data-testid="k-main-title">{{ title }}</h2>
    <span v-if="sub" class="k-main-sub">{{ sub }}</span>
    <slot />
    <div v-if="$slots.actions" class="k-main-actions"><slot name="actions" /></div>
  </header>
</template>
