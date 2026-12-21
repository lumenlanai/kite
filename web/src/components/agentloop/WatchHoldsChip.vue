<script setup lang="ts">
// 对话页头的「等待中 {n}」胶囊（放在页头元信息行里已有的胶囊位，行高固定，出现与消失不动页头）。
// 点开是浮层列表：每行一项（观察或定时器），带「停止观察 / 取消定时」；超过 5 行在浮层里翻页，不出滚动条（守则 #4）。
// 操作结果只弹顶部浮层提示，不往页面里插东西。label / note / 进度都是成员与命令输出，一律纯文本插值。
import { computed, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { cancelTimer, stopWatch } from '../../api/watchHolds'
import { toast } from '../../composables/useToast'
import { t } from '../../i18n'
import { holdCount, timerDetail, watchDetail } from '../../util/watchHolds'
import type { SessionWatchlist } from '../../wire/watchlist'

const PAGE = 5
const props = defineProps<{ watchlist: SessionWatchlist; sessionId: string }>()

interface Row {
  key: string
  kind: 'watch' | 'timer'
  id: string
  title: string
  detail: string
}
const rows = computed<Row[]>(() => [
  ...props.watchlist.watches.map((w) => ({ key: `w:${w.id}`, kind: 'watch' as const, id: w.id, title: w.label, detail: watchDetail(w) })),
  ...props.watchlist.timers.map((x) => ({ key: `t:${x.id}`, kind: 'timer' as const, id: x.id, title: x.note, detail: timerDetail(x) })),
])
const count = computed(() => holdCount(props.watchlist))
const open = ref(false)
const trigger = ref<HTMLButtonElement | null>(null)
const page = ref(0)
const pages = computed(() => Math.max(1, Math.ceil(rows.value.length / PAGE)))
const shown = computed(() => rows.value.slice(page.value * PAGE, page.value * PAGE + PAGE))
const busy = ref<Record<string, boolean>>({})

// 条目被停掉后总页数会变少：页码跟着收回，不停在空页上。
watch(pages, (n) => { if (page.value > n - 1) page.value = n - 1 })
watch(count, (n) => { if (n === 0) open.value = false })
watch(() => props.sessionId, () => { open.value = false; page.value = 0; busy.value = {} })

async function stop(r: Row) {
  if (busy.value[r.key]) return
  busy.value = { ...busy.value, [r.key]: true }
  try {
    await (r.kind === 'watch' ? stopWatch(r.id) : cancelTimer(r.id))
    toast(r.kind === 'watch' ? t('holds.toast.stopped') : t('holds.toast.cancelled'), 3000, 'success')
  } catch {
    toast(t('holds.toast.failed'), 4000, 'error')
  } finally {
    busy.value = { ...busy.value, [r.key]: false }
  }
}
</script>

<template>
  <button
    ref="trigger"
    type="button"
    class="whc"
    :aria-expanded="open"
    aria-haspopup="dialog"
    data-testid="watch-holds-chip"
    @click="open = !open"
  >{{ t('holds.head.chip', { n: count }) }}</button>
  <AnchoredPopover :open="open" :anchor="trigger" :width="380" :label="t('holds.pop.label')" testid="watch-holds-pop" @close="open = false">
    <div class="whc-pop">
      <ul class="whc-list">
        <li v-for="r in shown" :key="r.key" class="whc-row" data-testid="watch-holds-row">
          <div class="whc-text">
            <div class="whc-title" :title="r.title">{{ r.title }}</div>
            <div class="whc-detail" :title="r.detail">{{ r.detail }}</div>
          </div>
          <button type="button" class="whc-act" :disabled="!!busy[r.key]" data-testid="watch-holds-stop" @click="stop(r)">
            {{ r.kind === 'watch' ? t('holds.pop.stop') : t('holds.pop.cancel') }}
          </button>
        </li>
      </ul>
      <div v-if="pages > 1" class="whc-pager" data-testid="watch-holds-pager">
        <button type="button" class="whc-pg" :disabled="page === 0" :aria-label="t('holds.pop.prev')" data-testid="watch-holds-prev" @click="page--">‹</button>
        <span class="whc-pgn">{{ t('holds.pop.page', { page: page + 1, pages }) }}</span>
        <button type="button" class="whc-pg" :disabled="page >= pages - 1" :aria-label="t('holds.pop.next')" data-testid="watch-holds-next" @click="page++">›</button>
      </div>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
/* 与页头元信息行里的其它小标签同一档：永远一行、固定行高，窄了用省略号收短。 */
.whc {
  display: block; flex: 0 1 auto; min-width: 5em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  margin: 0; font: inherit; font-size: 11.5px; line-height: 1.4; padding: 0 7px; border: 1px solid var(--azure); border-radius: 9px;
  color: var(--azure-ink); background: var(--azure-wash); cursor: pointer;
}
.whc:hover, .whc[aria-expanded='true'] { background: color-mix(in srgb, var(--azure) 18%, transparent); }
.whc:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.whc-pop { padding: 6px; display: flex; flex-direction: column; gap: 4px; }
.whc-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; }
.whc-row { display: flex; align-items: center; gap: 10px; padding: 6px 6px; border-radius: 6px; min-height: 44px; box-sizing: border-box; }
.whc-row + .whc-row { border-top: 1px solid var(--line); }
.whc-text { flex: 1 1 auto; min-width: 0; }
.whc-title { font-size: 13px; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.whc-detail { font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.whc-act, .whc-pg {
  flex: none; font: inherit; font-size: 12px; color: var(--ink); background: none; border: 1px solid var(--line); border-radius: 6px;
  padding: 2px 9px; cursor: pointer; white-space: nowrap;
}
.whc-act:hover:not(:disabled), .whc-pg:hover:not(:disabled) { border-color: var(--azure); color: var(--azure-strong); }
.whc-act:disabled, .whc-pg:disabled { opacity: .5; cursor: default; }
.whc-act:focus-visible, .whc-pg:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.whc-pager { display: flex; align-items: center; justify-content: center; gap: 10px; padding-top: 2px; }
.whc-pgn { font-size: 12px; color: var(--ink-2); font-variant-numeric: tabular-nums; }
</style>
