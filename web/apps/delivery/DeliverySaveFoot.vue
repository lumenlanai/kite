<script setup lang="ts">
// 弹框底部：左边留着写没存上的原因，右边取消与保存。
import { KButton } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
defineProps<{ label: string; busy: boolean; failed: string; /** 做的是移除 */ danger?: boolean }>()
const emit = defineEmits<{ cancel: []; save: [] }>()
</script>
<template>
  <span class="delivery-fail" role="alert" data-testid="save-failed">{{ failed }}</span>
  <KButton :disabled="busy" @click="emit('cancel')">{{ t('common.cancel') }}</KButton>
  <KButton :variant="danger ? 'danger' : 'primary'" class="ds-go" :disabled="busy" :aria-busy="busy" data-testid="dialog-save" @click="emit('save')">{{ busy && !danger ? t('common.saving') : label }}</KButton>
</template>
<style scoped>.ds-go { min-width: 84px; }</style>
