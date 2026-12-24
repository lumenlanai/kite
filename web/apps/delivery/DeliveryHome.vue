<script setup lang="ts">
// 首页只回答两件事：总体怎么样、有什么要我管。环是唯一的主角；往下走的四个入口各说一个环上没有的数。
import { computed } from 'vue'
import { KButton } from '../../packages/kite-app-ui/src'
import DeliveryDays from './DeliveryDays.vue'
import DeliveryNumber from './DeliveryNumber.vue'
import DeliveryRing from './DeliveryRing.vue'
import box from './icons/output.svg'
import next from './icons/next.svg'
import { iconSrc } from './icon'
import { t } from './i18n'
import { ENTRIES, ENTRY, homeOf, moodIcon, pageName, type HomeTodo } from './home'
import type { DeliveryAct, DeliveryVersion, Page } from './types'
import { ago, type Stage } from './work'

const props = defineProps<{ version?: DeliveryVersion; busy?: boolean }>()
const emit = defineEmits<{ enter: [e: Page, id?: string]; handle: [x: HomeTodo]; act: [a: DeliveryAct]; all: []; add: [] }>()
const home = computed(() => props.version && homeOf(props.version))
/** 还没有产品，或还没选好对应的项目：只有一句话和一个按钮 */
const blank = computed(() => !props.version || props.version.step === 'setup')
const first = computed(() => home.value?.todos[0])
const FROM: Record<Stage['key'], Page> = { plan: 'reqs', develop: 'reqs', accept: 'accept', release: 'output' }
const days = computed(() => (props.version?.step !== 'develop' || props.version.loading || props.version.failed?.robin === true ? undefined : props.version.daily))
const from = (x: HomeTodo) => [x.from, x.minutes === undefined ? '' : t('delivery.waited', { time: ago(x.minutes) })].filter(Boolean).join(' · ')
const all = computed(() => t(props.version?.todosMore ? 'delivery.totalMore' : 'delivery.total', { n: home.value?.todos.length ?? 0 }))
</script>

<template>
  <section v-if="blank" class="dh is-blank" data-testid="delivery-home">
    <i class="k-ico" :style="iconSrc(box)" aria-hidden="true"></i>
    <h1 data-testid="home-title">{{ version ? first?.title : t('delivery.empty.title') }}</h1>
    <KButton class="delivery-solid" data-testid="delivery-main" @click="version && first ? emit('handle', first) : emit('add')">{{ version ? first?.label : t('delivery.add') }}</KButton>
  </section>
  <section v-else-if="version && home" class="dh" :data-mood="home.mood" :aria-busy="version.loading" data-testid="delivery-home">
    <DeliveryRing class="dh-chart" :stages="home.stages" :mood="home.mood" :phase="home.phase" :busy="home.busy" :told="!!home.figure" :loading="version.loading" @enter="emit('enter', FROM[$event])">
      <template v-if="version.loading"><i class="delivery-bone is-round" aria-hidden="true"></i></template>
      <template v-else>
        <i class="k-ico dh-ico" :class="{ 'is-big': !home.figure }" :style="iconSrc(moodIcon(home))" aria-hidden="true"></i>
        <template v-if="home.figure"><p class="dh-num" data-testid="home-figure"><b><DeliveryNumber :value="home.figure.a" /></b><span>/{{ home.figure.b }}</span></p><small class="dh-of">{{ home.figure.label }}</small></template>
      </template>
    </DeliveryRing>

    <header class="dh-say" aria-live="polite">
      <h1 :class="{ 'is-long': home.mood === 'lost' || home.mood === 'plain' }" data-testid="home-title"><i v-if="version.loading" class="delivery-bone is-title" aria-hidden="true"></i>{{ home.title }}</h1>
      <p data-testid="home-sub"><DeliveryDays v-if="days" class="dh-days" :days="days" />{{ home.mood === 'plain' ? '' : home.sub }}</p>
    </header>

    <div class="dh-todo" :class="{ 'is-quiet': !first?.title }">
      <template v-if="version.loading"></template>
      <article v-else-if="first?.title" :key="first.id" class="dh-card" data-testid="home-todo">
        <div class="dh-what">
          <b :title="first.title">{{ first.title }}</b>
          <p v-if="from(first) || home.todos.length > 1"><small v-if="from(first)">{{ from(first) }}</small><button v-if="home.todos.length > 1" type="button" class="k-link dh-more" data-testid="home-more" @click="emit('all')">{{ all }}</button></p>
        </div>
        <div class="dh-acts">
          <KButton v-if="first.second" :disabled="busy" @click="emit('act', first.second)">{{ t(`delivery.act.${first.second}`) }}</KButton>
          <KButton v-if="first.label" class="delivery-solid" :disabled="busy" data-testid="delivery-main" @click="first.go ? emit('enter', first.go.page, first.go.id) : emit('handle', first)">{{ first.label }}</KButton>
        </div>
      </article>
      <KButton v-else-if="first" :disabled="busy" data-testid="delivery-main" @click="emit('handle', first)">{{ first.label }}</KButton>
      <KButton v-else-if="home.look" :disabled="busy" data-testid="home-look" @click="home.look.act ? emit('act', home.look.act) : emit('enter', 'sessions')">{{ home.look.label }}</KButton>
    </div>

    <nav class="dh-ways">
      <button v-for="e in ENTRIES" :key="e" type="button" :data-entry="e" data-testid="home-entry" @click="emit('enter', e)">
        <i class="k-ico" :style="iconSrc(ENTRY[e])" aria-hidden="true"></i>
        <span class="dh-way"><span>{{ pageName(e) }}</span><i v-if="version.loading" class="delivery-bone" aria-hidden="true"></i><small v-else>{{ home.entries[e] }}</small></span>
        <i class="k-ico dh-go" :style="iconSrc(next)" aria-hidden="true"></i>
      </button>
    </nav>
  </section>
</template>

<style scoped>
.dh { flex: 1 1 0; display: grid; grid-template-columns: minmax(0, 1fr); grid-template-rows: auto 74px 84px 68px; justify-items: center; align-content: center; gap: 24px; min-height: 0; padding: 32px 24px 24px; --mood: var(--k-ok); }
.dh[data-mood='mine'] { --mood: var(--k-warn); }
.dh[data-mood='stuck'] { --mood: var(--k-bad); }
.dh[data-mood='lost'] { --mood: var(--k-text-3); }
.dh[data-mood='plain'] { --mood: var(--k-accent); }
.dh-ico { flex: none; width: 34px; height: 34px; margin-bottom: 4px; color: var(--mood); }
.dh-ico.is-big { width: 88px; height: 88px; margin: 0; }
.dh h1, .dh p { margin: 0; }
.dh h1 { height: 44px; font-size: 34px; font-weight: 650; line-height: 44px; letter-spacing: 0; white-space: nowrap; }
.dh h1.is-long { font-size: 24px; }
.dh-say { width: 100%; text-align: center; }
.dh-say p { display: flex; align-items: center; justify-content: center; gap: 10px; height: 26px; margin-top: 4px; color: var(--k-text-2); font-size: 14.5px; font-variant-numeric: tabular-nums; }
.dh-days { width: 60px; height: 22px; }
.dh-num { color: var(--k-text-3); font-size: 22px; line-height: 1.1; font-variant-numeric: tabular-nums; white-space: nowrap; }
.dh-num b { color: var(--k-text); font-size: 60px; font-weight: 650; }
.dh-of { color: var(--k-text-3); font-size: 13px; }
.dh-todo { width: min(680px, 100%); }
.dh-todo.is-quiet { display: grid; justify-content: center; align-content: start; }
.dh-card { display: flex; align-items: center; gap: 16px; height: 100%; padding: 0 16px 0 20px; border-radius: 14px; background: var(--k-surface-2); animation: dh-nudge 1.1s ease-out 2; }
.dh[data-mood='mine'] .dh-card { background: var(--k-warn-bg); }
.dh[data-mood='stuck'] .dh-card { background: var(--k-bad-bg); }
@keyframes dh-nudge { from { box-shadow: 0 0 0 0 color-mix(in srgb, var(--mood) 55%, transparent); } to { box-shadow: 0 0 0 12px transparent; } }
.dh-what { flex: 1 1 auto; min-width: 0; }
.dh-what b { display: -webkit-box; overflow: hidden; font-size: 15px; font-weight: 600; line-height: 22px; overflow-wrap: anywhere; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.dh-what p { display: flex; align-items: center; gap: 12px; height: 22px; font-size: 12.5px; }
.dh-what small { min-width: 0; overflow: hidden; color: var(--k-text-2); font-size: 12.5px; text-overflow: ellipsis; white-space: nowrap; }
.dh-more { flex: none; font-size: 13px; }
.dh-acts { flex: none; display: flex; align-items: center; gap: 10px; white-space: nowrap; }
.dh-ways { display: grid; grid-template-columns: repeat(4, 1fr); gap: 12px; width: min(800px, 100%); }
.dh-ways button { display: flex; align-items: center; gap: 12px; min-width: 0; padding: 0 12px 0 16px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-surface); color: var(--k-text); font-size: 14px; text-align: left; cursor: pointer; transition: border-color .15s, background .15s; }
.dh-ways button:hover { border-color: var(--k-accent-solid); background: var(--k-accent-bg); }
.dh-ways button:focus-visible { outline: 2px solid var(--k-ring); outline-offset: 2px; }
.dh-ways .k-ico { flex: none; width: 22px; height: 22px; color: var(--k-accent); }
.dh-way { flex: 1 1 auto; min-width: 0; }
.dh-way > * { display: block; line-height: 21px; }
.dh-way small { overflow: hidden; color: var(--k-text-3); font-size: 12.5px; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.dh-ways .dh-go { width: 16px; height: 16px; color: var(--k-text-3); transition: transform .15s; }
.dh-ways button:is(:hover, :focus-visible) .dh-go { color: var(--k-accent); transform: translateX(3px); }

.dh.is-blank { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 24px; padding: 24px; text-align: center; }
.is-blank .k-ico { width: 88px; height: 88px; color: var(--k-accent-soft); }
.dh.is-blank h1 { max-width: 560px; height: auto; font-size: 24px; line-height: 36px; white-space: normal; text-wrap: balance; }
@media (max-height: 800px) { .dh { gap: 18px; padding: 18px 24px 12px; } }
@media (max-width: 1000px) {
  .dh { grid-template-rows: auto 74px 84px 116px; gap: 16px; padding: 20px 24px 12px; }
  .dh-ways { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
}
@media (max-width: 680px) {
  .dh { flex: none; grid-template-rows: auto 66px 104px 124px; gap: 18px; min-height: calc(100dvh - 54px); padding: 40px 12px 16px; }
  .dh h1 { height: 36px; font-size: 27px; line-height: 36px; }
  .dh h1.is-long { font-size: 19px; }
  .dh-num b { font-size: 46px; }
  .dh-ico:not(.is-big) { width: 26px; height: 26px; }
  .dh-card { gap: 12px; padding: 0 12px 0 16px; }
  .dh-what b { font-size: 14.5px; line-height: 20px; -webkit-line-clamp: 4; }
  .dh-what b:not(:last-child) { -webkit-line-clamp: 3; }
  .dh-what p { flex-direction: column; align-items: flex-start; gap: 0; height: auto; }
  .dh-what small { max-width: 100%; line-height: 18px; }
  .dh-more { min-height: 20px; padding: 0; }
  .dh-acts { flex-direction: column-reverse; align-items: stretch; gap: 8px; }
  .dh-ways button { gap: 10px; padding: 0 10px 0 12px; }
}
.dt + .dh { min-height: 0; }
@media (max-width: 680px) { .dt + .dh { min-height: calc(100dvh - 124px); } }
</style>
