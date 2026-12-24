<script setup lang="ts">
// 正在做：这一版的全部对话，等你的在前。点一行看它的输出。
import { computed, ref } from 'vue'
import { KButton, KTable, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import DeliveryBlank from './DeliveryBlank.vue'
import DeliveryHead from './DeliveryHead.vue'
import { lt, t } from './i18n'
import { useList } from './scroll'
import type { DeliveryAct, DeliveryOpen, DeliverySession, DeliveryVersion } from './types'
import { ago, count, covers, lastLine, lost, ordered, sessionTone, staleAt, stateText } from './work'

const props = defineProps<{ version: DeliveryVersion; busy?: boolean }>()
const emit = defineEmits<{ back: []; pick: [id: string]; act: [a: DeliveryAct]; open: [x: DeliveryOpen] }>()
const root = ref<HTMLElement>()
const gone = computed(() => lost(props.version, 'kite'))
const denied = computed(() => !!props.version.denied?.sessions)
const all = computed(() => (gone.value || denied.value || props.version.loading ? [] : ordered(props.version.sessions)))
const { shown, grow } = useList(root, () => 'sessions', () => all.value.length, 20)
const on = (s: DeliverySession) => props.version.requirements.filter((r) => covers(props.version, s.covers, r.id)).map((r) => lt(r.text)).join(t('delivery.semi'))
const said = (s: DeliverySession) => (s.state === 'unavailable' ? '' : lastLine(s) || t(s.lines ? 'delivery.out.none' : 'delivery.out.unreadable'))
const rows = computed(() => all.value.slice(0, shown.value).map((s) => ({ id: s.id, title: s.state === 'unavailable' ? t('delivery.session.unavailable') : lt(s.title), said: said(s), covers: on(s) || (s.role === 'dev' ? '—' : t(`delivery.phase.${s.role}`)), dim: !on(s), where: s.state === 'unavailable' ? '' : `${s.agent} · ${lt(s.machine)}`, s })))
const line = computed(() => {
  const [run, wait, halt] = (['running', 'waiting', 'stalled'] as const).map((x) => count(all.value, x))
  return all.value.length ? [run ? t('delivery.center.running', { n: run }) : t('delivery.center.idle'), wait ? t('delivery.center.waiting', { n: wait }) : '', halt ? t('delivery.stage.stopped', { n: halt }) : ''].filter(Boolean).join(' · ') : ''
})
const columns = computed<KTableColumn[]>(() => [{ key: 'title', label: t('delivery.center.pick') }, { key: 'covers', label: t('delivery.center.doing'), width: '30%' }, { key: 'where', label: t('delivery.col.where'), width: '178px' }, { key: 'state', label: t('delivery.col.status'), width: '196px' }])
// 行的形状由上面的 rows 决定
type Row = any
</script>

<template>
  <section ref="root" class="delivery-page" data-testid="delivery-sessions">
    <DeliveryHead page="sessions" :title="t('delivery.entry.sessions')" :line="line || undefined" :stale="staleAt(version, 'kite')" @back="emit('back')">
      <template v-if="all.length" #default><KButton :disabled="busy" data-testid="sessions-start" @click="emit('act', 'startDev')">{{ t('delivery.act.startDev') }}</KButton><KButton data-testid="sessions-link" @click="emit('open', { kind: 'link' })">{{ t('delivery.link') }}</KButton></template>
    </DeliveryHead>
    <div v-if="version.loading" class="delivery-bones" aria-busy="true"><i v-for="x in 7" :key="x" class="delivery-bone"></i></div>
    <DeliveryBlank v-else-if="denied" page="sessions" :text="t('delivery.denied.sessions')"><KButton variant="primary" data-testid="go-allow" @click="emit('open', { kind: 'permissions' })">{{ t('delivery.act.allow') }}</KButton></DeliveryBlank>
    <DeliveryBlank v-else-if="gone" page="sessions" :text="t('delivery.cant', { source: t('delivery.source.kite') })"><KButton @click="emit('act', 'retry')">{{ t('delivery.act.retry') }}</KButton></DeliveryBlank>
    <DeliveryBlank v-else-if="!all.length" page="sessions" :text="t('delivery.center.none')"><KButton variant="primary" :disabled="busy" @click="emit('act', 'startDev')">{{ t('delivery.act.startDev') }}</KButton><KButton data-testid="sessions-link" @click="emit('open', { kind: 'link' })">{{ t('delivery.link') }}</KButton></DeliveryBlank>
    <KTable v-else class="delivery-table is-tall" :columns="columns" :rows="rows" clickable :has-more="shown < all.length" @more="grow" @row-click="(r) => emit('pick', String(r.id))">
      <template #cell-title="{ row }: { row: Row }"><span class="delivery-open" data-testid="delivery-session" :data-state="row.s.state"><b :title="row.title">{{ row.title }}</b><small>{{ row.said }}</small></span></template>
      <template #cell-covers="{ row }: { row: Row }"><span class="delivery-two" :class="{ 'k-dim': row.dim }" :title="row.covers">{{ row.covers }}</span></template>
      <template #cell-where="{ row }: { row: Row }"><span class="delivery-cut k-dim" :title="row.where">{{ row.where }}</span></template>
      <template #cell-state="{ row }: { row: Row }"><span class="ls-state"><KTag small :tone="sessionTone[row.s.state as 'idle']">{{ stateText(row.s) }}</KTag><small v-if="row.s.state !== 'unavailable'">{{ ago(row.s.minutes) }}</small></span></template>
    </KTable>
  </section>
</template>

<style scoped>
.ls-state { display: flex; align-items: center; justify-content: space-between; gap: 6px; }
.ls-state small { color: var(--k-text-3); font-size: 12px; white-space: nowrap; font-variant-numeric: tabular-nums; }
@media (max-width: 680px) { .ls-state { flex-direction: column; align-items: flex-end; gap: 2px; } }
</style>
