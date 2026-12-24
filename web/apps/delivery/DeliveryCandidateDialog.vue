<script setup lang="ts">
// 填写候选：没有关联代码仓时，由用户填版本和提交。
import { computed, ref, watch } from 'vue'
import { KButton, KDialog } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import type { DeliverySave } from './types'
import DeliveryField from './DeliveryField.vue'

const props = defineProps<{ open: boolean; version: string }>()
const emit = defineEmits<{ close: []; save: [value: DeliverySave] }>()
const candidate = ref('')
const commit = ref('')
const tried = ref(false)
watch(() => props.open, (open) => { if (open) { candidate.value = `${props.version}-rc1`; commit.value = ''; tried.value = false } }, { immediate: true })
const badCandidate = computed(() => !candidate.value.trim().startsWith(`${props.version}-rc`) || !/-rc[1-9]\d*$/.test(candidate.value.trim()))
const badCommit = computed(() => !/^[0-9a-f]{40}$/i.test(commit.value.trim()))
function submit() {
  tried.value = true
  if (!badCandidate.value && !badCommit.value) emit('save', { kind: 'candidate', candidate: candidate.value.trim(), commit: commit.value.trim().toLowerCase() })
}
</script>

<template>
  <KDialog :open="open" :title="t('delivery.candidate.title')" :close-label="t('common.close')" @close="emit('close')">
    <form class="delivery-form" data-testid="delivery-candidate-dialog" @submit.prevent="submit">
      <DeliveryField :label="t('delivery.candidate.version')" :error="tried && badCandidate ? t('delivery.err.candidate', { v: version }) : ''"><input v-model="candidate" class="delivery-input is-mono" spellcheck="false" /></DeliveryField>
      <DeliveryField :label="t('delivery.candidate.commit')" :error="tried && badCommit ? t('delivery.err.commit') : ''"><input v-model="commit" class="delivery-input is-mono" maxlength="40" spellcheck="false" @keydown.enter.prevent="submit" /></DeliveryField>
    </form>
    <template #footer>
      <KButton @click="emit('close')">{{ t('common.cancel') }}</KButton>
      <KButton variant="primary" @click="submit">{{ t('common.save') }}</KButton>
    </template>
  </KDialog>
</template>
