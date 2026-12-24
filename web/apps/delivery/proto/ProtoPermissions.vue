<script setup lang="ts">
// 应用里点「去允许」：云鸢打开的权限弹框，改了立即生效。
import { KDialog } from '../../../packages/kite-app-ui/src'
import { locale, t } from '../i18n'
import ProtoGrants, { type Grants } from './ProtoGrants.vue'
defineProps<{ open: boolean; value: Grants; linked: number }>()
const emit = defineEmits<{ close: []; set: [key: keyof Grants, on: boolean] }>()
</script>
<template>
  <KDialog class="delivery-mid" :open="open" :title="locale === 'en' ? 'What Product Delivery can see' : '「产品交付」可以看到什么'" :close-label="t('common.close')" @close="emit('close')">
    <ProtoGrants class="pp" :value="value" :linked="linked" data-testid="permissions" @set="(k, on) => emit('set', k, on)" />
  </KDialog>
</template>
<style scoped>.pp { margin: 0 -16px; }</style>
