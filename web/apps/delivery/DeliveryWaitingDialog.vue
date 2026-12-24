<script setup lang="ts">
// 要你处理的：是什么事、来自哪个对话、等了多久、去哪里处理。应用里不作答。
import { KButton, KDialog } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import { ago, type Waiting } from './work'

defineProps<{ open: boolean; items: Waiting[]; /** 还有没取到的 */ more?: boolean }>()
const emit = defineEmits<{ close: []; handle: [item: Waiting] }>()
</script>

<template>
  <KDialog class="delivery-mid" :open="open" :title="`${t('delivery.needs')} · ${t(more ? 'delivery.totalMore' : 'delivery.total', { n: items.length })}`" :close-label="t('common.close')" @close="emit('close')">
    <ul class="delivery-rows" data-testid="delivery-waiting">
      <li v-for="x in items" :key="x.id">
        <div class="delivery-pickrow"><b :title="x.title">{{ x.title }}</b><small>{{ [x.from, x.minutes === undefined ? '' : t('delivery.waited', { time: ago(x.minutes) })].filter(Boolean).join(' · ') }}</small></div>
        <KButton v-if="x.label" size="sm" variant="primary" class="lw-go" @click="emit('handle', x)">{{ x.label }}</KButton>
      </li>
    </ul>
    <p v-if="more" class="lw-more">{{ t('delivery.unlisted') }}</p>
  </KDialog>
</template>

<style scoped>.lw-go { min-width: 92px; } .lw-more { margin: 10px 8px 0; color: var(--k-text-3); font-size: 12.5px; }</style>
