<script setup lang="ts">
// 首页上的一小段来时路：最近几个主版本，当前的最亮，往前渐淡，后面排着的一个用虚线。窄屏只留前两个。
import { computed } from 'vue'
import DeliveryMark from './DeliveryMark.vue'
import next from './icons/next.svg'
import { iconSrc } from './icon'
import { t } from './i18n'
import { spoken, when, type Stop } from './journey'
const props = defineProps<{ stops: Stop[]; /** 正在看哪一版 */ version: string }>()
const emit = defineEmits<{ open: [version: string]; all: [] }>()
const all = computed(() => {
  const fixed = props.stops.flatMap((s) => s.fixes.filter((f) => f.now).map((f) => ({ host: s, fix: f })))[0]
  if (!fixed) return props.stops
  const { host, fix } = fixed
  return props.stops.flatMap((s) => (s === host ? [s, fix] : [s]))
})
const near = computed(() => {
  const now = all.value.findIndex((s) => s.now), at = Math.max(0, now), from = Math.max(0, at - 5)
  const list = all.value.slice(from, at + 2)
  const year = [...list].reverse().find((s) => s.date)?.date?.slice(0, 4)
  // 排在当前版本后面的才是「接下来」，更早的只说还没开始
  const planned = (i: number) => t(from + i > now ? 'delivery.journey.next' : 'delivery.journey.planned')
  return list.map((s, i) => ({ ...s, back: at - from - i, under: s.state === 'planned' ? planned(i) : !s.date ? (s.state === 'active' && !s.now ? t('delivery.journey.active') : '') : s.date.startsWith(year!) ? when(s.date, 'day') : when(s.date, 'short') }))
})
const seen = (s: Stop) => s.version === props.version
</script>
<template>
  <nav class="dt" :aria-label="t('delivery.journey')" data-testid="home-trail">
    <button type="button" class="dt-all" data-testid="trail-all" @click="emit('all')">{{ t('delivery.journey') }}<i class="k-ico" :style="iconSrc(next)" aria-hidden="true"></i></button>
    <ol v-if="near.length">
      <li v-for="s in near" :key="s.id" :data-state="s.state" :class="{ 'is-now': s.now, 'is-seen': seen(s), 'is-far': s.back > 2 }" :style="{ '--lit': s.back > 0 ? 1 - s.back * .14 : 1 }">
        <button type="button" :aria-label="spoken(s)" :aria-current="seen(s) || undefined" data-testid="trail-stop" @click="emit('open', s.version)">
          <DeliveryMark v-if="s.now" :stop="s" /><i v-else class="dt-dot"></i><span>{{ s.version }}</span><small>{{ s.under }}</small><em v-if="s.short" aria-hidden="true">{{ s.short }}</em>
        </button>
      </li>
    </ol>
  </nav>
</template>
<style scoped>
.dt { flex: none; display: flex; align-items: center; gap: 12px; width: min(860px, 100% - 48px); height: 60px; margin: 10px auto 0; }
.dt-all { flex: none; align-self: flex-start; display: flex; align-items: center; gap: 2px; height: 28px; padding: 0 4px 0 8px; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); font-size: 13px; cursor: pointer; }
.dt-all:hover { background: var(--k-surface-2); color: var(--k-text); }
.dt ol { flex: 1 1 0; display: flex; min-width: 0; margin: 0; padding: 0; list-style: none; }
.dt li { position: relative; flex: 1 1 0; min-width: 0; }
.dt li::before { content: ''; position: absolute; top: 14px; left: -50%; width: 100%; height: 2px; background: color-mix(in srgb, var(--k-accent-solid) calc(var(--lit) * 70%), var(--k-surface)); }
.dt li:first-child::before { left: 0; width: 50%; background: linear-gradient(90deg, transparent, color-mix(in srgb, var(--k-accent-solid) calc(var(--lit) * 70%), var(--k-surface))); }
.dt li[data-state='planned']::before { height: 0; border-top: 2px dashed var(--k-line); background: none; }
.dt li button { position: relative; display: flex; flex-direction: column; align-items: center; width: 100%; height: 60px; padding: 0; border: 0; border-radius: 8px; background: none; color: var(--k-text-3); font-size: 11.5px; line-height: 15px; cursor: pointer; font-variant-numeric: tabular-nums; }
.dt small { height: 14px; font-size: 11px; line-height: 14px; white-space: nowrap; }
.dt-dot { width: 9px; height: 9px; margin: 10.5px 0 9.5px; border-radius: 50%; background: color-mix(in srgb, var(--k-accent-solid) calc(var(--lit) * 90%), var(--k-surface)); box-shadow: 0 0 0 3px var(--k-surface); transition: transform .15s; }
[data-state='planned'] .dt-dot { border: 1.5px solid var(--k-text-3); background: var(--k-surface); }
.dt li button:hover .dt-dot { transform: scale(1.3); }
.dt .dm { --dm: 21px; margin: 4.5px 0 3.5px; box-shadow: 0 0 0 3px var(--k-surface), 0 0 18px 4px color-mix(in srgb, var(--k-accent-solid) 34%, transparent); }
.dt li button:hover, .is-now span { color: var(--k-text); }
.is-seen span { color: var(--k-text); font-weight: 650; }
.dt em { position: absolute; top: 62px; left: 50%; z-index: 12; padding: 4px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-surface); box-shadow: var(--k-shadow-sm); color: var(--k-text); font-size: 12.5px; font-style: normal; line-height: 18px; white-space: nowrap; opacity: 0; transform: translate(-50%, -3px); pointer-events: none; transition: opacity .12s, transform .12s; }
.dt li button:is(:hover, :focus-visible) em { opacity: 1; transform: translate(-50%, 0); }
@media (max-height: 800px) { .dt { margin-top: 6px; } }
@media (max-width: 680px) { .dt { gap: 2px; width: calc(100% - 16px); } .dt :is(.is-far, em) { display: none; } .dt .is-far + li:not(.is-far)::before { left: 0; width: 50%; } .dt-all { padding-inline: 4px 0; font-size: 12.5px; } }
</style>
