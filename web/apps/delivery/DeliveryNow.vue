<script setup lang="ts">
// 「现在」一行：有要用户处理的就显示第一件，没有就显示这一步的话。一直在，高度不变。
import { computed } from 'vue'
import { KButton } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import { actLabel } from './steps'
import type { DeliveryAct } from './types'
import type { Move, Waiting } from './work'

const props = defineProps<{ move: Move; waiting: Waiting[]; busy?: boolean; readonly?: boolean }>()
const emit = defineEmits<{ act: [act: DeliveryAct]; handle: [item: Waiting]; all: [] }>()
const first = computed(() => props.waiting[0])
/** 这一行被对话里的事占用：这一步的按钮由中间块显示。 */
const taken = computed(() => !!first.value && !first.value.act)
</script>

<template>
  <div class="ln" :data-tone="first ? 'you' : 'step'" data-testid="delivery-now">
    <i class="ln-mark" aria-hidden="true"></i>
    <p data-testid="delivery-now-text">{{ first?.title ?? move.text }}</p>
    <button type="button" class="ln-total" :class="{ 'is-off': waiting.length < 2 }" :disabled="waiting.length < 2" data-testid="delivery-now-total" @click="emit('all')">{{ t('delivery.total', { n: waiting.length }) }}</button>
    <KButton v-if="taken" class="delivery-solid ln-main" data-testid="delivery-main" @click="waiting.length > 1 ? emit('all') : emit('handle', first)">{{ t('delivery.handle') }}</KButton>
    <template v-else>
      <KButton v-if="move.second" class="ln-second" :disabled="busy" data-testid="delivery-second" @click="emit('act', move.second)">{{ t(actLabel(move.second)) }}</KButton>
      <KButton class="delivery-solid ln-main" :disabled="busy || (readonly && move.act !== 'viewRelease')" data-testid="delivery-main" @click="emit('act', move.act)">{{ t(actLabel(move.act)) }}</KButton>
    </template>
  </div>
</template>

<style scoped>
.ln { flex: none; display: flex; align-items: center; gap: 10px; height: 52px; padding: 0 16px; border-bottom: var(--k-bw) solid var(--k-line-2); }
.ln-mark { flex: none; width: 9px; height: 9px; margin: 0 3px; transform: rotate(45deg); border-radius: 2px; background: var(--k-accent-soft); }
.ln[data-tone='you'] .ln-mark { background: var(--k-warn-solid); }
.ln p { flex: 1 1 auto; display: -webkit-box; min-width: 0; margin: 0; overflow: hidden; font-size: 14px; font-weight: 600; line-height: 20px; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.ln-total { flex: none; min-width: 64px; min-height: 28px; padding: 0 6px; border: 0; border-radius: 6px; background: none; color: var(--k-accent); font-size: 13px; text-align: right; cursor: pointer; font-variant-numeric: tabular-nums; }
.ln-total:hover { background: var(--k-surface-2); }
.ln-total.is-off { visibility: hidden; }
.ln-main { flex: none; min-width: 132px; }
.ln-second { flex: none; }
@media (max-width: 680px) {
  .ln { display: grid; grid-template-columns: auto minmax(0, 1fr) auto auto; gap: 6px; height: 92px; padding: 8px 12px; }
  .ln p { grid-column: 2 / -1; height: 40px; }
  .ln-total { grid-row: 2; grid-column: 1 / 3; justify-self: start; text-align: left; }
  .ln-second { grid-row: 2; grid-column: 3; }
  .ln-main { grid-row: 2; grid-column: 4; min-width: 112px; }
}
</style>
