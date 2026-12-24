<script setup lang="ts">
// 历史里的一轮：那一轮的结论，和每条的结果。
import { KDialog, KTag } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import type { DeliveryRound } from './types'
import { itemTone, roundTone } from './work'

defineProps<{ round?: DeliveryRound }>()
const emit = defineEmits<{ close: [] }>()
</script>

<template>
  <KDialog class="delivery-wide" :open="!!round" :title="round ? t('delivery.round.title', { v: round.version, c: round.candidate }) : ''" :close-label="t('common.close')" @close="emit('close')">
    <template v-if="round">
      <p class="lr-sum" tabindex="-1"><KTag :tone="roundTone[round.result]">{{ t(`delivery.result.${round.result}`) }}</KTag><span>{{ t('delivery.center.passedOf', { a: round.passed, b: round.total }) }}</span><small>{{ lt(round.at) }}</small></p>
      <ul class="delivery-rows" data-testid="delivery-round">
        <li v-for="i in round.items" :key="i.id" class="lr-item"><span class="lr-text">{{ lt(i.title) }}</span><KTag v-if="i.redline" small tone="bad">{{ t('delivery.redline') }}</KTag><small>{{ i.materials ? t('delivery.materials', { n: i.materials }) : '' }}</small><KTag small class="lr-state" :tone="itemTone[i.status]">{{ t(`delivery.item.${i.status}`) }}</KTag></li>
      </ul>
    </template>
  </KDialog>
</template>

<style scoped>
.lr-sum { display: flex; align-items: center; gap: 12px; margin: 0 0 10px; }
.lr-sum small, .lr-item small { color: var(--k-text-3); font-size: 12px; }
.lr-item { min-height: 40px !important; }
.lr-text { flex: 1 1 auto; min-width: 0; }
.lr-item small { flex: none; }
.lr-state { flex: none; justify-content: center; min-width: 104px; }
@media (max-width: 680px) { .lr-item small { display: none; } .lr-state { min-width: 0; } }
</style>
