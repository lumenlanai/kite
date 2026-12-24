<script setup lang="ts">
// 选中的那一版：做成了什么、什么时候、达成几条、后来修了几次。位置与高度固定，换一版只换字。
import { computed, nextTick, ref, watch } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import DeliveryMark from './DeliveryMark.vue'
import { locale, t } from './i18n'
import { spoken, when, type Stop } from './journey'
const props = defineProps<{ main: Stop; one: Stop; side?: boolean }>()
const emit = defineEmits<{ pick: [id: string]; open: [version: string] }>()
const TONE = { planned: 'neutral', active: 'info', released: 'ok', abandoned: 'neutral' } as const
const facts = computed(() => {
  const s = props.one
  return [
    s.days === undefined ? '' : s.days ? t('delivery.journey.days', { n: s.days }).replace(locale.value === 'en' && s.days === 1 ? /days$/ : /$^/, 'day') : t('delivery.journey.sameDay'),
    s.total ? t('delivery.journey.met', { a: s.met ?? 0, b: s.total }) : '',
    s.handed ? t('delivery.journey.handed', { n: s.handed }) : '',
  ].filter(Boolean)
})
const many = computed(() => (props.main.fixes.length === 1 ? t('delivery.journey.fixesOne') : t('delivery.journey.fixes', { n: props.main.fixes.length })))
const row = ref<HTMLElement>()
watch(() => [props.one.id, props.main.id], async () => {
  await nextTick()
  const el = row.value, on = el?.querySelector<HTMLElement>('[aria-pressed=true]')
  if (el) el.scrollLeft = on ? on.offsetLeft - el.clientWidth / 2 : 0
}, { immediate: true })
function step(e: KeyboardEvent) {
  const d = { ArrowRight: 1, ArrowLeft: -1 }[e.key]
  const to = d && ((e.target as HTMLElement)[d > 0 ? 'nextElementSibling' : 'previousElementSibling'] as HTMLElement | null)
  if (to) { e.preventDefault(); to.focus() }
}
</script>
<template>
  <section class="ds" :class="{ 'is-side': side }" :data-state="one.state" data-testid="journey-stop">
    <header>
      <DeliveryMark :stop="one" />
      <h4>{{ one.version }}</h4>
      <KTag small :tone="TONE[one.state]">{{ t(`delivery.journey.${one.state}`) }}</KTag>
      <time v-if="one.date" :datetime="one.date">{{ when(one.date, 'full') }}</time>
    </header>
    <div class="ds-text">
      <p class="ds-name" :class="{ 'is-bare': !one.name }" :title="one.name">{{ one.name || (one.state === 'released' && one.total === undefined ? t('delivery.journey.bare') : '') }}</p>
      <p class="ds-goal" :title="one.goal">{{ one.goal }}</p>
    </div>
    <p class="ds-facts"><span v-for="f in facts" :key="f">{{ f }}</span></p>
    <div class="ds-fixes">
      <template v-if="main.fixes.length">
        <small>{{ many }}</small>
        <div ref="row" class="ds-row" @keydown="step"><button v-for="f in main.fixes" :key="f.id" type="button" :data-state="f.state" :aria-pressed="f.id === one.id" :aria-label="spoken(f)" :title="[f.version, f.short, f.date && when(f.date, 'day')].filter(Boolean).join(' · ')" data-testid="journey-fix" @click="emit('pick', f.id === one.id ? main.id : f.id)">{{ f.version.split('.').pop() }}</button></div>
      </template>
    </div>
    <KButton v-if="one.state !== 'abandoned'" class="delivery-solid ds-open" data-testid="journey-open" @click="emit('open', one.version)">{{ t('delivery.journey.enter') }}</KButton>
  </section>
</template>
<style scoped>
.ds { flex: none; display: grid; grid-template-columns: minmax(0, 1fr) auto; grid-template-rows: 34px auto auto auto; align-content: start; gap: 6px 24px; height: 206px; padding: 14px 24px 16px; border-top: var(--k-bw) solid var(--k-line); }
.ds header { display: flex; align-items: center; gap: 10px; min-width: 0; }
.ds .dm { --dm: 26px; }
.ds h4 { margin: 0; font-size: 21px; font-weight: 650; line-height: 30px; font-variant-numeric: tabular-nums; }
.ds time { overflow: hidden; color: var(--k-text-2); font-size: 13px; text-overflow: ellipsis; white-space: nowrap; }
.ds p { margin: 0; }
.ds-text { grid-column: 1 / -1; min-width: 0; max-width: 880px; overflow: hidden; }
.ds-name { display: -webkit-box; overflow: hidden; font-size: 15px; line-height: 23px; overflow-wrap: anywhere; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.ds-name.is-bare { color: var(--k-text-3); }
.ds-goal { overflow: hidden; margin-top: 3px !important; color: var(--k-text-2); font-size: 13px; line-height: 20px; text-overflow: ellipsis; white-space: nowrap; }
.ds-facts { grid-column: 1 / -1; display: flex; align-items: center; gap: 20px; overflow: hidden; color: var(--k-text-2); font-size: 13px; white-space: nowrap; font-variant-numeric: tabular-nums; }
.ds-fixes { grid-column: 1 / -1; display: flex; align-items: center; gap: 12px; min-width: 0; }
.ds-fixes small { flex: none; color: var(--k-text-3); font-size: 12.5px; }
.ds-row { display: flex; gap: 4px; min-width: 0; padding: 2px; overflow-x: auto; scrollbar-width: none; }
.ds-row::-webkit-scrollbar { display: none; }
.ds-row button { flex: none; min-width: 28px; height: 28px; padding: 0 6px; border: 1.5px solid color-mix(in srgb, var(--k-ok-solid) 45%, var(--k-surface)); border-radius: 14px; background: none; color: var(--k-text-2); font-size: 12px; font-variant-numeric: tabular-nums; cursor: pointer; }
.ds-row button:not([data-state='released']) { border-style: dashed; border-color: var(--k-line); }
.ds-row button:hover { border-color: var(--k-ok-solid); color: var(--k-text); }
.ds-row button[aria-pressed='true'] { border-color: var(--k-accent-solid); background: var(--k-accent-solid); color: var(--k-on-accent); }
.ds-open { grid-column: 2; grid-row: 1; }
.ds.is-side { flex: none; grid-template-columns: minmax(0, 1fr); grid-template-rows: 34px auto auto auto auto; align-content: start; gap: 14px; width: 304px; height: auto; padding: 22px 24px; border-top: 0; border-left: var(--k-bw) solid var(--k-line); }
.is-side header { flex-wrap: wrap; }
.is-side time { flex: 1 0 100%; margin-top: -6px; }
.is-side .ds-text { margin-top: 18px; }
.is-side .ds-name { -webkit-line-clamp: 4; }
.is-side .ds-goal { display: -webkit-box; margin-top: 8px !important; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 5; }
.is-side .ds-facts { flex-direction: column; align-items: flex-start; gap: 4px; }
.is-side .ds-fixes { flex-direction: column; align-items: flex-start; gap: 6px; }
.is-side .ds-row { flex-wrap: wrap; max-height: 164px; overflow-y: auto; }
.is-side .ds-open { grid-column: 1; grid-row: auto; justify-self: start; }
@media (max-width: 680px) {
  .ds { grid-template-rows: 40px auto auto auto; gap: 3px 8px; height: 228px; padding: 10px 14px 14px; box-shadow: 0 -10px 24px -18px rgba(0, 0, 0, .5); }
  .ds header { flex-wrap: wrap; gap: 0 8px; align-content: center; }
  .ds .dm { --dm: 22px; }
  .ds h4 { font-size: 18px; line-height: 22px; }
  .ds time { flex: 1 0 100%; font-size: 12px; line-height: 16px; }
  .ds-text { padding-top: 6px; }
  .ds-name { font-size: 14px; line-height: 21px; }
  .ds-goal { display: -webkit-box; line-height: 19px; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
  .ds-facts { gap: 14px; font-size: 12.5px; }
}
</style>
