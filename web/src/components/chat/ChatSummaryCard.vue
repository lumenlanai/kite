<script setup lang="ts">
// 变更卡展示工作区相对于会话开始时的改动，将新文件标为「新增」，
// 点文件看差异；来源 = 用到的集成。数据拿不到时由宿主整条不挂，这里不出现估算数。
// 用户评审 v5：卡住在对话栏顶上那条变更小条里，点小条往下展开（ChatChangesBar）。卡上只放做得到的事：
// 点文件看差异；没删掉的文件可预览、可下载（与文件小卡同一条路）；文件多时列表在卡里滚动、可按来源筛。
// 「来源」筛的是记录里能对上的事实：对话里用编辑 / 新建工具改过的路径算「对话里编辑的」，其余（命令、脚本、
// 同目录别的会话）都算「其它方式改的」——再往下细分，记录里没有依据，就不分。
import { computed, ref } from 'vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages, type ChatMessageKey } from '../../i18n/chat'
import { downloadWord, type DownloadPhase } from './chatDownload'
import { baseName, lineCounts, workdirTotals, type WorkdirFile } from './chatTypes'

const props = defineProps<{
  files: WorkdirFile[]
  foreign: boolean
  sources: string[]
  /** 对话里用编辑 / 新建工具改过的路径。 */
  edited: string[]
  root: string
  /** 各文件的下载进度，按路径。 */
  phases: Record<string, DownloadPhase>
}>()
const emit = defineEmits<{ open: [file: WorkdirFile, e: MouseEvent]; preview: [file: WorkdirFile]; download: [file: WorkdirFile] }>()
const words = computed(() => chatMessages[locale.value])
const totals = computed(() => workdirTotals(props.files))

type Filter = 'all' | 'chat' | 'other'
const FILTER_MIN = 5
const filter = ref<Filter>('all')
const editedSet = computed(() => new Set(props.edited))
const inChat = computed(() => props.files.filter((f) => editedSet.value.has(f.path)))
const counts = computed(() => ({ all: props.files.length, chat: inChat.value.length, other: props.files.length - inChat.value.length }))
// 文件不多、或者全是同一种来源时，筛了也一样，不出这一排。
const filterable = computed(() => props.files.length >= FILTER_MIN && counts.value.chat > 0 && counts.value.other > 0)
const FILTERS: { key: Filter; word: ChatMessageKey }[] = [
  { key: 'all', word: 'filterAll' },
  { key: 'chat', word: 'filterChat' },
  { key: 'other', word: 'filterOther' },
]
const shown = computed(() => {
  if (!filterable.value || filter.value === 'all') return props.files
  const want = filter.value === 'chat'
  return props.files.filter((f) => editedSet.value.has(f.path) === want)
})

function dirOf(path: string): string {
  const rel = path.startsWith(`${props.root}/`) ? path.slice(props.root.length + 1) : path
  return rel.split('/').slice(0, -1).join('/')
}
const SERVER: Record<string, ChatMessageKey> = { kite: 'srvKite', robin: 'srvRobin', deerlight: 'srvDeerlight', flicker: 'srvFlicker' }
function sourceName(s: string): string {
  const k = SERVER[s]
  return k ? words.value[k] : s
}
const phase = (f: WorkdirFile): DownloadPhase => props.phases[f.path] ?? ''
</script>

<template>
  <div class="csc" data-testid="chat-summary-card">
    <header class="csc-head">
      <h3>{{ words.changes }}<span v-if="totals" class="csc-num"><b class="add">+{{ totals.added }}</b><b class="rem">−{{ totals.removed }}</b></span></h3>
      <p class="csc-scope">{{ words.changesScope }}</p>
    </header>
    <div v-if="filterable" class="csc-filter" role="group" :aria-label="words.filterLabel" data-testid="chat-summary-filters">
      <button
        v-for="x in FILTERS"
        :key="x.key"
        type="button"
        class="csc-chip"
        :aria-pressed="filter === x.key"
        data-testid="chat-summary-filter"
        :data-filter="x.key"
        @click="filter = x.key"
      >
        {{ words[x.word] }}<span class="csc-count">{{ counts[x.key] }}</span>
      </button>
    </div>
    <ul class="csc-list" data-testid="chat-summary-list">
      <li v-for="f in shown" :key="f.path" class="csc-row">
        <button type="button" class="csc-file" :title="f.path" data-testid="chat-summary-file" :data-status="f.status" :data-path="f.path" @click="(e) => emit('open', f, e)">
          <span class="csc-name">{{ baseName(f.path) }}</span>
          <span v-if="dirOf(f.path)" class="csc-dir">{{ dirOf(f.path) }}</span>
          <span v-if="f.status !== 'modified'" class="csc-tag" :class="f.status">{{ f.status === 'added' ? words.fileNew : words.fileDeleted }}</span>
          <span v-if="!f.binary && lineCounts(f)" class="csc-num small"><b class="add">+{{ lineCounts(f)!.added }}</b><b class="rem">−{{ lineCounts(f)!.removed }}</b></span>
        </button>
        <span v-if="f.status !== 'deleted'" class="csc-acts">
          <button type="button" class="csc-act" :aria-label="interpolate(words.previewOf, { name: baseName(f.path) })" data-testid="chat-summary-preview" @click="emit('preview', f)">{{ words.preview }}</button>
          <button
            type="button"
            class="csc-act"
            :class="{ warn: phase(f) === 'failed' }"
            :disabled="phase(f) === 'busy'"
            :aria-label="interpolate(words.downloadOf, { name: baseName(f.path) })"
            data-testid="chat-summary-download"
            :data-phase="phase(f)"
            @click="emit('download', f)"
          >{{ words[downloadWord(phase(f))] }}</button>
        </span>
      </li>
    </ul>
    <p v-if="foreign" class="csc-foreign" data-testid="chat-summary-foreign">{{ words.changesForeign }}</p>
    <footer class="csc-src">
      <span class="csc-src-h">{{ words.sources }}</span>
      <ul v-if="sources.length" class="csc-chips">
        <li v-for="x in sources" :key="x">{{ sourceName(x) }}</li>
      </ul>
      <span v-else class="csc-none">{{ words.sourcesNone }}</span>
    </footer>
  </div>
</template>

<style scoped>
/* 卡自己的分节已有内边距，这里抵掉浮层的内边距（--ap-pad，与浮层同一个值），分节线才能通到浮层两边。
   抵多了卡就比浮层宽、比浮层高，浮层会多出一横一竖两条滚动条；只有下面的文件列表自己滚。 */
.csc { container-type: inline-size; display: flex; flex-direction: column; max-height: min(480px, calc(100dvh - 200px)); margin: calc(-1 * var(--ap-pad, 6px)); }
.csc-head { flex: none; padding: 10px 16px 6px; }
.csc-head h3 { display: flex; align-items: center; gap: 10px; margin: 0; font-size: 13px; font-weight: 600; color: var(--ink); }
.csc-scope { margin: 2px 0 0; font-size: 12px; color: var(--ink-faint); }
.csc-filter { flex: none; display: flex; flex-wrap: wrap; gap: 6px; padding: 2px 16px 8px; }
.csc-chip {
  display: inline-flex; align-items: center; gap: 6px; height: 26px; padding: 0 10px; border: 1px solid var(--line); border-radius: 999px;
  background: none; font: inherit; font-size: 12px; color: var(--ink-2); cursor: pointer;
}
.csc-chip:hover { background: var(--paper-3); color: var(--ink); }
.csc-chip[aria-pressed='true'] { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
.csc-chip:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.csc-count { font: 11.5px var(--mono); color: var(--ink-faint); }
.csc-chip[aria-pressed='true'] .csc-count { color: inherit; }
/* 文件多时只有这一段在卡里滚，表头、筛选与底部的来源不动。 */
.csc-list { flex: 0 1 auto; min-height: 0; margin: 0; padding: 2px 8px 6px; list-style: none; overflow-y: auto; overscroll-behavior: contain; border-top: 1px solid var(--line-2); }
.csc-row { display: flex; align-items: center; gap: 6px; min-width: 0; }
.csc-file {
  display: flex; align-items: center; gap: 10px; flex: 1; min-width: 0; padding: 5px 8px;
  border: none; border-radius: 6px; background: none; font: inherit; font-size: 13px; color: var(--ink-2); text-align: left; cursor: pointer;
}
.csc-file:hover { background: var(--paper-3); color: var(--ink); }
.csc-file:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.csc-name { flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }
/* 名字和目录都放不下时目录先让位：目录从 0 起只吃名字剩下的宽度，名字放不下才轮到它自己省略。 */
.csc-dir { flex: 1 1 0; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font: 11.5px var(--mono); color: var(--ink-faint); }
.csc-tag { flex: none; padding: 0 6px; border-radius: 999px; font-size: 11px; line-height: 17px; }
.csc-tag.added { background: var(--teal-wash); color: var(--teal-ink); }
.csc-tag.deleted { background: var(--verm-wash); color: var(--verm-ink); }
.csc-num { display: inline-flex; gap: 6px; margin-left: auto; font: 12px var(--mono); }
.csc-head .csc-num { margin-left: 0; }
.csc-num.small { flex: none; font-size: 11.5px; }
.csc-acts { flex: none; display: inline-flex; gap: 2px; }
.csc-act {
  padding: 3px 8px; border: none; border-radius: 6px; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer;
  white-space: nowrap;
}
.csc-act:hover:not(:disabled) { background: var(--paper-3); }
.csc-act:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.csc-act:disabled { color: var(--ink-faint); cursor: default; }
.csc-act.warn { color: var(--verm-ink); }
.add { color: var(--teal-ink); font-weight: 500; }
.rem { color: var(--verm-ink); font-weight: 500; }
.csc-foreign { flex: none; margin: 0; padding: 6px 16px 0; font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
.csc-src { flex: none; display: flex; align-items: center; gap: 10px; padding: 8px 16px 10px; margin-top: 6px; border-top: 1px solid var(--line-2); }
.csc-src-h { flex: none; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.csc-none { font-size: 12px; color: var(--ink-faint); }
.csc-chips { display: flex; flex-wrap: wrap; gap: 5px; min-width: 0; margin: 0; padding: 0; list-style: none; }
.csc-chips li {
  max-width: 100%; padding: 1px 9px; border-radius: 999px; background: var(--paper-3); font-size: 12px; color: var(--ink-2);
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
/* 窄屏（卡跟着小条只有三百多宽）：所在目录让位给文件名与两个按钮。 */
@container (max-width: 480px) { .csc-dir { display: none; } }
</style>
