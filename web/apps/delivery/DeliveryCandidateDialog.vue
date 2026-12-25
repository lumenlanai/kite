<script setup lang="ts">
// 填写候选：没有关联代码仓时，由用户填版本和提交。
import { computed, ref, watch } from 'vue'
import { KDialog } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import DeliverySaveFoot from './DeliverySaveFoot.vue'
import { useSaving } from './saving'
import type { SaveDelivery } from './types'
import DeliveryField from './DeliveryField.vue'

const props = defineProps<{ open: boolean; save: SaveDelivery; version: string }>()
const emit = defineEmits<{ close: [] }>()
const { busy, failed, reset, send, leave } = useSaving(() => props.save, () => emit('close'))
const candidate = ref('')
const commit = ref('')
const tried = ref(false)
watch(() => props.open, (open) => { if (open) { candidate.value = `${props.version}-rc1`; commit.value = ''; tried.value = false; reset() } }, { immediate: true })
const badCandidate = computed(() => !candidate.value.trim().startsWith(`${props.version}-rc`) || !/-rc[1-9]\d*$/.test(candidate.value.trim()))
const badCommit = computed(() => !/^[0-9a-f]{40}$/i.test(commit.value.trim()))
function submit() {
  tried.value = true
  if (!badCandidate.value && !badCommit.value) void send({ kind: 'candidate', candidate: candidate.value.trim(), commit: commit.value.trim().toLowerCase() })
}
</script>

<template>
  <KDialog :open="open" :title="t('delivery.candidate.title')" :close-label="t('common.close')" @close="leave">
    <form class="delivery-form" :inert="busy" data-testid="delivery-candidate-dialog" @submit.prevent="submit">
      <DeliveryField :label="t('delivery.candidate.version')" :error="tried && badCandidate ? t('delivery.err.candidate', { v: version }) : ''"><input v-model="candidate" class="delivery-input is-mono" spellcheck="false" /></DeliveryField>
      <DeliveryField :label="t('delivery.candidate.commit')" :error="tried && badCommit ? t('delivery.err.commit') : ''"><input v-model="commit" class="delivery-input is-mono" maxlength="40" spellcheck="false" @keydown.enter.prevent="submit" /></DeliveryField>
    </form>
    <template #footer><DeliverySaveFoot :label="t('common.save')" :busy="busy" :failed="failed" @cancel="leave" @save="submit" /></template>
  </KDialog>
</template>
