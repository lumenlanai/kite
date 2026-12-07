<script setup lang="ts">
// 长列表底部的三态：加载中 / 加载失败（可重试）/ 到底了。配合 composables/useCursorPager.ts 使用，文案在 pager.* 里，各列表不要自己再写一套。
import { t } from '../i18n'

defineProps<{
  loading: boolean
  failed: boolean
  done: boolean
  /** 已显示的行数；到底了但一行都没有时不显示「到底了」（由列表自己的空态说话）。 */
  count: number
}>()
const emit = defineEmits<{ retry: [] }>()
</script>

<template>
  <div v-if="failed" class="pf pf-failed" role="alert" data-testid="pager-failed">
    <span>{{ t('pager.failed') }}</span>
    <button type="button" class="pf-retry" data-testid="pager-retry" @click="emit('retry')">{{ t('pager.retry') }}</button>
  </div>
  <div v-else-if="loading" class="pf" role="status" data-testid="pager-loading">{{ t('pager.loading') }}</div>
  <div v-else-if="done && count > 0" class="pf" data-testid="pager-end">{{ t('pager.end') }}</div>
</template>

<style scoped>
/* 三态同一个固定高度：拉页前后列表区域不抖（加载中 → 到底 / 失败时高度不变）。 */
.pf {
  box-sizing: border-box;
  height: 32px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 12px;
  line-height: 1.4;
  color: var(--ink-faint);
}
.pf-failed {
  color: var(--vermilion);
}
.pf-retry {
  margin-left: 8px;
  border: none;
  background: none;
  color: var(--ink-2);
  font: inherit;
  text-decoration: underline;
  cursor: pointer;
}
</style>
