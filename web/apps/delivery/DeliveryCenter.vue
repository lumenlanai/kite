<script setup lang="ts">
// 中间块：打开应用第一眼看的地方。开发段左边是谁在干活、右边是选中那个正在输出什么；其余各段换内容，位置和高度不变。
import { computed } from 'vue'
import { KButton, KSelect, KTag } from '../../packages/kite-app-ui/src'
import DeliveryOutput from './DeliveryOutput.vue'
import { lt, t } from './i18n'
import { narrow } from './narrow'
import { PHASES, actLabel, type Phase } from './steps'
import type { DeliveryAct, DeliveryPackage, DeliverySession, DeliveryVersion, ItemStatus } from './types'
import { byRole, count, lastLine, lost, ordered, passed, sessionTone, staleAt, stateText, type Move } from './work'

const props = defineProps<{ version: DeliveryVersion; view: Phase; move: Move; /** 「现在」一行被占用时，这一步的按钮放到这里 */ moved: boolean; busy?: boolean }>()
const emit = defineEmits<{ act: [act: DeliveryAct]; open: [id: string]; all: []; link: []; status: [s: ItemStatus]; packages: []; download: [p: DeliveryPackage] }>()
const picked = defineModel<string>('picked', { required: true })

const SHOWN = 9
const dev = computed(() => ordered(byRole(props.version, 'dev')))
/** 默认看正在输出的那个；用户选过的不因刷新而跳走。 */
const current = computed<DeliverySession | undefined>(() => {
  if (props.view === 0) return ordered(byRole(props.version, 'plan'))[0]
  if (props.view === 2) return ordered(byRole(props.version, 'accept'))[0]
  return props.version.sessions.find((s) => s.id === picked.value) ?? dev.value.find((s) => s.state === 'running') ?? dev.value[0]
})
const list = computed(() => {
  const top = dev.value.slice(0, SHOWN)
  const cur = current.value
  return cur && cur.role === 'dev' && !top.includes(cur) ? [...top.slice(0, SHOWN - 1), cur] : top
})
const options = computed(() => (current.value && !dev.value.includes(current.value) ? [...dev.value, current.value] : dev.value).map((s) => ({ value: s.id, label: lt(s.title) })))
const at = computed(() => dev.value.findIndex((s) => s.id === current.value?.id) + 1)
const facts = computed(() => {
  if (props.view !== 1 || lost(props.version, 'kite')) return ''
  if (!dev.value.length) return ''
  const run = count(dev.value, 'running')
  const wait = count(dev.value, 'waiting')
  return [run ? t('delivery.center.running', { n: run }) : t('delivery.center.idle'), wait ? t('delivery.center.waiting', { n: wait }) : ''].filter(Boolean).join(' · ')
})
const title = computed(() => t(props.view === 1 ? 'delivery.center.develop' : `delivery.phase.${PHASES[props.view]}`))
const stale = computed(() => staleAt(props.version, props.view === 0 ? 'robin' : props.view === 3 ? 'github' : 'kite'))
/** 这一段的主体读不到：换成错误态，外框不变。 */
const gone = computed(() => (props.view === 3 ? '' : lost(props.version, 'kite') ? t('delivery.cant', { source: t('delivery.source.kite') }) : ''))
const TALLY: ItemStatus[] = ['passed', 'failed', 'submitted', 'missing', 'unknown']
const tally = computed(() => TALLY.map((s) => ({ s, n: lost(props.version, 'flicker') ? '–' : props.version.items.filter((i) => i.status === s).length })))
const failed = computed(() => props.version.items.filter((i) => i.status === 'failed'))
const packages = computed(() => (props.version.noRepo || lost(props.version, 'github') || !props.version.candidate ? [] : props.version.packages))
const noPackages = computed(() => (props.version.noRepo ? t('delivery.none.github') : lost(props.version, 'github') ? t('delivery.cant', { source: 'GitHub' }) : props.version.candidate ? t('delivery.none.packages') : t('delivery.head.noCandidate')))
</script>

<template>
  <section class="lc" :class="{ 'is-tall': view === 1 && !narrow }" :data-view="PHASES[view]" data-testid="delivery-center">
    <header class="lc-head">
      <h3>{{ title }}</h3>
      <span class="lc-facts" data-testid="delivery-center-facts">{{ facts }}</span>
      <span v-if="stale" class="lc-stale" data-testid="delivery-stale">{{ t('delivery.asOf', { time: stale }) }}</span>
      <KButton size="sm" variant="primary" class="lc-main" :class="{ 'is-off': !moved }" :disabled="!moved || busy" data-testid="delivery-moved" @click="emit('act', move.act)">{{ t(actLabel(move.act)) }}</KButton>
    </header>

    <div v-if="version.loading" class="lc-body lc-wait" aria-busy="true"><i v-for="n in 8" :key="n"></i></div>
    <div v-else-if="gone" class="lc-body lc-blank" data-testid="delivery-center-gone"><p>{{ gone }}</p><div><KButton @click="emit('act', 'retry')">{{ t('delivery.act.retry') }}</KButton></div></div>
    <div v-else-if="view === 1 && !dev.length" class="lc-body lc-blank" data-testid="delivery-center-none">
      <p>{{ t('delivery.center.none') }}</p>
      <div><KButton @click="emit('act', 'startDev')">{{ t('delivery.act.startDev') }}</KButton><KButton data-testid="delivery-link-existing" @click="emit('link')">{{ t('delivery.linkExisting') }}</KButton></div>
    </div>

    <div v-else class="lc-body">
      <div v-if="view === 1 && narrow" class="lc-pick">
        <KSelect :model-value="current?.id ?? ''" :options="options" :label="t('delivery.center.pick')" data-testid="delivery-pick" @update:model-value="picked = $event" />
        <span>{{ at }}/{{ dev.length }}</span>
        <button type="button" class="lc-all" data-testid="delivery-all" @click="emit('all')">{{ t('delivery.center.all') }}</button>
      </div>
      <div v-else-if="view === 1" class="lc-list" data-testid="delivery-list">
        <button v-for="s in list" :key="s.id" type="button" class="lc-one" :class="{ 'is-on': s.id === current?.id }" :data-state="s.state" :aria-pressed="s.id === current?.id" data-testid="delivery-session" @click="picked = s.id">
          <span class="lc-name"><b>{{ lt(s.title) }}</b><KTag small :tone="sessionTone[s.state]">{{ stateText(s) }}</KTag></span>
          <small>{{ lastLine(s) || t(s.lines ? 'delivery.out.none' : 'delivery.out.unreadable') }}</small>
        </button>
        <button type="button" class="lc-all" data-testid="delivery-all" @click="emit('all')">{{ t('delivery.center.all') }} <span>{{ version.sessions.length }}</span></button>
      </div>
      <div v-else-if="view === 0" class="lc-side"><h4>{{ t('delivery.center.goal') }}</h4><p class="lc-goal" :class="{ 'k-dim': !version.goal }">{{ version.goal ? lt(version.goal) : t('delivery.center.noGoal') }}</p></div>
      <div v-else-if="view === 2" class="lc-tally">
        <button v-for="x in tally" :key="x.s" type="button" :data-status="x.s" :disabled="!x.n || x.n === '–'" data-testid="delivery-tally" @click="emit('status', x.s)"><b>{{ x.n }}</b><span>{{ t(`delivery.item.${x.s}`) }}</span></button>
      </div>
      <div v-else class="lc-side lc-facts-list">
        <h4>{{ t('delivery.center.candidate') }}</h4><p>{{ version.candidate ? `${version.version} ${version.candidate} · ${lt(version.candidateAt)}` : t('delivery.head.noCandidate') }}</p>
        <template v-if="version.releasedAt"><h4>{{ t('delivery.center.released') }}</h4><p>{{ lt(version.releasedAt) }}</p></template>
        <h4>{{ t('delivery.center.accepted') }}</h4>
        <p>{{ version.noRecord || !version.items.length ? t('delivery.noRecord') : t('delivery.center.passedOf', { a: passed(version), b: version.items.length }) }}</p>
        <template v-if="failed.length"><h4>{{ t('delivery.center.failed') }}</h4><p v-for="f in failed.slice(0, version.releasedAt ? 2 : 3)" :key="f.id" class="lc-cut">{{ lt(f.title) }}</p></template>
      </div>

      <div v-if="view === 3" class="lc-packs">
        <h4>{{ t('delivery.center.packages') }}</h4>
        <p v-if="!packages.length" class="lc-nopack">{{ noPackages }}</p>
        <template v-else>
          <button v-for="p in packages.slice(0, narrow ? 3 : 5)" :key="p.id" type="button" class="lc-pack" data-testid="delivery-pack" @click="emit('download', p)"><span class="lc-cut">{{ p.name }}</span><small>{{ p.size }}</small></button>
          <button type="button" class="lc-all" @click="emit('packages')">{{ t('delivery.center.allPackages') }} <span>{{ packages.length }}</span></button>
        </template>
      </div>
      <DeliveryOutput v-else class="lc-out" :session="current" :version="version" @open="emit('open', $event)" />
    </div>
  </section>
</template>

<style scoped>
.lc { flex: none; display: flex; flex-direction: column; height: 316px; margin: 12px 16px 6px; overflow: hidden; border: var(--k-bw) solid var(--k-accent-soft); border-radius: 12px; background: var(--k-surface); box-shadow: var(--k-shadow-sm); }
.lc-head { flex: none; display: flex; align-items: center; gap: 10px; height: 44px; padding: 0 10px 0 16px; border-bottom: var(--k-bw) solid var(--k-line-2); }
.lc-head h3 { flex: none; margin: 0; font-size: 15px; font-weight: 600; }
.lc-facts, .lc-stale { min-width: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.lc-stale { color: var(--k-warn); }
.lc-main { flex: none; min-width: 112px; margin-left: auto; }
.lc-main.is-off { visibility: hidden; }
.lc.is-tall { flex: 1 1 0; height: auto; margin: 0 16px 16px; }
.lc-body { flex: 1 1 0; display: grid; grid-template-columns: minmax(260px, 34%) minmax(0, 1fr); min-height: 0; }
.lc-out, .lc-packs { border-left: var(--k-bw) solid var(--k-line-2); }
.lc-blank { grid-template-columns: 1fr; place-content: center; justify-items: center; gap: 12px; color: var(--k-text-2); }
.lc-blank p { margin: 0; font-size: 15px; }
.lc-blank div { display: flex; gap: 8px; }
.lc-wait { grid-template-columns: 1fr 2fr; align-content: start; gap: 16px 24px; padding: 18px 16px; }
.lc-wait i { height: 34px; border-radius: 8px; background: var(--k-surface-2); }
.lc-list { display: flex; flex-direction: column; min-width: 0; min-height: 0; padding: 6px; }
.lc-one { flex: none; min-width: 0; height: 56px; padding: 6px 10px; border: 0; border-radius: 8px; background: none; text-align: left; cursor: pointer; }
.lc-one:hover { background: var(--k-surface-2); }
.lc-one.is-on { background: var(--k-accent-bg); }
.lc-name { display: flex; align-items: center; justify-content: space-between; gap: 8px; height: 23px; }
.lc-name b, .lc-one small, .lc-cut { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.lc-name b { font-size: 13.5px; font-weight: 500; }
.lc-one.is-on b { color: var(--k-accent-strong); font-weight: 600; }
.lc-one small { display: block; color: var(--k-text-3); font-size: 12px; line-height: 19px; }
.lc-all { flex: none; align-self: flex-start; min-height: 30px; margin-top: auto; padding: 0 10px; border: 0; border-radius: 6px; background: none; color: var(--k-accent); font-size: 12.5px; cursor: pointer; }
.lc-all:hover { background: var(--k-surface-2); }
.lc-all span { color: var(--k-text-3); font-variant-numeric: tabular-nums; }
.lc-side { min-width: 0; min-height: 0; padding: 14px 16px; overflow: hidden; }
.lc h4 { margin: 0 0 4px; color: var(--k-text-3); font-size: 12px; font-weight: 500; }
.lc-side p { margin: 0; font-size: 13.5px; }
.lc-goal { display: -webkit-box; overflow: hidden; line-height: 26px; -webkit-box-orient: vertical; -webkit-line-clamp: 5; }
.lc-facts-list p + h4 { margin-top: 10px; }
.lc-tally { display: grid; grid-template-rows: repeat(5, 1fr); min-width: 0; padding: 8px; }
.lc-tally button { display: flex; align-items: center; gap: 12px; min-width: 0; padding: 0 12px; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); font-size: 13.5px; text-align: left; cursor: pointer; }
.lc-tally button:hover:not(:disabled) { background: var(--k-surface-2); }
.lc-tally button:disabled { color: var(--k-text-3); cursor: default; }
.lc-tally b { width: 2.4ch; color: var(--k-text); font-size: 22px; font-weight: 600; text-align: right; font-variant-numeric: tabular-nums; }
.lc-tally button:disabled b { color: var(--k-text-3); font-weight: 400; }
.lc-tally [data-status='passed']:not(:disabled) b { color: var(--k-ok); }
.lc-tally [data-status='failed']:not(:disabled) b { color: var(--k-bad); }
.lc-tally [data-status='unknown']:not(:disabled) b { color: var(--k-warn); }
.lc-packs { display: flex; flex-direction: column; min-width: 0; min-height: 0; padding: 12px 10px 6px; overflow: hidden; background: var(--k-bg); }
.lc-packs h4 { flex: none; padding: 0 10px; }
.lc-pack { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 12px; min-width: 0; height: 36px; padding: 0 10px; border: 0; border-radius: 8px; background: none; color: var(--k-text); font-size: 13px; cursor: pointer; }
.lc-pack:hover { background: var(--k-surface-2); color: var(--k-accent); }
.lc-pack small { flex: none; color: var(--k-text-3); font-size: 12px; font-variant-numeric: tabular-nums; }
.lc-nopack { flex: 1; display: grid; place-items: center; margin: 0; color: var(--k-text-3); font-size: 13px; }
@media (max-width: 680px) {
  .lc { height: 340px; margin: 10px 12px 4px; }
  .lc-head { padding-left: 12px; }
  .lc-body { display: flex; flex-direction: column; }
  .lc-blank { justify-content: center; align-items: center; }
  .lc-out, .lc-packs { flex: 1 1 0; border-top: var(--k-bw) solid var(--k-line-2); border-left: 0; }
  .lc-pick { flex: none; display: flex; align-items: center; gap: 8px; height: 44px; padding: 0 12px; color: var(--k-text-3); font-size: 12px; font-variant-numeric: tabular-nums; }
  .lc-pick .lc-all { margin: 0 -10px 0 auto; align-self: center; }
  .lc-pick :deep(.k-select select) { max-width: 180px; text-overflow: ellipsis; }
  .lc-side { flex: none; max-height: 172px; padding: 10px 12px; }
  .lc-goal { -webkit-line-clamp: 3; line-height: 22px; }
  .lc-tally { flex: none; grid-template: 1fr / repeat(5, 1fr); height: 62px; padding: 4px; }
  .lc-tally button { flex-direction: column; justify-content: center; gap: 0; padding: 0 2px; font-size: 11px; line-height: 14px; text-align: center; }
  .lc-tally b { width: auto; font-size: 17px; line-height: 24px; }
  .lc-facts-list { display: grid; grid-template-columns: auto minmax(0, 1fr); align-content: start; gap: 2px 10px; }
  .lc-facts-list h4, .lc-facts-list p + h4 { margin: 2px 0 0; }
  .lc-facts-list p { grid-column: 2; font-size: 13px; }
}
</style>
