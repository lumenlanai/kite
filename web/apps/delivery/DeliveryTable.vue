<script setup lang="ts">
// 要求 / 交付物 / 验收 / 历史 / 修复：宽屏只在表格体内滚动，窄屏跟着整页滚；一次渲染 50 行，到底再加。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { KButton, KSelect, KTable, KTabs, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import back from './icons/back.svg'
import folderIcon from './icons/folder.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { narrow } from './narrow'
import type { DeliveryFile, DeliveryFix, DeliveryOpen, DeliveryRound, DeliveryVersion, ItemStatus } from './types'
import { doing, itemTone, lost, madeText, pullTone, reqTone, roundTone, staleAt, statusOf, type RequirementStatus } from './work'

export type Tab = 'reqs' | 'output' | 'items' | 'history' | 'fixes'
export type Kind = 'pulls' | 'packages' | 'files'
const props = defineProps<{ version: DeliveryVersion; /** 这一处只看哪几页 */ only: Tab[] }>()
const emit = defineEmits<{ requirement: [id: string]; round: [r: DeliveryRound]; open: [x: DeliveryOpen]; retry: [] }>()
const tab = defineModel<Tab>('tab', { required: true })
const kind = defineModel<Kind>('kind', { required: true })
const status = defineModel<string>('status', { required: true })
const PAGE = 50
const shown = ref(PAGE)
const folder = ref('')

const v = computed(() => props.version)
const n = (s: 'robin' | 'flicker', list: unknown[]) => (lost(v.value, s) ? '–' : list.length)
const tabs = computed(() => [
  { key: 'reqs', label: t('delivery.tab.reqs'), count: n('robin', v.value.requirements) },
  { key: 'output', label: t('delivery.tab.output') },
  { key: 'items', label: t('delivery.tab.items'), count: n('flicker', v.value.items) },
  { key: 'history', label: t('delivery.tab.history'), count: n('flicker', v.value.history) },
  { key: 'fixes', label: t('delivery.tab.fixes'), count: n('robin', v.value.fixes) },
].filter((x) => props.only.includes(x.key as Tab)))
const REQ: RequirementStatus[] = ['waiting', 'working', 'paused', 'unmatched', 'none', 'met', 'handed']
const ITEM: ItemStatus[] = ['failed', 'unknown', 'missing', 'submitted', 'passed', 'todo']
const options = computed(() => [
  { value: '', label: t('delivery.filter.all') },
  ...(tab.value === 'items' ? ITEM.map((s) => ({ value: s, label: t(`delivery.item.${s}`) })) : REQ.map((s) => ({ value: s, label: t(`delivery.req.${s}`) }))),
])
const KINDS: Kind[] = ['pulls', 'packages', 'files']
const source = computed(() => (tab.value === 'reqs' || tab.value === 'fixes' ? 'robin' : tab.value === 'output' ? (kind.value === 'files' ? 'kite' : 'github') : 'flicker'))
const gone = computed(() => lost(v.value, source.value))
const reqText = (id?: string) => lt(v.value.requirements.find((r) => r.id === id)?.text)
const folders = computed(() => {
  const m = new Map<string, DeliveryFile[]>()
  for (const f of v.value.files) m.set(lt(f.folder), [...(m.get(lt(f.folder)) ?? []), f])
  return m
})
const all = computed<Record<string, unknown>[]>(() => {
  const x = v.value
  if (gone.value || x.loading) return []
  if (tab.value === 'reqs') {
    return x.requirements.map((r) => {
      const who = lost(x, 'kite') ? [] : doing(x, r.id)
      const s = statusOf(x, r)
      const none = s === 'unknown' ? '' : who.length || r.met || r.handoff ? '' : t(s === 'unmatched' ? 'delivery.req.unmatched' : 'delivery.detail.noWho')
      return { id: r.id, title: lt(r.text), who: who.length ? lt(who[0].title) + (who.length > 1 ? ` +${who.length - 1}` : '') : none, dim: !who.length, made: madeText(x, r.id), status: s }
    }).filter((r) => !status.value || r.status === status.value)
  }
  if (tab.value === 'items') return x.items.filter((i) => !status.value || i.status === status.value).map((i) => ({ ...i, title: lt(i.title) }))
  if (tab.value === 'history') return x.history as unknown as Record<string, unknown>[]
  if (tab.value === 'fixes') return x.fixes.map((f) => ({ ...f, title: lt(f.title) }))
  if (kind.value === 'files') {
    if (!folder.value) return [...folders.value].map(([name, f]) => ({ id: name, dir: name, title: name, size: t('delivery.files.n', { n: f.length }), at: f[0].at }))
    return [{ id: '..', up: true, title: t('delivery.files.up') }, ...(folders.value.get(folder.value) ?? []).map((f) => ({ ...f, title: f.name, file: f }))]
  }
  if (x.noRepo) return []
  if (kind.value === 'pulls') return x.pulls.map((p) => ({ ...p, title: lt(p.title), covers: reqText(p.covers[0]) }))
  return x.candidate ? x.packages.map((p) => ({ ...p, title: p.name })) : []
})
const rows = computed(() => all.value.slice(0, shown.value))
const more = computed(() => shown.value < all.value.length)
const grow = () => { if (more.value) shown.value += PAGE }
watch([tab, kind, status, folder], () => { shown.value = PAGE })
watch(kind, () => { folder.value = '' })
const pick = (next: string) => { tab.value = next as Tab; status.value = '' }
/** 窄屏整页滚动，快到底时接着加。 */
function onPage() {
  if (narrow.value && innerHeight + scrollY > document.documentElement.scrollHeight - 200) grow()
}
onMounted(() => addEventListener('scroll', onPage, { passive: true }))
onBeforeUnmount(() => removeEventListener('scroll', onPage))

const view = computed(() => (tab.value === 'output' ? kind.value : tab.value))
const columns = computed<KTableColumn[]>(() => {
  const c = (key: string, label: Parameters<typeof t>[0], width?: string, align?: 'right'): KTableColumn => ({ key, label: t(label), width, align })
  switch (view.value) {
    case 'reqs': return [c('title', 'delivery.col.req'), c('who', 'delivery.col.who', '20%'), c('made', 'delivery.col.made', '146px'), c('req', 'delivery.col.status', '150px')]
    case 'items': return [c('title', 'delivery.col.item'), c('materials', 'delivery.col.materials', '200px'), c('item', 'delivery.col.status', '150px')]
    case 'history': return [c('at', 'delivery.col.time'), c('version', 'delivery.col.version'), c('candidate', 'delivery.col.candidate'), c('passed', 'delivery.col.passed'), c('result', 'delivery.col.result', '150px')]
    case 'fixes': return [c('title', 'delivery.col.fix'), c('done', 'delivery.col.done'), c('fix', 'delivery.col.status', '150px')]
    case 'pulls': return [c('title', 'delivery.out.pulls'), c('covers', 'delivery.col.for', '32%'), c('at', 'delivery.col.updated', '146px'), c('pull', 'delivery.col.status', '150px')]
    case 'packages': return [c('title', 'delivery.col.name'), c('size', 'delivery.col.size', '150px')]
    default: return [c('title', 'delivery.col.name'), c('size', 'delivery.col.size', '146px'), c('at', 'delivery.col.updated', '150px')]
  }
})
const none = computed(() => {
  if (v.value.loading) return ''
  if (gone.value) return t('delivery.cant', { source: t(`delivery.source.${source.value}`) })
  if (status.value) return t('delivery.none.match')
  if (view.value === 'pulls' && v.value.noRepo) return t('delivery.none.github')
  if (view.value === 'packages') return t(v.value.noRepo ? 'delivery.none.github' : v.value.candidate ? 'delivery.none.packages' : 'delivery.head.noCandidate')
  return t(`delivery.none.${view.value}`)
})
// 行的形状随页签变，由上面的 all 决定
type Row = any
function click(row: Row) {
  switch (view.value) {
    case 'reqs': return emit('requirement', row.id)
    case 'items': return emit('open', { kind: 'item', id: row.id })
    case 'history': return emit('round', row)
    case 'pulls': return emit('open', { kind: 'pull', id: row.id })
    case 'packages': return emit('open', { kind: 'package', id: row.id })
    case 'files': if (row.up) folder.value = ''; else if (row.dir) folder.value = row.dir; else emit('open', { kind: 'file', file: row.file })
  }
}
/** 窄屏第二行：其余几列压成一句。 */
function sub(row: Row): string {
  const parts: Record<string, unknown[]> = {
    reqs: [row.who, row.made], items: [row.materials ? t('delivery.materials', { n: row.materials }) : ''], pulls: [lt(row.at), row.covers], fixes: [lt(row.done)], packages: [row.size], files: [row.size, lt(row.at)],
  }
  return (parts[view.value] ?? []).filter(Boolean).join(' · ')
}
</script>

<template>
  <section class="lt" :data-view="view" data-testid="delivery-table">
    <KTabs :tabs="tabs" :model-value="tab" @update:model-value="pick">
      <template #extra>
        <span v-if="staleAt(v, source)" class="lt-stale">{{ t('delivery.asOf', { time: staleAt(v, source) }) }}</span>
        <span v-if="tab === 'output'" class="lt-seg" role="group" data-testid="delivery-kinds">
          <button v-for="k in KINDS" :key="k" type="button" :class="{ 'is-on': k === kind }" :aria-pressed="k === kind" :data-key="k" @click="kind = k">{{ t(`delivery.out.${k}`) }}</button>
        </span>
        <KSelect v-else v-model="status" :options="options" :label="t('delivery.col.status')" :disabled="(tab !== 'reqs' && tab !== 'items') || gone" data-testid="delivery-filter" />
      </template>
    </KTabs>
    <KTable :key="`${view}/${folder}/${status}`" :columns="columns" :rows="rows" :clickable="view !== 'fixes'" :has-more="more && !narrow" @more="grow" @row-click="click">
      <template #cell-title="{ row }">
        <span class="lt-title">
          <i v-if="row.dir || row.up" class="k-ico" :style="iconSrc(row.up ? back : folderIcon)" aria-hidden="true"></i>
          <span class="lt-cut" :title="row.title">{{ row.title }}</span><KTag v-if="row.redline" small tone="bad">{{ t('delivery.redline') }}</KTag>
        </span>
        <small class="lt-sub">{{ sub(row) }}</small>
      </template>
      <template #cell-who="{ row }"><span class="lt-cut" :class="{ 'k-dim': row.dim }" :title="row.who">{{ row.who || '—' }}</span></template>
      <template #cell-made="{ row }"><span :class="{ 'k-dim': !row.made }">{{ row.made || '—' }}</span></template>
      <template #cell-req="{ row }"><KTag small :tone="reqTone[row.status as RequirementStatus]">{{ t(`delivery.req.${row.status as RequirementStatus}`) }}</KTag></template>
      <template #cell-materials="{ row }"><span :class="{ 'k-dim': !row.materials }">{{ row.materials ? t('delivery.materials', { n: row.materials }) : '—' }}</span></template>
      <template #cell-item="{ row }"><KTag small :tone="itemTone[row.status as ItemStatus]">{{ t(`delivery.item.${row.status as ItemStatus}`) }}</KTag></template>
      <template #cell-covers="{ row }"><span class="lt-cut k-dim" :title="row.covers">{{ row.covers || '—' }}</span></template>
      <template #cell-pull="{ row }"><KTag small :tone="pullTone[row.state as 'open']">{{ t(`delivery.pull.${row.state as 'open'}`) }}</KTag></template>
      <template #cell-size="{ row }"><span class="lt-num k-dim">{{ row.size }}</span></template>
      <template #cell-done="{ row }"><span class="lt-cut k-dim" :title="lt(row.done)">{{ lt(row.done) }}</span></template>
      <template #cell-fix="{ row }"><KTag small :tone="row.status === 'unrecorded' ? 'warn' : row.status === 'fixed' ? 'ok' : 'info'">{{ t(`delivery.fix.${row.status as DeliveryFix['status']}`) }}</KTag></template>
      <template #cell-at="{ row }"><span class="lt-cut k-dim">{{ lt(row.at) }}</span></template>
      <template #cell-passed="{ row }"><span class="lt-num">{{ row.passed }}/{{ row.total }}</span></template>
      <template #cell-result="{ row }"><KTag small :tone="roundTone[row.result as DeliveryRound['result']]">{{ t(`delivery.result.${row.result as DeliveryRound['result']}`) }}</KTag></template>
      <template #empty>
        <div v-if="v.loading" class="lt-wait" aria-busy="true"><i v-for="x in 5" :key="x"></i></div>
        <template v-else><span data-testid="delivery-none">{{ none }}</span><KButton v-if="gone" size="sm" @click="emit('retry')">{{ t('delivery.act.retry') }}</KButton></template>
      </template>
    </KTable>
  </section>
</template>

<style scoped>
.lt { flex: 1 1 0; display: flex; flex-direction: column; min-height: 0; padding: 0 16px 10px; }
.lt :deep(.k-tabs) { flex: none; height: 40px; border-bottom: 0; }
.lt :deep(.k-tab) { white-space: nowrap; font-size: 13.5px; }
.lt :deep(.k-tab small) { display: inline-block; min-width: 2.2ch; margin-left: 4px; text-align: left; font-variant-numeric: tabular-nums; }
.lt :deep(.k-select select:disabled) { opacity: .5; cursor: not-allowed; }
.lt :deep(.k-select select) { width: 148px; }
.lt :deep(.k-table) { border-width: 1px 0 0; border-radius: 0; background: none; }
.lt :deep(table) { table-layout: fixed; }
.lt :deep(th) { height: 34px; }
.lt :deep(td) { height: 40px; border-bottom-color: var(--k-line-2); }
.lt :deep(.k-table-empty) { flex: 1 1 auto; align-content: center; }
.lt-seg { display: inline-flex; padding: 2px; border-radius: 9px; background: var(--k-surface-2); }
.lt-seg button { min-height: 26px; padding: 0 12px; border: 0; border-radius: 7px; background: none; color: var(--k-text-2); font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.lt-seg .is-on { background: var(--k-surface); color: var(--k-text); font-weight: 600; box-shadow: var(--k-shadow-sm); }
.lt-stale { color: var(--k-warn); font-size: 12px; white-space: nowrap; }
.lt-title { display: flex; align-items: center; gap: 8px; min-width: 0; }
.lt-title .k-ico { color: var(--k-text-3); }
.lt-cut { display: block; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.lt-num { font-variant-numeric: tabular-nums; }
.lt-sub { display: none; }
.lt-wait { display: grid; gap: 14px; width: 100%; }
.lt-wait i { height: 22px; border-radius: 6px; background: var(--k-surface-2); }
@media (max-width: 680px) {
  .lt { flex: none; padding: 0 0 12px; }
  .lt :deep(.k-tabs) { position: sticky; top: 0; z-index: 3; flex-wrap: wrap; gap: 0; height: 80px; padding: 0 12px; border-bottom: var(--k-bw) solid var(--k-line); background: var(--k-surface); }
  .lt :deep(.k-tab) { flex: 1 1 auto; min-height: 38px; margin: 0; padding: 6px 4px; font-size: 13px; }
  .lt :deep(.k-tab small) { display: none; }
  .lt :deep(.k-tabs-extra) { justify-content: flex-end; width: 100%; height: 40px; margin: 0; }
  .lt :deep(.k-table) { flex: none; min-height: calc(100dvh - 120px); border: 0; overflow: visible; }
  .lt :deep(.k-table-scroll) { overflow: visible; }
  .lt :deep(thead) { display: none; }
  .lt :deep(.k-table-empty) { flex: none; padding-top: 60px; }
  .lt :deep(td) { height: 60px; padding-inline: 12px; }
  .lt :deep(td:not(:first-child):not(:last-child)) { display: none; }
  .lt :deep(td:last-child) { width: 118px; text-align: right; }
  .lt[data-view='packages'] :deep(td:last-child), .lt[data-view='files'] :deep(td:last-child) { display: none; }
  .lt[data-view='history'] :deep(td:nth-child(3)), .lt[data-view='history'] :deep(td:nth-child(2)) { display: table-cell; width: 72px; }
  .lt-sub { display: block; overflow: hidden; color: var(--k-text-3); font-size: 12px; line-height: 18px; text-overflow: ellipsis; white-space: nowrap; }
}
</style>
