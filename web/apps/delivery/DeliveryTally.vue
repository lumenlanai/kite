<script setup lang="ts">
// 验收结果的汇总：一条按比例分的横条，下面各种结果各几条；点一个只看它。
import { computed } from 'vue'
import { t } from './i18n'
import type { DeliveryItem, ItemStatus } from './types'
const props = defineProps<{ items: DeliveryItem[]; status: string }>()
const emit = defineEmits<{ 'update:status': [s: string] }>()
const ALL: ItemStatus[] = ['passed', 'failed', 'unknown', 'submitted', 'missing', 'todo']
const live = computed(() => props.items.filter((i) => !i.earlier))
const rows = computed(() => ALL.map((s) => ({ s, n: live.value.filter((i) => i.status === s).length })).filter((x) => x.n || x.s !== 'todo'))
</script>
<template>
  <section class="dt" data-testid="delivery-tally">
    <div class="dt-bar" aria-hidden="true"><i v-for="x in rows" :key="x.s" :data-status="x.s" :style="{ flexGrow: x.n }"></i></div>
    <div class="dt-row" role="group" :aria-label="t('delivery.col.status')">
      <button v-for="x in rows" :key="x.s" type="button" :data-status="x.s" :disabled="!x.n" :aria-pressed="status === x.s" @click="emit('update:status', status === x.s ? '' : x.s)"><i aria-hidden="true"></i><b>{{ x.n }}</b><span>{{ t(`delivery.item.${x.s}`) }}</span></button>
    </div>
  </section>
</template>
<style scoped>
.dt { flex: none; padding: 12px 16px 10px; }
.dt-bar { display: flex; gap: 2px; height: 8px; overflow: hidden; border-radius: 4px; background: var(--k-surface-2); }
.dt-bar i { flex: 0 1 0; transition: flex-grow .7s ease; }
[data-status] { --c: var(--k-line); }
[data-status='passed'] { --c: var(--k-ok-solid); }
[data-status='failed'] { --c: var(--k-bad-solid); }
[data-status='unknown'] { --c: var(--k-warn-solid); }
[data-status='submitted'] { --c: var(--k-accent-solid); }
[data-status='missing'] { --c: var(--k-accent-soft); }
.dt-bar i, .dt-row i { background: var(--c); }
.dt-row { display: flex; gap: 6px; margin: 8px 0 0 -8px; }
.dt-row button { display: inline-flex; align-items: center; gap: 7px; min-height: 32px; padding: 0 10px; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); font-size: 13px; white-space: nowrap; cursor: pointer; }
.dt-row button:hover:not(:disabled) { background: var(--k-surface-2); }
.dt-row button[aria-pressed='true'] { background: var(--k-accent-bg); color: var(--k-accent-strong); }
.dt-row button:disabled { color: var(--k-text-3); cursor: default; }
.dt-row button:disabled b { font-weight: 400; }
.dt-row i { width: 8px; height: 8px; border-radius: 50%; }
.dt-row b { font-weight: 650; font-variant-numeric: tabular-nums; }
@media (max-width: 1000px) { .dt-row { display: grid; grid-template-columns: repeat(3, auto); justify-content: space-between; gap: 2px; } }
@media (max-width: 680px) { .dt { padding: 12px 12px 8px; } .dt-row { margin: 6px 0 0; } .dt-row button { gap: 6px; padding: 0 4px; font-size: 12.5px; } }
</style>
