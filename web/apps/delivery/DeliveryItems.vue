<script setup lang="ts">
// 验收条目：原文、是不是质量红线、几份材料、结果。旧方案留下的条目已经没有原文，合成最后一行。
import { computed, ref } from 'vue'
import { KTable, KTag, type KTableColumn } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import { useList } from './scroll'
import type { DeliveryItem, DeliveryOpen, ItemStatus } from './types'
import { itemTone } from './work'

const props = defineProps<{ items: DeliveryItem[]; /** 记滚动位置用的名字 */ list: string }>()
const emit = defineEmits<{ open: [x: DeliveryOpen] }>()
const root = ref<HTMLElement>()
const live = computed(() => props.items.filter((i) => !i.earlier))
const old = computed(() => props.items.filter((i) => i.earlier))
const { shown, grow } = useList(root, () => props.list, () => live.value.length, 20)
const SAID: ItemStatus[] = ['passed', 'failed', 'unknown', 'submitted', 'missing']
const oldText = computed(() => SAID.map((s) => [s, old.value.filter((i) => i.status === s).length] as const).filter(([, n]) => n).map(([s, n]) => `${t(`delivery.item.${s}`)} ${n}`).join(' · '))
const rows = computed(() => [...live.value.slice(0, shown.value).map((i) => ({ ...i, title: lt(i.title) })), ...(old.value.length && shown.value >= live.value.length ? [{ id: 'earlier', title: t('delivery.item.earlier'), old: true }] : [])])
const columns = computed<KTableColumn[]>(() => [{ key: 'title', label: t('delivery.col.item') }, { key: 'materials', label: t('delivery.col.materials'), width: '210px' }, { key: 'item', label: t('delivery.col.status'), width: '150px' }])
const mats = (n: number) => `${t('delivery.materials', { n })} · ${t('delivery.viewIn', { name: t('delivery.source.flicker') })}`
type Row = any
</script>
<template>
  <div ref="root" class="delivery-holder">
    <KTable class="delivery-table" :columns="columns" :rows="rows" clickable :has-more="shown < live.length" @more="grow" @row-click="(r) => emit('open', { kind: 'item', id: String(r.id) })">
      <template #cell-title="{ row }: { row: Row }">
        <button type="button" class="delivery-open" :data-earlier="row.old || undefined"><span class="delivery-line"><b :title="row.title">{{ row.title }}</b><KTag v-if="row.redline" small tone="bad">{{ t('delivery.redline') }}</KTag></span><small class="delivery-sub">{{ row.old ? oldText : row.materials ? mats(row.materials) : '' }}</small></button>
      </template>
      <template #cell-materials="{ row }: { row: Row }"><span class="k-dim">{{ row.old ? '' : row.materials ? mats(row.materials) : '—' }}</span></template>
      <template #cell-item="{ row }: { row: Row }"><span v-if="row.old" class="k-dim">{{ t('delivery.entry.items', { n: old.length }) }}</span><KTag v-else small :tone="itemTone[row.status as ItemStatus]">{{ t(`delivery.item.${row.status as ItemStatus}`) }}</KTag></template>
    </KTable>
  </div>
</template>
<style scoped>.delivery-open[data-earlier] .delivery-sub { display: block; }</style>
