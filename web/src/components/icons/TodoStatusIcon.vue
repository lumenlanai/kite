<script setup lang="ts">
// 任务清单状态图标：与 Kite 既有 icons/ 统一的 16px line 风格、currentColor 随主题。
// 三态共用圆角方框骨架，待办为空框、进行中为向右推进箭头、完成为对勾；禁止 Unicode/emoji。
import { computed } from 'vue'

const props = withDefaults(defineProps<{ status?: string; size?: number | string }>(), {
  status: 'pending',
  size: 14,
})

const normalized = computed<'pending' | 'in_progress' | 'completed'>(() => {
  if (props.status === 'completed' || props.status === 'in_progress') return props.status
  return 'pending'
})
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 16 16"
    fill="none"
    stroke="currentColor"
    stroke-width="1.45"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
    data-testid="todo-status-icon"
    :data-status="normalized"
  >
    <rect x="2.15" y="2.15" width="11.7" height="11.7" rx="2.7" />
    <path
      v-if="normalized === 'completed'"
      class="todo-status-check"
      d="m4.75 8.15 2.05 2.05 4.45-4.45"
    />
    <path
      v-else-if="normalized === 'in_progress'"
      class="todo-status-progress"
      d="M4.75 8h6.5m-2.1-2.1L11.25 8l-2.1 2.1"
    />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
