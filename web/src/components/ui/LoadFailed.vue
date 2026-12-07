<script setup lang="ts">
// 读取失败态：一句话说清读不到什么，旁边一颗套了统一样式的「重试」。
// 页面里「读不到 + 重试」都用它，不再各写一份浏览器原生样式的按钮。重试没有意义的读不到（不给 retryLabel）只说那句话、不放按钮。
withDefaults(defineProps<{ message: string; retryLabel?: string; busy?: boolean; testid?: string }>(), { retryLabel: undefined, busy: false, testid: 'load-failed' })
const emit = defineEmits<{ retry: [] }>()
</script>

<template>
  <div class="lf" role="alert" :data-testid="testid">
    <p class="lf-msg">{{ message }}</p>
    <button v-if="retryLabel" type="button" class="wb-btn lf-retry" :disabled="busy" :data-testid="`${testid}-retry`" @click="emit('retry')">{{ retryLabel }}</button>
  </div>
</template>

<style scoped>
.lf { display: flex; align-items: center; flex-wrap: wrap; gap: 10px 12px; padding: 14px 16px; color: var(--ink-2); font-size: 13.5px; }
.lf-msg { margin: 0; min-width: 0; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.lf-retry { flex: none; }
</style>
