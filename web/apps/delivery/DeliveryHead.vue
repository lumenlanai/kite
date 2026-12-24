<script setup lang="ts">
// 里层每一页的标题行：返回、这一页是什么、一句汇总，右边放这一页能做的事。
import back from './icons/back.svg'
import { ENTRY } from './home'
import { iconSrc } from './icon'
import { t } from './i18n'
import type { Place } from './types'
defineProps<{ page: Place; title: string; line?: string; /** 内容是什么时候的 */ stale?: string }>()
const emit = defineEmits<{ back: [] }>()
</script>
<template>
  <header class="dp" :class="{ 'has-acts': $slots.default }" data-testid="delivery-layer">
    <button type="button" class="delivery-icon" :title="t('delivery.back')" :aria-label="t('delivery.back')" data-testid="layer-back" @click="emit('back')"><i class="k-ico" :style="iconSrc(back)" aria-hidden="true"></i></button>
    <i class="k-ico dp-ico" :style="iconSrc(ENTRY[page])" aria-hidden="true"></i>
    <div class="dp-text">
      <h3 :title="title">{{ title }}</h3>
      <p v-if="line !== undefined || stale"><span data-testid="layer-line">{{ line }}</span><span v-if="stale" class="dp-stale" data-testid="delivery-stale">{{ t('delivery.asOf', { time: stale }) }}</span></p>
    </div>
    <div v-if="$slots.default" class="dp-acts"><slot /></div>
  </header>
</template>
<style scoped>
.dp { flex: none; display: flex; align-items: center; gap: 10px; height: 60px; padding: 0 16px 0 10px; }
.dp-ico { flex: none; width: 20px; height: 20px; color: var(--k-accent); }
.dp-text { flex: 1 1 0; min-width: 0; }
.dp h3 { margin: 0; overflow: hidden; font-size: 17px; font-weight: 600; line-height: 23px; text-overflow: ellipsis; white-space: nowrap; }
.dp p { display: flex; gap: 10px; height: 18px; margin: 0; color: var(--k-text-2); font-size: 13px; line-height: 18px; white-space: nowrap; font-variant-numeric: tabular-nums; }
.dp p span { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.dp p .dp-stale { flex: none; color: var(--k-warn); }
.dp-acts { flex: none; display: flex; align-items: center; gap: 8px; margin-left: auto; }
@media (max-width: 680px) {
  .dp { gap: 8px; height: 52px; padding: 0 12px 0 6px; }
  .dp h3 { font-size: 16px; }
  .dp.has-acts { flex-wrap: wrap; align-content: center; gap: 6px 8px; height: 100px; }
  .dp-acts { width: 100%; margin: 0; padding-left: 6px; }
  .dp-acts :deep(.k-btn) { flex: 1 1 0; min-width: 0; min-height: 34px; padding-inline: 8px; }
}
</style>
