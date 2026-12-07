<script setup lang="ts">
// 对话栏顶上的变更小条（用户评审 v5）：与对话栏同宽、吸在对话栏顶上，跟着栏居中；收着是一行
// 「改动 n 个文件 · +a −r · 用到的集成 · 展开箭头」，点开从小条往下长出那张变更卡，盖在消息上面、不把消息往下推。
// 收起：再点小条、点空白处、按 Esc（公用浮层 AnchoredPopover 的 grow 档）。没有改动或拿不到改动时由宿主整条不挂。
// 这条小条以后可以再放别的「这场对话的状态」，这一版只放改动。
import { computed, ref } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages, type ChatMessageKey } from '../../i18n/chat'
import ChatFilePreview from './ChatFilePreview.vue'
import ChatSummaryCard from './ChatSummaryCard.vue'
import { useFileDownload, type DownloadPhase } from './chatDownload'
import { baseName, workdirTotals, type FileLocation, type WorkdirChanges, type WorkdirFile } from './chatTypes'

const props = defineProps<{ workdir: Extract<WorkdirChanges, { state: 'ok' }>; sources: string[]; edited: string[] }>()
const emit = defineEmits<{ open: [file: WorkdirFile, e: MouseEvent] }>()
const words = computed(() => chatMessages[locale.value])
const open = ref(false)
const bar = ref<HTMLElement | null>(null)
const files = computed(() => props.workdir.files)
const totals = computed(() => workdirTotals(files.value))
const title = computed(() => (files.value.length === 1 ? words.value.changesBarOne : interpolate(words.value.changesBar, { n: files.value.length })))

const SERVER: Record<string, ChatMessageKey> = { kite: 'srvKite', robin: 'srvRobin', deerlight: 'srvDeerlight', flicker: 'srvFlicker' }
const sourceName = (s: string) => (SERVER[s] ? words.value[SERVER[s]!] : s)

// 卡上的文件交给文件预览 / 下载时的位置：会话所在那台电脑、会话的工作目录、目录下的相对路径。
function located(f: WorkdirFile): FileLocation {
  const { machineId, root } = props.workdir
  const relPath = f.path.startsWith(`${root}/`) ? f.path.slice(root.length + 1) : f.path
  return { machineId, root, relPath, name: baseName(relPath) }
}
const dl = useFileDownload()
const phases = computed(() => Object.fromEntries(files.value.map((f) => [f.path, dl.phaseOf(located(f))])) as Record<string, DownloadPhase>)

// 看差异、预览都是另开一层：先收起卡片，同一时刻只有一层。下载不离开卡片，就地显示进度。
function onOpen(f: WorkdirFile, e: MouseEvent) {
  open.value = false
  emit('open', f, e)
}
// 预览就是对话页里那一个文件预览（ChatFilePreview：文件页的预览框 + 表头「下载」），整页只有这一处挂预览框。
const previewing = ref<FileLocation | null>(null)
function onPreview(f: WorkdirFile) {
  open.value = false
  previewing.value = located(f)
}
</script>

<template>
  <div class="ccb" :class="{ open }" data-testid="chat-changes-bar" :data-open="open">
    <button
      ref="bar"
      type="button"
      class="ccb-bar"
      :aria-expanded="open"
      aria-haspopup="dialog"
      data-testid="chat-changes-toggle"
      @click="open = !open"
    >
      <i class="wb-ico ccb-ic" style="--src: url(/icons/chat/changes.svg)" aria-hidden="true"></i>
      <span class="ccb-title" data-testid="chat-changes-title">{{ title }}</span>
      <span v-if="totals" class="ccb-num"><b class="add">+{{ totals.added }}</b><b class="rem">−{{ totals.removed }}</b></span>
      <span v-if="sources.length" class="ccb-srcs" data-testid="chat-changes-sources">
        <span v-for="s in sources" :key="s" class="ccb-src">{{ sourceName(s) }}</span>
      </span>
      <i class="wb-ico ccb-chev" style="--src: url(/icons/chat/chev-right.svg)" aria-hidden="true"></i>
    </button>
    <AnchoredPopover :open="open" :anchor="bar" motion="grow" match-width :gap="4" :label="words.changes" testid="chat-changes-card" @close="open = false">
      <ChatSummaryCard
        :files="files"
        :foreign="workdir.foreign"
        :sources="sources"
        :edited="edited"
        :root="workdir.root"
        :phases="phases"
        @open="onOpen"
        @preview="onPreview"
        @download="(f) => dl.download(located(f))"
      />
    </AnchoredPopover>
    <ChatFilePreview v-if="previewing" :file="previewing" @close="previewing = null" />
  </div>
</template>

<style scoped>
.ccb { min-width: 0; }
.ccb-bar {
  display: flex; align-items: center; gap: 10px; width: 100%; min-width: 0; height: 34px; padding: 0 12px;
  border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); color: var(--ink-2);
  font: inherit; font-size: 13px; text-align: left; cursor: pointer;
  box-shadow: 0 1px 2px rgba(var(--shadow-rgb), 0.05);
}
.ccb-bar:hover { background: var(--paper-3); color: var(--ink); }
.ccb-bar:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.ccb.open .ccb-bar { border-color: var(--azure-soft); color: var(--ink); }
.ccb-ic { flex: none; width: 15px; height: 15px; color: var(--ink-faint); }
.ccb-title { flex: none; white-space: nowrap; }
.ccb-num { flex: none; display: inline-flex; gap: 6px; font: 12px var(--mono); }
.ccb-srcs { display: flex; gap: 5px; min-width: 0; overflow: hidden; }
.ccb-srcs::before { content: '·'; flex: none; color: var(--ink-faint); }
.ccb-src { flex: none; padding: 0 8px; border-radius: 999px; background: var(--paper-3); font-size: 11.5px; line-height: 19px; color: var(--ink-2); white-space: nowrap; }
.ccb-bar:hover .ccb-src { background: var(--paper); }
/* 箭头与卡片同节奏：展开 200ms ease-out 转半圈，收起 150ms ease-in 转回来。 */
.ccb-chev { flex: none; width: 12px; height: 12px; margin-left: auto; color: var(--ink-faint); transform: rotate(90deg); transition: transform 0.15s ease-in; }
.ccb.open .ccb-chev { transform: rotate(270deg); transition: transform 0.2s ease-out; }
.add { color: var(--teal-ink); font-weight: 500; }
.rem { color: var(--verm-ink); font-weight: 500; }
@media (prefers-reduced-motion: reduce) { .ccb-chev, .ccb.open .ccb-chev { transition: none; } }
</style>
