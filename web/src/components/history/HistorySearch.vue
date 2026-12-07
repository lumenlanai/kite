<script setup lang="ts">
// 左栏的历史检索：有输入时整列换成命中列表（标题、命中的那一段、结束时间），清空恢复原列表。
// 点命中项 = 打开那条会话（并排到「历史」最前）。输入停 300 毫秒才搜；1–100 个字。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { searchHistory, type HistorySearchItem } from '../../api/history'
import { t } from '../../i18n'
import { fullTime, listTime } from '../../views/actionCenter/timeText'

const emit = defineEmits<{ open: [item: HistorySearchItem]; active: [boolean] }>()

const DEBOUNCE_MS = 300
const q = ref('')
const hits = ref<HistorySearchItem[]>([])
const phase = ref<'idle' | 'loading' | 'done' | 'failed'>('idle')
const active = computed(() => q.value.trim().length > 0)
watch(active, (v) => emit('active', v), { immediate: true })

let timer: ReturnType<typeof setTimeout> | undefined
let seq = 0
watch(q, (v) => {
  clearTimeout(timer)
  seq++
  const text = v.trim()
  if (!text) {
    phase.value = 'idle'
    hits.value = []
    return
  }
  phase.value = 'loading'
  timer = setTimeout(() => void run(text), DEBOUNCE_MS)
})
async function run(text: string) {
  const mine = ++seq
  try {
    const page = await searchHistory(text)
    if (mine !== seq) return
    hits.value = page.items
    phase.value = 'done'
  } catch {
    if (mine === seq) phase.value = 'failed'
  }
}
onBeforeUnmount(() => clearTimeout(timer))
function clear() {
  q.value = ''
}
defineExpose({ clear })

const fieldLabel = (f: HistorySearchItem['hit']['field']) => t(f === 'title' ? 'history.search.hit.title' : f === 'outcome' ? 'history.search.hit.outcome' : 'history.search.hit.content')
const iso = (ms?: number) => (ms ? new Date(ms).toISOString() : undefined)
// 片段里把检索词（不分大小写）标出来；服务端只给片段，不给命中位置。
function parts(h: HistorySearchItem): [string, string, string] {
  const snippet = h.hit.snippet ?? ''
  const at = snippet.toLowerCase().indexOf(q.value.trim().toLowerCase())
  if (at < 0) return [snippet, '', '']
  const end = at + q.value.trim().length
  return [snippet.slice(0, at), snippet.slice(at, end), snippet.slice(end)]
}
const keyOf = (h: HistorySearchItem) => h.taskId ?? h.sessionId ?? h.archiveId ?? h.title
</script>

<template>
  <div class="hs" data-testid="history-search">
    <input
      v-model="q"
      class="hs-input"
      type="search"
      maxlength="100"
      data-testid="history-search-input"
      :placeholder="t('history.search.placeholder')"
      :aria-label="t('history.search.placeholder')"
      @keydown.esc="clear"
    />
    <button v-if="active" type="button" class="hs-clear" data-testid="history-search-clear" :aria-label="t('history.search.clear')" :title="t('history.search.clear')" @click="clear">×</button>
  </div>
  <div v-if="active" class="hs-list" data-testid="history-search-list" :data-phase="phase">
    <p v-if="phase === 'loading'" class="hs-muted">{{ t('history.search.loading') }}</p>
    <p v-else-if="phase === 'failed'" class="hs-muted" role="alert" data-testid="history-search-failed">{{ t('history.search.failed') }}</p>
    <p v-else-if="phase === 'done' && hits.length === 0" class="hs-muted" data-testid="history-search-empty">{{ t('history.search.empty') }}</p>
    <button
      v-for="h in phase === 'done' ? hits : []"
      :key="keyOf(h) + h.hit.field"
      type="button"
      class="hs-hit"
      :data-testid="`history-hit-${keyOf(h)}`"
      @click="emit('open', h)"
    >
      <span class="hs-hit-head"><b>{{ h.title }}</b><small :title="fullTime(iso(h.endedAt)) || undefined">{{ listTime(iso(h.endedAt)) }}</small></span>
      <span class="hs-hit-snip"><em class="hs-field">{{ fieldLabel(h.hit.field) }}</em>{{ parts(h)[0] }}<mark>{{ parts(h)[1] }}</mark>{{ parts(h)[2] }}</span>
    </button>
  </div>
</template>

<style scoped>
.hs { position: relative; margin: 0 0 8px; }
.hs-input { box-sizing: border-box; width: 100%; height: 30px; padding: 0 26px 0 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font-size: 13px; }
.hs-input:focus { outline: none; border-color: var(--azure); }
.hs-input::-webkit-search-cancel-button { display: none; }
.hs-clear { position: absolute; right: 4px; top: 50%; transform: translateY(-50%); width: 22px; height: 22px; border: 0; background: none; color: var(--ink-faint); font-size: 15px; cursor: pointer; }
.hs-list { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.hs-muted { margin: 8px 4px; color: var(--ink-faint); font-size: 12px; text-wrap: pretty; }
.hs-hit { display: flex; flex-direction: column; gap: 3px; width: 100%; margin: 0 0 4px; padding: 8px 10px; border: 0; border-radius: 8px; background: none; color: var(--ink); text-align: left; cursor: pointer; }
.hs-hit:hover { background: var(--paper-3); }
.hs-hit-head { display: flex; align-items: baseline; gap: 8px; min-width: 0; }
.hs-hit-head b { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; font-weight: 600; }
.hs-hit-head small { flex: none; color: var(--ink-faint); font-size: 11px; }
.hs-hit-snip { color: var(--ink-soft); font-size: 12px; line-height: 1.5; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.hs-field { margin-right: 6px; padding: 0 5px; border-radius: 4px; background: var(--paper-2); color: var(--ink-faint); font-style: normal; font-size: 11px; }
.hs-hit mark { background: color-mix(in srgb, var(--gold) 28%, transparent); color: inherit; border-radius: 2px; }
</style>
