<script setup lang="ts">
// 费用块：四格 + 明细一行 + 更新时间。读不到时四格原位显示「—」（连不上但读到过时显示上次读到的数），原因占明细那一行，区块高度不变。
import { computed } from 'vue'
import { opsMoney } from './format'
import { t, type MessageKey } from './i18n'
import { useOpsState } from './ops'

const ops = useOpsState()
const billing = computed(() => ops.cur?.billing)
/** 手里有上次读到的数：才说得上「上次读到」和更新时间。 */
const hasFigures = computed(() => !!(billing.value?.balance || billing.value?.monthToDate))
const code = computed<MessageKey>(() => (ops.cur?.pending ? 'ops.loading' : billing.value?.status === 'permission_denied' ? 'ops.bill.denied' : billing.value?.status === 'unsupported' ? 'ops.bill.unsupported' : hasFigures.value ? 'ops.bill.unreachable' : 'ops.bill.unread'))
const updated = (iso: string) => {
  const m = Math.round((Date.now() - Date.parse(iso)) / 60000)
  return m < 1 ? t('ops.bill.updatedNow') : t('ops.bill.updated', { n: m })
}
const items = computed(() => billing.value?.items ?? [])
</script>

<template>
  <div class="ops-bill" data-testid="ops-billing">
    <template v-if="billing?.status === 'ok'">
      <div class="ops-kv"><span>{{ t('ops.bill.balance') }}</span><b>{{ opsMoney(billing.balance) }}</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.month') }}</span><b>{{ opsMoney(billing.monthToDate) }}</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.forecast') }}</span><b>{{ opsMoney(billing.forecast) }}</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.last') }}</span><b>{{ opsMoney(billing.lastMonth) }}</b></div>
      <div class="ops-items" :title="items.map((i) => `${i.label} ${opsMoney(i.amount)}`).join('\n')">
        <span v-for="i in items.slice(0, 4)" :key="i.label">{{ i.label }} {{ opsMoney(i.amount) }}</span>
        <span v-if="items.length > 4" class="k-dim">{{ t('ops.bill.more', { n: items.length }) }}</span>
      </div>
      <span class="ops-fresh">{{ updated(billing.fetchedAt) }}</span>
    </template>
    <template v-else>
      <div class="ops-kv"><span>{{ t('ops.bill.balance') }}</span><b class="k-dim">{{ opsMoney(billing?.balance) }}</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.month') }}</span><b class="k-dim">{{ opsMoney(billing?.monthToDate) }}</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.forecast') }}</span><b class="k-dim">—</b></div>
      <div class="ops-kv"><span>{{ t('ops.bill.last') }}</span><b class="k-dim">—</b></div>
      <div class="ops-items ops-miss" data-testid="ops-billing-unavailable">{{ t(code) }}</div>
      <span class="ops-fresh">{{ billing?.status === 'unreachable' && hasFigures && billing.fetchedAt ? updated(billing.fetchedAt) : '' }}</span>
    </template>
  </div>
</template>

<style scoped>
.ops-bill { position: relative; display: flex; flex-wrap: wrap; gap: 10px 28px; min-height: 86px; padding: 12px 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-surface); }
.ops-kv { display: flex; flex-direction: column; gap: 2px; }
.ops-kv span { color: var(--k-text-3); font-size: 12px; }
.ops-kv b { font-size: 18px; font-weight: 650; font-variant-numeric: tabular-nums; }
.ops-items { display: flex; flex: 1 0 100%; flex-wrap: nowrap; gap: 14px; height: 20px; overflow: hidden; color: var(--k-text-2); font-size: 12px; line-height: 20px; white-space: nowrap; }
.ops-miss { display: block; text-overflow: ellipsis; }
.ops-fresh { position: absolute; top: 12px; right: 16px; color: var(--k-text-3); font-size: 12px; white-space: nowrap; }
@media (max-width: 960px) {
  /* 四格占满一行时右上角没有空位：更新时间放到明细那一行的右端，明细让出这一段。 */
  .ops-fresh { top: auto; bottom: 12px; line-height: 20px; }
  .ops-items:has(+ .ops-fresh:not(:empty)) { flex-basis: calc(100% - 140px); margin-right: 140px; }
}
</style>
