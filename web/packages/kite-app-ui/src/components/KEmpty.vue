<script setup lang="ts">
// 空态：替换内容本身（居中一句话 + 可选按钮），不是插在内容旁边的提示条。
defineProps<{ title?: string; text?: string }>()
</script>

<template>
  <section class="k-empty" data-testid="k-empty">
    <h2 v-if="title">{{ title }}</h2>
    <p v-if="text">{{ text }}</p>
    <slot />
    <div v-if="$slots.actions" class="k-empty-actions"><slot name="actions" /></div>
  </section>
</template>
