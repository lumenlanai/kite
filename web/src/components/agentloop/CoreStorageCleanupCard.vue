<script setup lang="ts">
// 清除卡（kind=storage_cleanup）在核心网页里的样子：没有云版卡体时用它，比如删电脑时勾选了「同时清除」之后出的那张。
// 一张卡三种样子：待决（确认清除 / 不清除）、已确认还在清除（再看一次结果）、有了结局（知道了）。
// 结局只在卡自己的状态行和按钮行原位替换，卡的外框与相邻的卡都不动；失败和读取失败走 store 的浮层，不往卡的上下插提示。
import { computed, ref } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { t } from '../../i18n'
import type { DecisionView } from '../../wire/events'
import type { Cleanup, StorageCleanupGroup } from '../../api/storageTypes'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()

const d = computed(() => props.decision)
const sc = computed<Cleanup>(() => d.value.storageCleanup!)
const group = computed<StorageCleanupGroup | undefined>(() => sc.value.group)
const total = computed(() => group.value?.items ?? sc.value.items.length)
const asked = computed(() => agoText(d.value.createdAt))
const title = computed(() => t('storageCard.title', { n: total.value }))

const live = computed(() => d.value.status === 'pending')
const acting = computed(() => decisions.isBusy(d.value.id) || !!decisions.storageActing[d.value.id])
const rechecking = computed(() => !!decisions.storageRechecking[d.value.id])

// 内容可能在别处被引用时，要先勾一下才能确认（与网页里的预览对话框同一道门）。
const needAck = computed(() => sc.value.externalRefsUnknown || sc.value.items.some((x) => (x.refs?.length ?? 0) > 0))
const ack = ref(false)

const failedCount = computed(() => sc.value.job?.failed ?? sc.value.results.filter((x) => x.state !== 'purged' && x.state !== 'trashed').length)
const unverified = computed(() => sc.value.results.some((x) => x.error === 'storage_archive_unverified'))

type Stage = 'pending' | 'deleting' | 'final'
const stage = computed<Stage>(() => {
  if (live.value) return 'pending'
  const st = sc.value.state
  if (st === 'confirmed' || st === 'executing') return 'deleting'
  if (['done', 'partially_failed', 'failed', 'rejected', 'expired', 'stale'].includes(st)) return 'final'
  return d.value.status === 'expired' ? 'final' : 'deleting'
})

const status = computed(() => {
  switch (sc.value.state) {
    case 'confirmed':
    case 'executing':
      return t('storageCard.deleting')
    case 'done':
      return t('storageCard.done')
    case 'partially_failed':
      return t('storageCard.partial', { k: failedCount.value })
    case 'failed':
      return t(unverified.value ? 'storageCard.unverified' : 'storageCard.failed')
    case 'rejected':
      return t('storageCard.rejected')
    case 'stale':
      return t('storageCard.stale')
    default:
      return d.value.status === 'expired' ? t('storageCard.expired') : t('storageCard.deleting')
  }
})
const tone = computed(() => (sc.value.state === 'done' ? 'done' : sc.value.state === 'partially_failed' || sc.value.state === 'failed' ? 'warn' : 'info'))

function answer(action: 'confirm' | 'reject') {
  if (acting.value || !live.value) return
  void decisions.answerStorageCleanup(d.value.id, action, ack.value)
}
</script>

<template>
  <article class="dc csc" :class="{ 'dc-settled': !live }" data-testid="decision-card" data-kind="storage_cleanup" :data-status="d.status" :data-stage="stage" :aria-busy="acting || rechecking || undefined">
    <div class="dc-meta">
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p class="dc-question" :title="title" data-testid="csc-title">{{ title }}</p>

    <!-- 中间这一块三种样子都占同一块地方：待决时是提示与引用确认，之后换成状态行。 -->
    <div class="csc-body">
      <template v-if="stage === 'pending'">
        <p class="csc-hint" data-testid="csc-hint">{{ t('storageCard.hint') }}</p>
        <label v-if="needAck" class="csc-ack">
          <input v-model="ack" type="checkbox" data-testid="csc-ack-refs" :disabled="acting" />
          <span>{{ t('storageCard.ackRefs') }}</span>
        </label>
      </template>
      <p v-else class="csc-status" :data-tone="tone" role="status" data-testid="csc-status">{{ status }}</p>
    </div>

    <div class="csc-foot">
      <template v-if="stage === 'pending'">
        <button type="button" class="dc-opt" :disabled="acting" data-testid="csc-reject" @click="answer('reject')">{{ t('storageCard.reject') }}</button>
        <button type="button" class="dc-opt dc-yes" :disabled="acting || (needAck && !ack)" data-testid="csc-confirm" @click="answer('confirm')">{{ t('storageCard.confirm') }}</button>
      </template>
      <button v-else-if="stage === 'deleting'" type="button" class="dc-opt" :disabled="rechecking" data-testid="csc-recheck" @click="decisions.recheckStorageCleanup(d.id)">{{ t('storageCard.recheck') }}</button>
      <button v-else type="button" class="dc-opt dc-yes" data-testid="csc-ack" @click="decisions.acknowledge(d.id)">{{ t('storageCard.ack') }}</button>
    </div>
  </article>
</template>

<style scoped>
/* 与 DecisionCard / DossierExpandDecisionCard 共用 .dc 的样子（各自 scoped，这里补齐用到的）。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; justify-content: flex-end; align-items: baseline; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; overflow: hidden; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; }

.csc-body { flex: 1 1 auto; min-height: 64px; display: flex; flex-direction: column; gap: 8px; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); font-size: 12.5px; line-height: 1.55; }
.csc-hint { margin: 0; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.csc-ack { display: flex; align-items: flex-start; gap: 8px; color: var(--ink-2); cursor: pointer; }
.csc-ack input { flex: none; margin: 3px 0 0; }
.csc-status { margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.csc-status[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.csc-status[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.csc-foot { flex: none; display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; min-height: 34px; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-settled .csc-body { opacity: 0.85; }
</style>
