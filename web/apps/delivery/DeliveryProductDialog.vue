<script setup lang="ts">
// 添加产品 / 产品设置：同一个框。
import { computed, reactive, ref, watch } from 'vue'
import { KDialog } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import DeliverySaveFoot from './DeliverySaveFoot.vue'
import { useSaving } from './saving'
import type { DeliveryChoices, DeliveryProduct, SaveDelivery } from './types'
import DeliveryField from './DeliveryField.vue'

const props = defineProps<{ open: boolean; save: SaveDelivery; product?: DeliveryProduct; choices: DeliveryChoices }>()
const emit = defineEmits<{ close: [] }>()
const { busy, failed, reset, send, leave } = useSaving(() => props.save, () => emit('close'))
const form = reactive({ name: '', milestoneProject: '', acceptanceProject: '', repo: '', branchPattern: '', candidatePattern: '', releasePattern: '', environmentUrl: '' })
const tried = ref(false)
watch(() => props.open, (open) => {
  if (!open) return
  const p = props.product
  tried.value = false
  reset()
  Object.assign(form, {
    name: p ? lt(p.name) : '', milestoneProject: p?.milestoneProject ?? '', acceptanceProject: p?.acceptanceProject ?? '', repo: p?.repo ?? '', branchPattern: p?.branchPattern ?? '',
    candidatePattern: p?.candidatePattern ?? 'v*-rc*', releasePattern: p?.releasePattern ?? 'v*', environmentUrl: p?.environmentUrl ?? '',
  })
}, { immediate: true })
const isUrl = (s: string) => { try { return new URL(s).protocol === 'https:' } catch { return false } }
const errors = computed(() => ({
  name: form.name.trim() ? '' : t('delivery.err.name'),
  milestoneProject: form.milestoneProject ? '' : t('delivery.err.pick'),
  acceptanceProject: form.acceptanceProject ? '' : t('delivery.err.pick'),
  candidatePattern: form.candidatePattern.includes('*') ? '' : t('delivery.err.tag'),
  releasePattern: form.releasePattern.includes('*') ? '' : t('delivery.err.tag'),
  environmentUrl: !form.environmentUrl.trim() || isUrl(form.environmentUrl.trim()) ? '' : t('delivery.err.url'),
}))
const show = (k: keyof typeof errors.value) => (tried.value ? errors.value[k] : '')
function submit() {
  tried.value = true
  if (Object.values(errors.value).some(Boolean)) return
  void send({ kind: 'product', id: props.product?.id, value: { ...form, name: form.name.trim(), environmentUrl: form.environmentUrl.trim() } })
}
</script>

<template>
  <KDialog :open="open" :title="t(product ? 'delivery.product.edit' : 'delivery.product.add')" :close-label="t('common.close')" @close="leave">
    <form class="delivery-form" :inert="busy" data-testid="delivery-product-dialog" @submit.prevent="submit">
      <DeliveryField :label="t('delivery.product.name')" :error="show('name')"><input v-model="form.name" class="delivery-input" maxlength="40" /></DeliveryField>
      <DeliveryField :label="t('delivery.product.milestone')" :error="show('milestoneProject')">
        <select v-model="form.milestoneProject" class="delivery-input"><option value="" disabled>{{ t('delivery.product.pick') }}</option><option v-for="o in choices.milestone" :key="o.value" :value="o.value">{{ o.label }}</option></select>
      </DeliveryField>
      <DeliveryField :label="t('delivery.product.acceptance')" :error="show('acceptanceProject')">
        <select v-model="form.acceptanceProject" class="delivery-input"><option value="" disabled>{{ t('delivery.product.pick') }}</option><option v-for="o in choices.acceptance" :key="o.value" :value="o.value">{{ o.label }}</option></select>
      </DeliveryField>
      <DeliveryField :label="t('delivery.product.repo')">
        <select v-model="form.repo" class="delivery-input"><option value="">{{ t('delivery.product.noRepo') }}</option><option v-for="o in choices.repo" :key="o.value" :value="o.value">{{ o.label }}</option></select>
      </DeliveryField>
      <DeliveryField :label="t('delivery.product.branch')"><input v-model="form.branchPattern" class="delivery-input is-mono" spellcheck="false" /></DeliveryField>
      <div class="delivery-pair">
        <DeliveryField :label="t('delivery.product.candidate')" :error="show('candidatePattern')"><input v-model="form.candidatePattern" class="delivery-input is-mono" spellcheck="false" /></DeliveryField>
        <DeliveryField :label="t('delivery.product.release')" :error="show('releasePattern')"><input v-model="form.releasePattern" class="delivery-input is-mono" spellcheck="false" /></DeliveryField>
      </div>
      <DeliveryField :label="t('delivery.product.environment')" :error="show('environmentUrl')"><input v-model="form.environmentUrl" class="delivery-input" type="text" inputmode="url" spellcheck="false" /></DeliveryField>
    </form>
    <template #footer><DeliverySaveFoot :label="t(product ? 'common.save' : 'common.add')" :busy="busy" :failed="failed" @cancel="leave" @save="submit" /></template>
  </KDialog>
</template>
