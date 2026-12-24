<script setup lang="ts">
// 历程：一个产品是一版一版走过来的。两种排法共用标题行和选中的那一版；默认停在当前版本。
import { computed, onMounted, ref } from 'vue'
import { KButton } from '../../packages/kite-app-ui/src'
import DeliveryBlank from './DeliveryBlank.vue'
import DeliveryHead from './DeliveryHead.vue'
import DeliveryRoad from './DeliveryRoad.vue'
import DeliveryStop from './DeliveryStop.vue'
import DeliveryYears from './DeliveryYears.vue'
import { t } from './i18n'
import { find, stopsOf, when } from './journey'
import type { DeliveryProduct, JourneyLook } from './types'
const props = defineProps<{ product: DeliveryProduct; look: JourneyLook; /** 选中的那一版 */ id?: string }>()
const emit = defineEmits<{ back: []; pick: [id: string]; open: [version: string]; retry: [] }>()
const dropped = ref(false)
const some = computed(() => props.product.journey.items.some((m) => m.status === 'abandoned'))
const stops = computed(() => stopsOf(props.product, dropped.value || props.product.journey.items.some((m) => m.status === 'abandoned' && m.id === props.id)))
const on = computed(() => find(stops.value, props.id) ?? find(stops.value, stops.value.find((s) => s.now)?.id ?? stops.value[stops.value.length - 1]?.id))
const line = computed(() => {
  const j = props.product.journey, n = stops.value.filter((s) => s.state === 'released').length, one = stops.value[0]
  if (j.loading || j.failed || !n) return ''
  const since = stops.value.find((s) => s.date)
  return since && since === one ? t('delivery.journey.since', { date: when(since.date!, 'full'), n }) : t('delivery.journey.line', { v: one.version, n })
})
const track = ref<{ focus: () => void }>()
onMounted(() => { if (matchMedia('(hover: hover)').matches) setTimeout(() => { if (document.activeElement === document.body) track.value?.focus() }, 60) })
const wide = ref(matchMedia('(min-width: 1201px)').matches)
matchMedia('(min-width: 1201px)').addEventListener('change', (e) => { wide.value = e.matches })
</script>
<template>
  <section class="delivery-page dj" data-testid="delivery-journey">
    <DeliveryHead page="journey" :title="t('delivery.journey')" :line="line" @back="emit('back')">
      <template v-if="some && !product.journey.loading && !product.journey.failed" #default><button type="button" role="switch" class="dj-drop" :aria-checked="dropped" data-testid="journey-dropped" @click="dropped = !dropped"><i aria-hidden="true"></i>{{ t('delivery.journey.dropped') }}</button></template>
    </DeliveryHead>
    <div v-if="product.journey.loading" class="dj-wait" aria-busy="true" data-testid="journey-loading"><i v-for="n in 5" :key="n" class="delivery-bone" aria-hidden="true"></i></div>
    <DeliveryBlank v-else-if="product.journey.failed" page="journey" :text="t('delivery.cant', { source: t('delivery.source.robin') })"><KButton class="delivery-solid" data-testid="journey-retry" @click="emit('retry')">{{ t('delivery.act.retry') }}</KButton></DeliveryBlank>
    <DeliveryBlank v-else-if="!on" page="journey" :text="t('delivery.journey.none')" />
    <div v-else class="dj-in" :class="{ 'is-side': look === 'years' && wide }">
      <component :is="look === 'years' ? DeliveryYears : DeliveryRoad" ref="track" :key="look" :stops="stops" :main="on.main.id" :one="on.one.id" @pick="emit('pick', $event)" @open="emit('open', $event)" />
      <DeliveryStop :main="on.main" :one="on.one" :side="look === 'years' && wide" @pick="emit('pick', $event)" @open="emit('open', $event)" />
    </div>
  </section>
</template>
<style scoped>
.dj-in { flex: 1 1 0; display: flex; flex-direction: column; min-height: 0; }
.dj-in.is-side { flex-direction: row; border-top: var(--k-bw) solid var(--k-line-2); }
.dj-drop { display: flex; align-items: center; gap: 8px; height: 30px; padding: 0 4px; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); font-size: 13px; cursor: pointer; white-space: nowrap; }
.dj-drop i { position: relative; width: 30px; height: 18px; border-radius: 9px; background: var(--k-line); transition: background .15s; }
.dj-drop i::after { content: ''; position: absolute; top: 2px; left: 2px; width: 14px; height: 14px; border-radius: 50%; background: var(--k-surface); transition: transform .15s; }
.dj-drop[aria-checked='true'] i { background: var(--k-accent-solid); }
.dj-drop[aria-checked='true'] i::after { transform: translateX(12px); }
.dj-wait { position: relative; flex: 1 1 0; display: flex; align-items: center; justify-content: space-around; padding: 0 8% 180px; }
.dj-wait::before { content: ''; position: absolute; inset: 0 0 180px; height: 3px; margin: auto; background: linear-gradient(90deg, transparent, var(--k-surface-2) 20% 80%, transparent); }
.dj-wait .delivery-bone { position: relative; width: 34px; height: 34px; border-radius: 50%; box-shadow: 0 0 0 6px var(--k-surface); }
.dj :deep(.db p) { font-size: 17px; }
@media (max-width: 680px) {
  .delivery-page.dj { flex: none; height: calc(100dvh - 53px); }
  .dj :deep(.dp.has-acts) { flex-wrap: nowrap; height: 52px; }
  .dj :deep(.dp-acts) { width: auto; margin-left: auto; padding: 0; }
  .dj :deep(.dp-text p) { display: none; }
  .dj-wait { flex-direction: column; align-items: flex-start; padding: 24px 36px; }
  .dj-wait::before { inset: 0 auto 0 51px; width: 3px; height: auto; background: linear-gradient(transparent, var(--k-surface-2) 20% 80%, transparent); }
}
</style>
