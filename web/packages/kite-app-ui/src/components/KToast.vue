<script setup lang="ts">
// 浮层提示：固定在顶部居中，出现与消失都不影响页面里任何内容的位置与高度。用 toast() 发。
import { toastItems } from '../toast'
</script>

<template>
  <div class="k-toasts" aria-live="polite" data-testid="k-toasts">
    <div v-for="item in toastItems" :key="item.id" class="k-toast" :class="item.tone !== 'info' ? `is-${item.tone}` : ''" role="status" data-testid="k-toast">{{ item.message }}</div>
  </div>
</template>
