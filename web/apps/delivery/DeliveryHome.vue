<script setup lang="ts">
// 首页只回答两件事：总体怎么样、有什么要我管。往下走的四个入口各说一个数字。
// 两种版式内容相同：ring 居中、环是主角；steps 左边是台阶、右边是要处理的事和入口。
import { computed } from 'vue'
import { KButton } from '../../packages/kite-app-ui/src'
import DeliveryDays from './DeliveryDays.vue'
import DeliveryNumber from './DeliveryNumber.vue'
import DeliveryRing from './DeliveryRing.vue'
import DeliverySteps from './DeliverySteps.vue'
import next from './icons/next.svg'
import { iconSrc } from './icon'
import { t } from './i18n'
import { ENTRIES, ENTRY, MOOD, homeOf, type Entry, type HomeTodo } from './home'
import type { DeliveryAct, DeliveryVersion } from './types'
import { PHASES } from './steps'
import { ago } from './work'

const props = defineProps<{ version?: DeliveryVersion; layout: 'ring' | 'steps'; busy?: boolean }>()
const emit = defineEmits<{ enter: [e: Entry]; handle: [x: HomeTodo]; act: [a: DeliveryAct]; all: []; add: [] }>()
const home = computed(() => props.version && homeOf(props.version))
const blank = PHASES.map((key) => ({ key, mark: 'todo' as const, text: '', fill: 0 }))
const first = computed(() => home.value?.todos[0])
const more = computed(() => (home.value?.todos.length ?? 1) - 1)
const mood = computed(() => home.value?.mood ?? 'idle')
const name = (e: Entry) => t(e === 'sessions' ? 'delivery.entry.sessions' : `delivery.tab.${e === 'accept' ? 'items' : e}`)
const days = computed(() => (props.version?.failed?.robin === true ? undefined : props.version?.daily))
const from = (x: HomeTodo) => [x.from, x.minutes === undefined ? '' : t('delivery.waited', { time: ago(x.minutes) })].filter(Boolean).join(' · ')
</script>

<template>
  <section class="dh" :class="[`is-${layout}`, { 'is-empty': !version, 'is-loading': version?.loading }]" :data-mood="mood" :aria-busy="version?.loading" data-testid="delivery-home">
    <DeliveryRing v-if="layout === 'ring'" class="dh-chart" :stages="home?.stages ?? blank" :mood="mood" :phase="home?.phase ?? -1" :busy="!!home?.busy">
      <i class="k-ico dh-ico" :class="{ 'is-big': !home?.figure }" :style="iconSrc(MOOD[mood])" aria-hidden="true"></i>
      <template v-if="home?.figure"><p class="dh-num" data-testid="home-figure"><b><DeliveryNumber :value="home.figure.a" /></b><span>/{{ home.figure.b }}</span></p><small class="dh-of">{{ home.figure.label }}</small></template>
    </DeliveryRing>
    <DeliverySteps v-else class="dh-chart" :stages="home?.stages ?? blank" :mood="mood" :phase="home?.phase ?? -1" :busy="!!home?.busy" :days="days" />

    <header class="dh-say" aria-live="polite">
      <i v-if="layout === 'steps'" class="k-ico dh-ico is-big" :style="iconSrc(MOOD[mood])" aria-hidden="true"></i>
      <div>
        <h1 data-testid="home-title">{{ version ? home!.title : t('delivery.home.empty') }}</h1>
        <p data-testid="home-sub"><DeliveryDays v-if="layout === 'ring' && version?.step === 'develop' && days" class="dh-days" :days="days" />{{ home?.sub }}</p>
      </div>
      <p v-if="layout === 'steps' && home?.figure" class="dh-num" data-testid="home-figure"><b><DeliveryNumber :value="home.figure.a" /></b><span>/{{ home.figure.b }}</span><small class="dh-of">{{ home.figure.label }}</small></p>
    </header>

    <div class="dh-todo">
      <KButton v-if="!version" class="delivery-solid" @click="emit('add')">{{ t('delivery.add') }}</KButton>
      <article v-else-if="first && !version.loading" :key="first.id" class="dh-card" data-testid="home-todo">
        <div class="dh-what"><b v-if="first.title" :title="first.title">{{ first.title }}</b><small v-if="from(first)">{{ from(first) }}</small></div>
        <div class="dh-acts">
          <button v-if="more" type="button" class="k-link dh-more" data-testid="home-more" @click="emit('all')">{{ t('delivery.home.more', { n: more }) }}</button>
          <KButton v-if="first.second" :disabled="busy" @click="emit('act', first.second)">{{ t(`delivery.act.${first.second}`) }}</KButton>
          <KButton class="delivery-solid" :disabled="busy" data-testid="delivery-main" @click="emit('handle', first)">{{ first.label }}</KButton>
        </div>
      </article>
    </div>

    <nav v-if="version" class="dh-ways">
      <button v-for="e in ENTRIES" :key="e" type="button" :data-entry="e" data-testid="home-entry" @click="emit('enter', e)">
        <i class="k-ico" :style="iconSrc(ENTRY[e])" aria-hidden="true"></i><span>{{ name(e) }}</span><small>{{ version.loading ? '' : home!.entries[e] }}</small><i class="k-ico dh-go" :style="iconSrc(next)" aria-hidden="true"></i>
      </button>
    </nav>
    <div v-else class="dh-ways" aria-hidden="true"></div>
  </section>
</template>

<style scoped>
.dh { flex: 1 1 0; min-height: 0; --mood: var(--k-ok); }
.dh[data-mood='mine'] { --mood: var(--k-warn); }
.dh[data-mood='stuck'] { --mood: var(--k-bad); }
.dh[data-mood='idle'], .dh[data-mood='lost'] { --mood: var(--k-text-3); }
.dh-ico { flex: none; width: 34px; height: 34px; color: var(--mood); }
.dh-ico.is-big { width: 64px; height: 64px; }
.dh h1, .dh p { margin: 0; }
.dh h1 { font-weight: 650; letter-spacing: 0; white-space: nowrap; }
.dh-say p { color: var(--k-text-2); font-variant-numeric: tabular-nums; }
.dh-num { color: var(--k-text-3); font-variant-numeric: tabular-nums; white-space: nowrap; }
.dh-num b { color: var(--k-text); font-weight: 650; }
.dh-of { color: var(--k-text-3); font-size: 13px; }
.dh-card { display: flex; align-items: center; gap: 16px; height: 100%; padding: 0 16px 0 20px; border-radius: 14px; background: var(--k-surface-2); animation: dh-nudge 1.1s ease-out 2; }
.dh[data-mood='mine'] .dh-card { background: var(--k-warn-bg); }
.dh[data-mood='stuck'] .dh-card { background: var(--k-bad-bg); }
@keyframes dh-nudge { from { box-shadow: 0 0 0 0 color-mix(in srgb, var(--mood) 55%, transparent); } to { box-shadow: 0 0 0 12px transparent; } }
.dh-what { flex: 1 1 auto; min-width: 0; }
.dh-what b { display: -webkit-box; overflow: hidden; font-size: 15px; font-weight: 600; line-height: 22px; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.dh-what small { color: var(--k-text-2); font-size: 12.5px; }
.dh-acts { flex: none; display: flex; align-items: center; gap: 10px; white-space: nowrap; }
.dh-more { font-size: 13px; }
.dh-ways button { display: grid; align-items: center; min-width: 0; border: 0; border-radius: 12px; background: none; color: var(--k-text-2); font-size: 14px; text-align: left; cursor: pointer; transition: background .15s; }
.dh-ways button:hover { background: var(--k-surface-2); color: var(--k-text); }
.dh-ways .k-ico { width: 22px; height: 22px; color: var(--k-accent); }
.dh-ways small { overflow: hidden; color: var(--k-text-3); font-size: 13px; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.dh-ways .dh-go { width: 16px; height: 16px; color: var(--k-text-3); }
.is-loading .dh-say, .is-loading .dh-num, .is-loading .dh-of, .is-loading .dh-ico { opacity: 0; }

.is-ring { display: grid; grid-template-rows: auto 74px 84px 84px; justify-items: center; align-content: center; gap: 26px; padding: 20px 24px 28px; }
.is-ring .dh-num { font-size: 22px; line-height: 1.1; }
.is-ring .dh-num b { font-size: 60px; }
.is-ring .dh-ico:not(.is-big) { margin-bottom: 4px; }
.is-ring .dh-ico.is-big { width: 88px; height: 88px; }
.is-ring .dh-say { width: 100%; text-align: center; }
.is-ring h1 { font-size: 30px; line-height: 42px; }
.is-ring .dh-say p { display: flex; align-items: center; justify-content: center; gap: 10px; height: 26px; font-size: 14.5px; }
.is-ring .dh-days { width: 60px; height: 22px; }
.is-ring .dh-todo { width: min(680px, 100%); }
.is-ring.is-empty .dh-todo { display: grid; justify-content: center; align-content: start; }
.is-ring .dh-ways { display: grid; grid-template-columns: repeat(4, 1fr); gap: 8px; width: min(800px, 100%); }
.is-ring .dh-ways button { grid-template: auto auto / 22px minmax(0, 1fr) 16px; gap: 2px 12px; padding: 0 14px 0 18px; }
.is-ring .dh-ways button > .k-ico:first-child { grid-row: span 2; }
.is-ring .dh-ways span { grid-area: 1 / 2; align-self: end; }
.is-ring .dh-ways small { grid-area: 2 / 2; align-self: start; }
.is-ring .dh-go { grid-area: 1 / 3 / span 2; }

.is-steps { display: grid; grid-template: 132px minmax(0, 1fr) / minmax(0, 1fr) clamp(290px, 30%, 380px); gap: 20px 40px; padding: 28px 32px 32px; }
.is-steps .dh-say { grid-area: 1 / 1; display: flex; align-items: center; gap: 20px; }
.is-steps .dh-chart { grid-area: 2 / 1; padding-top: 30px; }
.is-steps h1 { font-size: 34px; line-height: 46px; }
.is-steps .dh-say div p { height: 26px; font-size: 15px; }
.is-steps .dh-num { margin-left: auto; font-size: 20px; text-align: right; line-height: 1.1; }
.is-steps .dh-num b { font-size: 48px; }
.is-steps .dh-of { display: block; margin-top: 4px; }
.is-steps .dh-todo { grid-area: 1 / 2; }
.is-steps.is-empty .dh-todo { display: grid; align-content: center; justify-content: start; }
.is-steps .dh-card { flex-direction: column; align-items: stretch; justify-content: space-between; gap: 8px; padding: 16px 16px 14px 18px; }
.is-steps .dh-acts { justify-content: flex-end; }
.is-steps .dh-more { margin-right: auto; }
.is-steps .dh-ways { grid-area: 2 / 2; display: grid; align-content: end; gap: 4px; }
.is-steps .dh-ways button { grid-template-columns: 22px auto minmax(0, 1fr) 16px; gap: 14px; height: 64px; padding: 0 14px 0 18px; }
.is-steps .dh-ways small { text-align: right; }
@media (max-width: 1000px) { .is-steps { gap: 16px 20px; padding: 20px; } .is-steps .dh-of { font-size: 12px; } .is-steps h1 { font-size: 26px; } .is-steps .dh-say { gap: 14px; } .is-steps .dh-say .dh-ico { width: 46px; height: 46px; } .is-steps .dh-num b { font-size: 34px; } }
@media (max-width: 680px) {
  .dh { flex: none; min-height: calc(100dvh - 54px); }
  .is-ring { grid-template-rows: auto 64px 112px 148px; gap: 18px; padding: 34px 12px 16px; }
  .is-ring h1 { font-size: 25px; line-height: 36px; }
  .is-ring .dh-num b { font-size: 46px; }
  .is-ring .dh-ico:not(.is-big) { width: 26px; height: 26px; }
  .dh .dh-card { flex-direction: column; align-items: stretch; justify-content: space-between; gap: 6px; padding: 13px 12px 12px 16px; }
  .dh .dh-acts { justify-content: flex-end; }
  .dh .dh-more { margin-right: auto; }
  .is-ring .dh-ways { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 4px; }
  .is-ring .dh-ways button { padding: 0 8px 0 12px; }
  .is-steps { grid-template: 78px 112px minmax(0, 1fr) 92px / minmax(0, 1fr); gap: 16px; padding: 12px 12px 16px; }
  .is-steps .dh-todo { grid-area: 2 / 1; }
  .is-steps .dh-chart { grid-area: 3 / 1; }
  .is-steps .dh-ways { grid-area: 4 / 1; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 2px; }
  .is-steps .dh-ways button { grid-template: 24px 20px 32px / minmax(0, 1fr); justify-items: center; gap: 2px; height: 92px; padding: 6px 2px 0; font-size: 13px; }
  .is-steps .dh-ways small { max-width: 100%; font-size: 11.5px; line-height: 15px; text-align: center; white-space: normal; align-self: start; }
  .is-steps .dh-go { display: none; }
  .is-steps h1 { font-size: 21px; line-height: 30px; white-space: normal; }
  .is-steps .dh-say { gap: 10px; }
  .is-steps .dh-say .dh-ico { width: 40px; height: 40px; }
  .is-steps .dh-say div p { height: auto; font-size: 13px; }
  .is-steps .dh-num { font-size: 15px; }
  .is-steps .dh-num b { font-size: 30px; }
}
</style>
