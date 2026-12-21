<script setup lang="ts">
// 左栏分组标题（菱形分组标）。
defineProps<{ label: string; count?: number | string }>()
</script>

<template>
  <p class="k-rail-group" data-testid="k-rail-group">
    {{ label }}
    <span v-if="count !== undefined" class="k-rail-cnt">{{ count }}</span>
  </p>
</template>
