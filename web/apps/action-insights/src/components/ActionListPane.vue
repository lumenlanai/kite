<script setup lang="ts">
import { computed, ref } from 'vue'
import { t } from '../i18n'
import { actionSubtitle, friendlyState } from '../format'
import type { ActionSummary } from '../types'

const props = defineProps<{
  actions: ActionSummary[]
  selectedId: string
  state: 'ended' | 'open'
  loading: boolean
  loadingMore: boolean
  hasMore: boolean
  failed: boolean
  denied: boolean
}>()
const emit = defineEmits<{
  select: [action: ActionSummary]
  state: [state: 'ended' | 'open']
  more: []
  retry: []
}>()

const query = ref('')
const filtered = computed(() => {
  const q = query.value.trim().toLowerCase()
  if (!q) return props.actions
  return props.actions.filter((a) => `${a.title} ${a.codename}`.toLowerCase().includes(q))
})
const scroller = ref<HTMLElement>()
function onScroll() {
  const el = scroller.value
  if (!el || props.loadingMore || !props.hasMore) return
  if (el.scrollTop + el.clientHeight >= el.scrollHeight - 48) emit('more')
}
</script>

<template>
  <aside class="ai-rail" data-testid="ai-list-pane">
    <header class="ai-rail-head">
      <h1>{{ t('actionInsights.title') }}</h1>
      <div class="ai-state-switch" role="tablist" :aria-label="t('actionInsights.title')">
        <button
          type="button" role="tab" class="ai-state-btn" :class="{ 'is-on': state === 'ended' }"
          :aria-selected="state === 'ended'" data-testid="ai-state-ended" @click="emit('state', 'ended')"
        >{{ t('actionInsights.state.ended') }}</button>
        <button
          type="button" role="tab" class="ai-state-btn" :class="{ 'is-on': state === 'open' }"
          :aria-selected="state === 'open'" data-testid="ai-state-open" @click="emit('state', 'open')"
        >{{ t('actionInsights.state.open') }}</button>
      </div>
      <input v-model="query" class="ai-search" type="search" :placeholder="t('actionInsights.search')" :aria-label="t('actionInsights.search')" data-testid="ai-search" />
    </header>
    <div ref="scroller" class="ai-list-scroll" data-testid="ai-action-list" @scroll.passive="onScroll">
      <div v-if="failed" class="ai-list-state">
        <span>{{ t('actionInsights.err.generic') }}</span>
        <button type="button" class="k-link" data-testid="ai-list-retry" @click="emit('retry')">{{ t('actionInsights.retry') }}</button>
      </div>
      <div v-else-if="loading && !actions.length" class="ai-list-state">{{ t('actionInsights.loading') }}</div>
      <div v-else-if="!filtered.length && !denied" class="ai-list-state" data-testid="ai-list-empty">{{ query.trim() ? t('actionInsights.list.noMatch') : t('actionInsights.list.empty') }}</div>
      <button
        v-for="action in filtered" :key="action.actionId" type="button" class="ai-action"
        :class="{ 'is-on': action.actionId === selectedId }" :data-action-state="action.state"
        data-testid="ai-action" @click="emit('select', action)"
      >
        <span class="ai-action-title">{{ action.title || action.codename }}</span>
        <span class="ai-action-meta">{{ actionSubtitle(action) }}</span>
        <span class="ai-action-state">{{ friendlyState(action.state) }}</span>
      </button>
      <button v-if="hasMore" type="button" class="k-link ai-more" :disabled="loadingMore" data-testid="ai-load-more" @click="emit('more')">
        {{ loadingMore ? t('actionInsights.loading') : t('actionInsights.list.more') }}
      </button>
    </div>
  </aside>
</template>

<style scoped>
.ai-rail { display: flex; flex-direction: column; min-width: 0; min-height: 0; overflow: hidden; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-surface); }
.ai-rail-head { flex: none; display: flex; flex-direction: column; gap: 10px; padding: 14px 12px 10px; border-bottom: var(--k-bw) solid var(--k-line-2); }
.ai-rail-head h1 { margin: 0; font-size: 15px; font-weight: 600; }
.ai-state-switch { display: inline-flex; gap: 4px; padding: 3px; border-radius: 8px; background: var(--k-surface-2); }
.ai-state-btn { flex: 1 1 0; min-height: 28px; padding: 2px 8px; border: 0; border-radius: 6px; background: transparent; color: var(--k-text-2); font-size: 12.5px; cursor: pointer; }
.ai-state-btn.is-on { background: var(--k-surface); color: var(--k-text); font-weight: 600; box-shadow: var(--k-shadow-sm); }
.ai-search { box-sizing: border-box; width: 100%; min-height: 30px; padding: 4px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-bg); color: var(--k-text); font: inherit; font-size: 13px; }
.ai-list-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 8px; }
.ai-list-state { display: flex; flex-direction: column; align-items: center; gap: 8px; padding: 24px 8px; color: var(--k-text-3); font-size: 13px; text-align: center; }
.ai-action { position: relative; display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 2px 8px; width: 100%; margin: 0 0 4px; padding: 9px 10px; border: 1px solid transparent; border-radius: 8px; background: transparent; text-align: left; cursor: pointer; }
.ai-action:hover { background: var(--k-surface-2); }
.ai-action.is-on { border-color: var(--k-accent-soft); background: var(--k-accent-bg); }
.ai-action-title { min-width: 0; overflow: hidden; color: var(--k-text); font-size: 13px; font-weight: 500; text-overflow: ellipsis; white-space: nowrap; }
.ai-action.is-on .ai-action-title { color: var(--k-accent-strong); font-weight: 600; }
.ai-action-meta { grid-column: 1 / 2; min-width: 0; overflow: hidden; color: var(--k-text-3); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
.ai-action-state { grid-column: 2 / 3; grid-row: 1 / 3; align-self: center; color: var(--k-text-3); font-size: 12px; white-space: nowrap; }
.ai-more { margin: 6px auto 2px; }
</style>
