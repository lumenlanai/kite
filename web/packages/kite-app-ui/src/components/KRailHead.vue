<script setup lang="ts">
// 左栏头：应用图标 + 标题 + 副标题。
defineProps<{ title: string; sub?: string; icon?: string }>()
</script>

<template>
  <div class="k-rail-head" data-testid="k-rail-head">
    <img v-if="icon" class="k-rail-icon" :src="icon" alt="" />
    <b>{{ title }}</b>
    <span v-if="sub">{{ sub }}</span>
  </div>
</template>
