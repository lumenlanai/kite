<script setup lang="ts">
// 列表行：columns 是 grid-template-columns 的值；clickable 时整行可点、可用回车触发。
defineProps<{ columns?: string; clickable?: boolean }>()
const emit = defineEmits<{ click: [event: Event] }>()
</script>

<template>
  <div
    class="k-row" :class="{ 'is-click': clickable }" role="listitem" data-testid="k-row" :style="columns ? { gridTemplateColumns: columns } : undefined"
    :tabindex="clickable ? 0 : undefined" @click="clickable && emit('click', $event)" @keydown.enter="clickable && emit('click', $event)"
  >
    <slot />
  </div>
</template>
