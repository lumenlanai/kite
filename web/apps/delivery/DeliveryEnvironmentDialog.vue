<script setup lang="ts">
// 填写验收环境地址。
import { ref, watch } from 'vue'
import { KDialog } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import DeliverySaveFoot from './DeliverySaveFoot.vue'
import { useSaving } from './saving'
import type { SaveDelivery } from './types'
import DeliveryField from './DeliveryField.vue'

const props = defineProps<{ open: boolean; save: SaveDelivery; url: string }>()
const emit = defineEmits<{ close: [] }>()
const { busy, failed, reset, send, leave } = useSaving(() => props.save, () => emit('close'))
const url = ref('')
const bad = ref(false)
watch(() => props.open, (open) => { if (open) { url.value = props.url || 'https://'; bad.value = false; reset() } }, { immediate: true })
function submit() {
  try { bad.value = new URL(url.value.trim()).protocol !== 'https:' } catch { bad.value = true }
  if (!bad.value) void send({ kind: 'environment', url: url.value.trim() })
}
</script>

<template>
  <KDialog :open="open" :title="t('delivery.environment.title')" :close-label="t('common.close')" @close="leave">
    <form class="delivery-form" :inert="busy" data-testid="delivery-environment-dialog" @submit.prevent="submit">
      <DeliveryField :label="t('delivery.environment.url')" :error="bad ? t('delivery.err.url') : ''"><input v-model="url" class="delivery-input" type="text" inputmode="url" spellcheck="false" @input="bad = false" /></DeliveryField>
    </form>
    <template #footer><DeliverySaveFoot :label="t('common.save')" :busy="busy" :failed="failed" @cancel="leave" @save="submit" /></template>
  </KDialog>
</template>
