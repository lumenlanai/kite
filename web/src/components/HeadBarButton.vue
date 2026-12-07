<script setup lang="ts">
// 会话页头（CompanionHead 的操作槽）里的描边小按钮：「换成对话模式 / 换成极客模式」与「更多」共用这一份样式，
// 两种模式下页头按钮同高、同字号、同内边距。docked：并进页头那一行（内边距收窄）；不给就是旧会话页舞台顶上的尺寸。
defineProps<{ docked?: boolean }>()
</script>

<template>
  <button type="button" class="head-bar-btn" :class="{ docked }"><slot /></button>
</template>

<style scoped>
.head-bar-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12.5px;
  font-weight: 600;
  color: var(--azure);
  background: var(--azure-wash);
  border: 1px solid var(--azure-soft);
  border-radius: 8px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.head-bar-btn.docked { padding: 3px 10px; }
.head-bar-btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.head-bar-btn:hover {
  border-color: var(--azure);
  background: var(--paper-2);
}
</style>
