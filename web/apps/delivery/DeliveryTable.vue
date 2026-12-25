<script setup lang="ts">
// 要求 / 交付物 / 验收：标题行、一条页签或切换、一份清单。宽屏只有清单滚动，窄屏跟着整页滚。没有内容时是一句话加一个动作。
import { computed, ref } from 'vue'
import { KButton, KSelect, KTable, KTabs, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import DeliveryBlank from './DeliveryBlank.vue'
import DeliveryHead from './DeliveryHead.vue'
import DeliveryItems from './DeliveryItems.vue'
import DeliveryTally from './DeliveryTally.vue'
import back from './icons/back.svg'
import folderIcon from './icons/folder.svg'
import { homeOf, pageName } from './home'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { useList } from './scroll'
import { actLabel } from './steps'
import type { DeliveryAct, DeliveryFile, DeliveryFix, DeliveryOpen, DeliveryPlace, DeliveryRound, DeliveryVersion, OutputKind, Page } from './types'
import { blind, covers, current, doing, ended, lost, madeText, met, moveOf, pullTone, releasedText, reqTone, roundName, roundTone, staleAt, statusOf, total, type RequirementStatus } from './work'

const props = defineProps<{ version: DeliveryVersion; place: DeliveryPlace; page: Exclude<Page, 'sessions'>; busy?: boolean }>()
const emit = defineEmits<{ back: []; swap: [p: Partial<DeliveryPlace>]; pick: [id: string]; go: [p: Page]; act: [a: DeliveryAct]; open: [x: DeliveryOpen] }>()
const root = ref<HTMLElement>()
const v = computed(() => props.version)
const KINDS: OutputKind[] = ['pulls', 'packages', 'files']
const kind = computed<OutputKind>(() => props.place.kind ?? (v.value.candidate && v.value.packages.length && !v.value.noRepo ? 'packages' : 'pulls'))
const view = computed(() => (props.page === 'output' ? kind.value : props.page === 'reqs' ? (props.place.tab === 'fixes' ? 'fixes' : 'reqs') : props.place.tab === 'history' ? 'history' : 'items'))
const status = computed(() => props.place.status ?? '')
const folder = computed(() => props.place.folder ?? '')
const source = computed(() => (props.page === 'reqs' ? 'robin' : props.page === 'output' ? (view.value === 'files' ? 'kite' : 'github') : 'flicker'))
const gone = computed(() => lost(v.value, source.value))
const move = computed(() => moveOf(v.value))

/** 这一页的内容还在路上，而且还没有旧的可看 */
const waiting = computed(() => !!v.value.loading || (!!v.value.arriving && !size.value && !gone.value))
const n = (list: number, late = false) => (gone.value || v.value.loading || (late && !list) ? '–' : list)
const tabs = computed(() => (props.page === 'reqs'
  ? [{ key: '', label: t('delivery.tab.reqs'), count: n(total(v.value)) }, { key: 'fixes', label: t('delivery.tab.fixes'), count: n(v.value.fixes.length, view.value !== 'fixes' || waiting.value) }]
  : [{ key: '', label: t('delivery.tab.items'), count: n(current(v.value).length) }, { key: 'history', label: t('delivery.tab.history'), count: n(v.value.history.length, view.value !== 'history' || waiting.value) }]))
const line = computed(() => {
  const x = v.value
  if (x.loading || gone.value) return ''
  if (props.page === 'reqs') return total(x) ? t('delivery.reqs.metOf', { a: met(x), b: total(x) }) : ''
  return ended(x) ? releasedText(x) : x.candidate ? t('delivery.head.candidate', { c: x.candidate, at: lt(x.candidateAt) }).replace(/ · $/, '') : ''
})
const REQ: RequirementStatus[] = ['waiting', 'working', 'paused', 'unmatched', 'none', 'met', 'handed']
const FIX: DeliveryFix['status'][] = ['unrecorded', 'recorded', 'fixed']
const options = computed(() => [{ value: '', label: t('delivery.filter.all') }, ...(view.value === 'fixes' ? FIX.map((s) => ({ value: s, label: t(`delivery.fix.${s}`) })) : REQ.map((s) => ({ value: s, label: t(`delivery.req.${s}`) })))])

// 行的形状随这一页看什么而变
type Row = any
type Result = NonNullable<DeliveryRound['result']>
const folders = computed(() => {
  const m = new Map<string, DeliveryFile[]>()
  for (const f of v.value.files) m.set(lt(f.folder), [...(m.get(lt(f.folder)) ?? []), f])
  return m
})
/** 不加筛选时有没有内容 */
const size = computed(() => ({ reqs: v.value.requirements, fixes: v.value.fixes, items: v.value.items, history: v.value.history, pulls: v.value.noRepo ? [] : v.value.pulls, packages: v.value.noRepo || !(v.value.candidate || v.value.releasedAt) ? [] : v.value.packages, files: v.value.files.length ? v.value.files : v.value.folders ?? [] })[view.value].length)
const all = computed<Row[]>(() => {
  const x = v.value
  if (gone.value || waiting.value || !size.value) return []
  switch (view.value) {
    case 'reqs': return [...x.requirements.filter((r) => !r.handoff), ...x.requirements.filter((r) => r.handoff)].map((r) => {
      const who = doing(x, r.id)
      const s = statusOf(x, r)
      const none = s === 'unmatched' ? t('delivery.req.unmatched') : s === 'none' ? t('delivery.detail.noWho') : ''
      return { id: r.id, title: lt(r.text), who: who.length ? lt(who[0].title) + (who.length > 1 ? ` +${who.length - 1}` : '') : r.handoff ? t('delivery.detail.handoff', { name: lt(r.handoff) }) : none, dim: !who.length, made: madeText(x, r.id), status: s }
    }).filter((r) => !status.value || r.status === status.value)
    case 'fixes': return x.fixes.map((f) => ({ ...f, title: lt(f.title) })).filter((f) => !status.value || f.status === status.value)
    case 'history': return x.history.map((h) => ({ ...h, title: roundName(h) }))
    case 'pulls': return x.pulls.map((p) => ({ ...p, title: lt(p.title), covers: lt(x.requirements.find((r) => covers(x, p.covers.slice(0, 1), r.id))?.text) }))
    case 'packages': return x.packages.map((p) => ({ ...p, title: p.name }))
    case 'files':
      // 一层一层取的：文件夹和文件都是这一层的
      if (x.folders) return [...(folder.value ? [{ id: '..', up: true, title: t('delivery.files.up') }] : []), ...x.folders.map((f) => ({ id: f.path, dir: f.path, title: f.name, size: t('delivery.files.n', { n: f.count }) })), ...x.files.map((f) => ({ ...f, title: f.name, file: f }))]
      if (!folder.value) return [...folders.value].map(([name, f]) => ({ id: name, dir: name, title: name, size: t('delivery.files.n', { n: f.length }), at: f[0].at }))
      return [{ id: '..', up: true, title: t('delivery.files.up') }, ...(folders.value.get(folder.value) ?? []).map((f) => ({ ...f, title: f.name, file: f }))]
    default: return []
  }
})
const list = computed(() => [props.page, view.value, folder.value, status.value].join('/'))
const { shown, grow } = useList(root, () => (view.value === 'items' ? 'items-outer' : list.value), () => all.value.length, 50)
const rows = computed(() => all.value.slice(0, shown.value))
const items = computed(() => v.value.items.filter((i) => !status.value || (i.status === status.value && !i.earlier)))

const columns = computed<KTableColumn[]>(() => {
  const c = (key: string, label: Parameters<typeof t>[0], width?: string): KTableColumn => ({ key, label: t(label), width })
  switch (view.value) {
    case 'reqs': return [c('title', 'delivery.col.req'), c('who', 'delivery.col.who', '20%'), c('made', 'delivery.col.made', '146px'), c('req', 'delivery.col.status', '160px')]
    case 'history': return [c('title', 'delivery.col.version'), c('at', 'delivery.col.time', '180px'), c('passed', 'delivery.col.passed', '120px'), c('result', 'delivery.col.result', '150px')]
    case 'fixes': return [c('title', 'delivery.col.fix'), c('done', 'delivery.col.done', '46%'), c('fix', 'delivery.col.status', '150px')]
    case 'pulls': return [c('title', 'delivery.out.pulls'), c('covers', 'delivery.col.for', '32%'), c('at', 'delivery.col.updated', '146px'), c('pull', 'delivery.col.status', '120px')]
    case 'packages': return [c('title', 'delivery.col.name'), c('size', 'delivery.col.size', '150px')]
    default: return [c('title', 'delivery.col.name'), c('size', 'delivery.col.size', '146px'), c('at', 'delivery.col.updated', '150px')]
  }
})
/** 没有内容时的那句话和按钮 */
const blank = computed<{ text: string; label?: string; run?: () => void } | undefined>(() => {
  const x = v.value
  const step = x.nowhere ? {} : { label: t(actLabel(move.value.act)), run: () => emit('act', move.value.act) }
  const see = { label: t('delivery.home.progress'), run: () => emit('go', 'sessions') }
  if (view.value === 'files' && x.denied?.files) return { text: t('delivery.denied.files'), label: t('delivery.act.allow'), run: () => emit('open', { kind: 'permissions' }) }
  if (gone.value) return { text: t('delivery.cant', { source: t(`delivery.source.${source.value}`) }).replace('到GitHub', '到 GitHub'), label: t('delivery.act.retry'), run: () => emit('act', 'retry') }
  if (!size.value) {
    if (view.value === 'reqs') return { text: move.value.phase === 0 && move.value.act !== 'openSession' ? move.value.text : t(move.value.phase === 0 ? 'delivery.stage.writing' : 'delivery.stage.noReqs'), ...step }
    if (view.value === 'fixes') return { text: t('delivery.none.fixes'), label: t('delivery.tab.items'), run: () => emit('go', 'accept') }
    if (props.page === 'accept') return { text: x.noRecord ? t('delivery.noRecord') : view.value === 'history' ? t('delivery.none.history') : move.value.phase === 2 ? move.value.text : t('delivery.detail.noPlan'), ...(move.value.phase === 2 ? step : see) }
    if (view.value !== 'files' && x.noRepo) return { text: t('delivery.none.github'), ...(x.noRepo === 'absent' ? {} : { label: t('delivery.act.connectRepo'), run: () => emit('act', 'connectRepo') }) }
    return { text: view.value === 'packages' && !x.candidate ? t('delivery.head.noCandidate') : t(`delivery.none.${view.value as OutputKind}`), ...see }
  }
  if (view.value === 'items' ? !items.value.length : !all.value.length) return { text: t('delivery.none.match'), label: t('delivery.filter.all'), run: () => emit('swap', { status: undefined }) }
  return undefined
})
/** 两个页签都没有内容时，不画页签和筛选。 */
const bare = computed(() => gone.value || (!v.value.loading && (props.page === 'reqs' ? !v.value.requirements.length && !v.value.fixes.length : props.page === 'accept' && !v.value.items.length && !v.value.history.length)))
/** 验收页右上角：这一步要做的事 */
const lead = computed(() => props.page === 'accept' && move.value.phase === 2 && !v.value.nowhere && !v.value.superseded && !v.value.loading && !!size.value && move.value.act !== 'retry')
const top = computed(() => (lead.value ? homeOf(v.value).todos[0] : undefined))

function click(row: Row) {
  switch (view.value) {
    case 'reqs': case 'history': return emit('pick', row.id)
    case 'pulls': return emit('open', { kind: 'pull', id: row.id })
    case 'packages': return emit('open', { kind: 'package', id: row.id })
    case 'files': if (row.up) emit('swap', { folder: v.value.folders ? folder.value.match(/^(\d+\/.+)\/[^/]+$/)?.[1] : undefined }); else if (row.dir) emit('swap', { folder: row.dir }); else emit('open', { kind: 'file', file: row.file })
  }
}
/** 窄屏第二行：其余几列压成一句。 */
function sub(row: Row): string {
  const parts: Record<string, unknown[]> = { reqs: [row.who, row.made], pulls: [lt(row.at), row.covers], fixes: [lt(row.done)], packages: [row.size], files: [row.size, lt(row.at)], history: [lt(row.at), `${row.passed ?? '—'}/${row.total}`] }
  return (parts[view.value] ?? []).filter(Boolean).join(' · ')
}
</script>

<template>
  <section ref="root" class="delivery-page" :data-view="view" data-testid="delivery-table">
    <DeliveryHead :page="page" :title="pageName(page)" :line="line || undefined" :stale="view === 'files' && blind(v) ? '' : staleAt(v, source)" @back="emit('back')">
      <template v-if="lead" #default><KButton v-if="top?.second" :disabled="busy" @click="emit('act', top.second)">{{ t(`delivery.act.${top.second}`) }}</KButton><KButton variant="primary" :disabled="busy" data-testid="accept-act" @click="emit('act', move.act)">{{ t(actLabel(move.act)) }}</KButton></template>
    </DeliveryHead>
    <div v-if="page === 'output'" class="lt-bar">
      <span class="lt-seg" role="group" :aria-label="t('delivery.tab.output')" data-testid="delivery-kinds">
        <button v-for="k in KINDS" :key="k" type="button" :aria-pressed="k === kind" :data-key="k" @click="emit('swap', { kind: k, folder: undefined })">{{ t(`delivery.out.${k}`) }}</button>
      </span>
    </div>
    <KTabs v-else-if="!bare" class="lt-bar" :tabs="tabs" :model-value="place.tab ?? ''" @update:model-value="emit('swap', { tab: ($event || undefined) as 'fixes', status: undefined })">
      <template v-if="page === 'reqs'" #extra><KSelect :model-value="status" :options="options" :label="t('delivery.col.status')" :disabled="!size || v.loading" data-testid="delivery-filter" @update:model-value="emit('swap', { status: $event || undefined })" /></template>
    </KTabs>
    <DeliveryTally v-if="view === 'items' && size && !gone && !waiting" :items="v.items" :status="status" @update:status="emit('swap', { status: $event || undefined })" />

    <div v-if="waiting" class="delivery-bones" aria-busy="true"><i v-for="x in 8" :key="x" class="delivery-bone"></i></div>
    <DeliveryBlank v-else-if="blank" :page="page" :text="blank.text"><KButton v-if="blank.run" :disabled="busy" variant="primary" data-testid="blank-act" @click="blank.run()">{{ blank.label }}</KButton></DeliveryBlank>
    <DeliveryItems v-else-if="view === 'items'" :key="status" :items="items" :list="list" @open="emit('open', $event)" />
    <KTable v-else :key="list" class="delivery-table" :data-view="view" :columns="columns" :rows="rows" :clickable="view !== 'fixes'" :has-more="shown < all.length" @more="grow" @row-click="click">
      <template #cell-title="{ row }: { row: Row }">
        <span class="delivery-open">
          <span class="delivery-line"><i v-if="row.dir || row.up" class="k-ico" :style="iconSrc(row.up ? back : folderIcon)" aria-hidden="true"></i><b :title="row.title">{{ row.title }}</b><KTag v-if="row.redline" small tone="bad">{{ t('delivery.redline') }}</KTag></span>
          <small class="delivery-sub">{{ row.up ? '' : sub(row) }}</small>
        </span>
      </template>
      <template #cell-who="{ row }: { row: Row }"><span class="delivery-cut" :class="{ 'k-dim': row.dim }" :title="row.who">{{ row.who || '—' }}</span></template>
      <template #cell-made="{ row }: { row: Row }"><span :class="{ 'k-dim': !row.made }">{{ row.made || '—' }}</span></template>
      <template #cell-req="{ row }: { row: Row }"><span v-if="row.status === 'unknown'" class="k-dim">—</span><KTag v-else small :tone="reqTone[row.status as RequirementStatus]">{{ t(`delivery.req.${row.status as 'met'}`) }}</KTag></template>
      <template #cell-covers="{ row }: { row: Row }"><span class="delivery-cut k-dim" :title="row.covers">{{ row.covers || '—' }}</span></template>
      <template #cell-pull="{ row }: { row: Row }"><KTag small :tone="pullTone[row.state as 'open']">{{ t(`delivery.pull.${row.state as 'open'}`) }}</KTag></template>
      <template #cell-size="{ row }: { row: Row }"><span class="k-dim">{{ row.size }}</span></template>
      <template #cell-done="{ row }: { row: Row }"><span class="delivery-two k-dim" :title="lt(row.done)">{{ lt(row.done) }}</span></template>
      <template #cell-fix="{ row }: { row: Row }"><KTag small :tone="row.status === 'unrecorded' ? 'warn' : row.status === 'fixed' ? 'ok' : 'info'">{{ t(`delivery.fix.${row.status as DeliveryFix['status']}`) }}</KTag></template>
      <template #cell-at="{ row }: { row: Row }"><span class="delivery-cut k-dim">{{ lt(row.at) }}</span></template>
      <template #cell-passed="{ row }: { row: Row }"><span>{{ row.passed ?? '—' }}/{{ row.total }}</span></template>
      <template #cell-result="{ row }: { row: Row }"><span v-if="!row.result" class="k-dim">—</span><KTag v-else small :tone="roundTone[row.result as Result]">{{ t(`delivery.result.${row.result as Result}`) }}</KTag></template>
    </KTable>
  </section>
</template>

<style scoped>
.lt-bar { flex: none; display: flex; align-items: center; min-height: 40px; padding: 0 16px; }
.lt-bar.k-tabs { padding-left: 6px; }
.lt-bar :deep(.k-tab) { white-space: nowrap; }
.lt-bar :deep(.k-tab small) { display: inline-block; min-width: 2.2ch; margin-left: 4px; text-align: left; font-variant-numeric: tabular-nums; }
.lt-bar :deep(.k-select select) { width: 148px; }
.lt-bar :deep(.k-select select:disabled) { opacity: .5; cursor: not-allowed; }
.lt-seg { display: inline-flex; padding: 2px; border-radius: 9px; background: var(--k-surface-2); }
.lt-seg button { min-height: 28px; padding: 0 14px; border: 0; border-radius: 7px; background: none; color: var(--k-text-2); font-size: 13px; white-space: nowrap; cursor: pointer; }
.lt-seg [aria-pressed='true'] { background: var(--k-surface); color: var(--k-text); font-weight: 600; box-shadow: var(--k-shadow-sm); }
@media (max-width: 680px) {
  .lt-bar { position: sticky; top: 0; z-index: 3; padding: 0 12px; border-bottom: var(--k-bw) solid var(--k-line); background: var(--k-surface); }
  .lt-bar.k-tabs { padding-left: 4px; }
  .lt-bar :deep(.k-tab) { padding-inline: 8px; font-size: 13.5px; }
  .lt-bar :deep(.k-select select) { width: 128px; }
  .lt-seg { width: 100%; }
  .lt-seg button { flex: 1 1 auto; min-height: 32px; padding: 0 6px; }
}
</style>
