<script setup lang="ts">
// 移除一个产品：只从这里拿掉，点了确认才写。
import { watch } from 'vue'
import { KDialog } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import DeliverySaveFoot from './DeliverySaveFoot.vue'
import { useSaving } from './saving'
import type { DeliveryProduct, SaveDelivery } from './types'

const props = defineProps<{ open: boolean; save: SaveDelivery; product: DeliveryProduct }>()
const emit = defineEmits<{ close: [] }>()
const { busy, failed, reset, send, leave } = useSaving(() => props.save, () => emit('close'))
watch(() => props.open, (open) => { if (open) reset() }, { immediate: true })
</script>

<template>
  <KDialog :open="open" :title="t('delivery.remove.title', { name: lt(product.name) })" :close-label="t('common.close')" @close="leave">
    <p class="drm" data-testid="delivery-remove-dialog">{{ t('delivery.remove.body') }}</p>
    <template #footer><DeliverySaveFoot danger :label="t('delivery.remove.yes')" :busy="busy" :failed="failed" @cancel="leave" @save="send({ kind: 'remove', id: product.id })" /></template>
  </KDialog>
</template>

<style scoped>.drm { margin: 0; font-size: 14px; line-height: 1.7; }</style>
