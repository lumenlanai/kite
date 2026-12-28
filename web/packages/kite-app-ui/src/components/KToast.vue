<script setup lang="ts">
// 浮层提示：固定在顶部居中，出现与消失都不影响页面里任何内容的位置与高度。用 toast() 发；可带一个动作按钮。
import { dismissToast, toastItems, type ToastItem } from '../toast'

function press(item: ToastItem) {
  item.action?.run()
  dismissToast(item.id)
}
</script>

<template>
  <div class="k-toasts" aria-live="polite" data-testid="k-toasts">
    <div
      v-for="item in toastItems" :key="item.id" class="k-toast" :class="[item.tone !== 'info' ? `is-${item.tone}` : '', { 'has-act': !!item.action }]"
      role="status" data-testid="k-toast"
    >
      <span>{{ item.message }}</span>
      <button v-if="item.action" type="button" class="k-toast-act" data-testid="k-toast-act" @click="press(item)">{{ item.action.label }}</button>
    </div>
  </div>
</template>
