<script setup lang="ts">
// 游标分页的翻页条：上一页 · 第 n 页 · 下一页。服务端只给「下一页的游标」，所以只能一页一页翻，不显示总页数。
// 固定 32px 高（与 PagerFooter 同高）：翻页、加载、失败时高度不变，列表区域不抖。配合上层自己维护的游标栈使用。
import { t } from '../i18n'

defineProps<{
  /** 当前第几页（从 1 起）。 */
  page: number
  hasPrev: boolean
  hasNext: boolean
  /** 正在取页：两个按钮都置灰，避免连点。 */
  busy?: boolean
}>()
const emit = defineEmits<{ prev: []; next: [] }>()
</script>

<template>
  <nav class="cpn" data-testid="cursor-page-nav">
    <button type="button" class="cpn-btn" :disabled="!hasPrev || busy" data-testid="cursor-page-prev" @click="emit('prev')">{{ t('pagination.prev') }}</button>
    <span class="cpn-page" data-testid="cursor-page-no">{{ t('pagination.page', { n: page }) }}</span>
    <button type="button" class="cpn-btn" :disabled="!hasNext || busy" data-testid="cursor-page-next" @click="emit('next')">{{ t('pagination.next') }}</button>
  </nav>
</template>

<style scoped>
.cpn {
  box-sizing: border-box;
  height: 32px;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 14px;
  font-size: 12px;
  color: var(--ink-faint);
}
.cpn-page { min-width: 56px; text-align: center; font-variant-numeric: tabular-nums; }
.cpn-btn {
  height: 28px;
  padding: 0 10px;
  border: none;
  background: none;
  color: var(--azure-ink);
  font: inherit;
  text-decoration: underline;
  text-underline-offset: 3px;
  cursor: pointer;
  white-space: nowrap;
}
.cpn-btn:disabled { color: var(--ink-faint); text-decoration: none; cursor: default; }
.cpn-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
</style>
