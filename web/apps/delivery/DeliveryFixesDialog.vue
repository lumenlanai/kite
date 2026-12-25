<script setup lang="ts">
// 整理要修的条目：左边是没通过的原条目，右边写怎样算修好。发布后建修复里程碑、不能发布时记进当前里程碑，共用这一个框。
import { computed, ref, watch } from 'vue'
import { KDialog, KTag } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import DeliverySaveFoot from './DeliverySaveFoot.vue'
import { useSaving } from './saving'
import type { SaveDelivery, DeliveryVersion } from './types'

const props = defineProps<{ open: boolean; save: SaveDelivery; version: DeliveryVersion }>()
const emit = defineEmits<{ close: [] }>()
const { busy, failed, items, reset, send, leave } = useSaving(() => props.save, () => emit('close'))
const MAX = 500
const drafts = ref<Record<string, string>>({})
const tried = ref(false)
const pending = computed(() => props.version.fixes.filter((f) => f.status === 'unrecorded'))
const target = computed(() => props.version.target ?? props.version.version)
const materials = (id: string) => props.version.items.find((i) => i.id === id)?.materials ?? 0
watch(() => props.open, (open) => {
  if (!open) return
  drafts.value = Object.fromEntries(pending.value.map((f) => [f.id, lt(f.done)]))
  tried.value = false
  reset()
}, { immediate: true })
const error = (id: string) => {
  const s = drafts.value[id] ?? ''
  if (s.length > MAX) return t('delivery.err.fixLong')
  return tried.value && !s.trim() ? t('delivery.err.fixEmpty') : ''
}
/** 填得不对，或者上一次写的时候没收 */
const shown = (id: string) => error(id) || items.value[id] || ''
function submit() {
  tried.value = true
  if (pending.value.some((f) => error(f.id))) return
  void send({ kind: 'fixes', items: pending.value.map((f) => ({ id: f.id, text: drafts.value[f.id].trim() })) })
}
</script>

<template>
  <KDialog class="delivery-wide" :open="open" :title="t('delivery.fixes.title.next', { name: target })" :close-label="t('common.close')" @close="leave">
    <div class="lx" :inert="busy" data-testid="delivery-fixes-dialog">
      <div class="lx-head" aria-hidden="true"><span>{{ t('delivery.fixes.original') }}</span><span>{{ t('delivery.fixes.done') }}</span></div>
      <div v-for="f in pending" :key="f.id" class="lx-row">
        <div class="lx-from">
          <p>{{ lt(f.title) }}</p>
          <span><KTag v-if="f.redline" small tone="bad">{{ t('delivery.redline') }}</KTag><small>{{ t('delivery.fixes.materials', { n: materials(f.id) }) }}</small></span>
        </div>
        <div>
          <textarea v-model="drafts[f.id]" class="delivery-input" rows="3" :aria-label="`${t('delivery.fixes.done')} · ${lt(f.title)}`" :aria-invalid="!!shown(f.id)" @input="delete items[f.id]"></textarea>
          <p class="lx-line"><span role="alert" data-testid="fix-error">{{ shown(f.id) }}</span><small>{{ (drafts[f.id] ?? '').length }}/{{ MAX }}</small></p>
        </div>
      </div>
    </div>
    <template #footer><DeliverySaveFoot :label="t(version.step === 'reflow' ? 'delivery.act.createFix' : 'delivery.act.recordFixes')" :busy="busy" :failed="failed" @cancel="leave" @save="submit" /></template>
  </KDialog>
</template>

<style scoped>
.lx-head, .lx-row { display: grid; grid-template-columns: minmax(0, 4fr) minmax(0, 6fr); gap: 16px; }
.lx-head { padding-bottom: 6px; color: var(--k-text-3); font-size: 12px; }
.lx-row { padding: 12px 0 4px; border-top: var(--k-bw) solid var(--k-line-2); }
.lx-from p { margin: 0 0 6px; overflow-wrap: anywhere; font-weight: 500; line-height: 1.55; }
.lx-from span { display: inline-flex; align-items: center; gap: 8px; }
.lx-from small { color: var(--k-text-3); font-size: 12px; }
.lx-line { display: flex; justify-content: space-between; gap: 12px; height: 38px; margin: 0; color: var(--k-text-3); font-size: 12px; line-height: 18px; font-variant-numeric: tabular-nums; }
.lx-line span { min-width: 0; overflow: hidden auto; overflow-wrap: anywhere; color: var(--k-bad); }
@media (max-width: 680px) { .lx-head { display: none; } .lx-row { grid-template-columns: minmax(0, 1fr); gap: 6px; } }
</style>
