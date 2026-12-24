<script setup lang="ts">
// 填写验收环境地址。
import { ref, watch } from 'vue'
import { KButton, KDialog } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import type { DeliverySave } from './types'
import DeliveryField from './DeliveryField.vue'

const props = defineProps<{ open: boolean; url: string }>()
const emit = defineEmits<{ close: []; save: [value: DeliverySave] }>()
const url = ref('')
const bad = ref(false)
watch(() => props.open, (open) => { if (open) { url.value = props.url || 'https://'; bad.value = false } }, { immediate: true })
function submit() {
  try { bad.value = new URL(url.value.trim()).protocol !== 'https:' } catch { bad.value = true }
  if (!bad.value) emit('save', { kind: 'environment', url: url.value.trim() })
}
</script>

<template>
  <KDialog :open="open" :title="t('delivery.environment.title')" :close-label="t('common.close')" @close="emit('close')">
    <form class="delivery-form" data-testid="delivery-environment-dialog" @submit.prevent="submit">
      <DeliveryField :label="t('delivery.environment.url')" :error="bad ? t('delivery.err.url') : ''"><input v-model="url" class="delivery-input" type="text" inputmode="url" spellcheck="false" @input="bad = false" /></DeliveryField>
    </form>
    <template #footer>
      <KButton @click="emit('close')">{{ t('common.cancel') }}</KButton>
      <KButton variant="primary" @click="submit">{{ t('common.save') }}</KButton>
    </template>
  </KDialog>
</template>
