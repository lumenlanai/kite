<script setup lang="ts">
// 一轮验收的结果：结论、各种结果各几条、每条的结果。材料的内容去验收项目里看。
import { computed, ref } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import DeliveryHead from './DeliveryHead.vue'
import DeliveryItems from './DeliveryItems.vue'
import DeliveryTally from './DeliveryTally.vue'
import { lt, t } from './i18n'
import type { DeliveryOpen, DeliveryRound } from './types'
import { roundTone } from './work'

const props = defineProps<{ round: DeliveryRound }>()
const emit = defineEmits<{ back: []; open: [x: DeliveryOpen] }>()
const status = ref('')
const items = computed(() => props.round.items.filter((i) => !status.value || (i.status === status.value && !i.earlier)))
</script>
<template>
  <section class="delivery-page" data-testid="delivery-round">
    <DeliveryHead page="accept" :title="t('delivery.round.title', { v: round.version, c: round.candidate })" :line="lt(round.at)" @back="emit('back')">
      <KTag v-if="round.result" class="dr-result" :tone="roundTone[round.result]">{{ t(`delivery.result.${round.result}`) }}</KTag><KButton @click="emit('open', { kind: 'round', id: round.id })">{{ t('delivery.viewIn', { name: t('delivery.source.flicker') }) }}</KButton>
    </DeliveryHead>
    <DeliveryTally v-model:status="status" :items="round.items" />
    <DeliveryItems :key="status" :items="items" :list="`round/${round.id}/${status}`" @open="emit('open', $event)" />
  </section>
</template>
<style scoped>.dr-result { height: 28px; } @media (max-width: 680px) { .dr-result { flex: 1 1 0; justify-content: center; height: 34px; } }</style>
