<script setup lang="ts">
// 全部对话：谁、在做什么、在哪台电脑、现在怎样；点一行在首屏看它的输出。一页 20 个。
import { computed, ref, watch } from 'vue'
import { KButton, KDialog, KTag } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import type { DeliveryVersion } from './types'
import { ago, ordered, sessionTone, stateText } from './work'

const props = defineProps<{ open: boolean; version: DeliveryVersion }>()
const emit = defineEmits<{ close: []; pick: [id: string]; session: [id: string]; link: [] }>()
const PAGE = 20
const page = ref(0)
watch(() => props.open, () => { page.value = 0 })
const all = computed(() => ordered(props.version.sessions))
const pages = computed(() => Math.max(1, Math.ceil(all.value.length / PAGE)))
const on = (covers: string[]) => props.version.requirements.filter((r) => covers.includes(r.id)).map((r) => lt(r.text)).join(t('delivery.semi'))
</script>

<template>
  <KDialog class="delivery-wide" :open="open" :title="t('delivery.center.all')" :close-label="t('common.close')" @close="emit('close')">
    <ul class="delivery-rows" data-testid="delivery-sessions">
      <li v-for="s in all.slice(page * PAGE, (page + 1) * PAGE)" :key="s.id">
        <button type="button" class="delivery-pickrow" @click="emit('pick', s.id)"><b>{{ lt(s.title) }}</b><small>{{ on(s.covers) || t('delivery.req.unmatched') }}</small></button>
        <span class="ls-where">{{ s.agent }} · {{ lt(s.machine) }}</span>
        <span class="ls-state"><KTag small :tone="sessionTone[s.state]">{{ stateText(s) }}</KTag><small>{{ ago(s.minutes) }}</small></span>
        <KButton size="sm" @click="emit('session', s.id)">{{ t('delivery.act.openSession') }}</KButton>
      </li>
    </ul>
    <template #footer>
      <span v-if="pages > 1" class="delivery-pager"><button type="button" class="k-link" :disabled="!page" @click="page--">{{ t('delivery.page.prev') }}</button><span>{{ page + 1 }} / {{ pages }}</span><button type="button" class="k-link" :disabled="page + 1 >= pages" @click="page++">{{ t('delivery.page.next') }}</button></span>
      <KButton @click="emit('link')">{{ t('delivery.link') }}</KButton>
    </template>
  </KDialog>
</template>

<style scoped>
.ls-where { flex: none; width: 168px; overflow: hidden; color: var(--k-text-2); font-size: 12.5px; text-overflow: ellipsis; white-space: nowrap; }
.ls-state { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 6px; width: 178px; }
.ls-state small { color: var(--k-text-3); font-size: 12px; white-space: nowrap; font-variant-numeric: tabular-nums; }
@media (max-width: 680px) { .ls-where { display: none; } .ls-state { width: auto; } .ls-state small { display: none; } }
</style>
