<script setup lang="ts">
// 子任务弹窗：从输入框上方的子任务条打开，用对话页已有的查看浮层（ViewerOverlay）。
// 头部（标题 + 状态行）→「交给它的任务」（默认收起）→ 过程 → 结论 / 原因。
// 过程的折叠与主对话是同一个函数（I6）：子任务自己的条目经 chatEntriesOf → chatRows 变成行，用主对话的行组件画；
// 头部的状态、用时、步数、用量、结论、原因只读父条目的 subtask（I7）；过程只负责「做了什么」。
// 子任务的条目只在这里保存，不并进主对话（I5）；弹窗只在父条目的步数 / 状态 / 轮次变化时取增量，同时至多一个请求（I8）。
import { computed, nextTick, ref, watch } from 'vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import ViewerOverlay from '../ViewerOverlay.vue'
import { locale } from '../../i18n'
import type { ChatMessageKey } from '../../i18n/chat'
import { convMessages } from '../../i18n/conv'
import type { DialogAnchor } from '../../lib/dialogMotion'
import { chatEntriesOf } from '../../util/chatModel'
import type { ConvItem, ConvSubtaskProcess } from '../../wire/events'
import ChatActionRow from './ChatActionRow.vue'
import ChatRunningRow from './ChatRunningRow.vue'
import ChatSubtaskLine from './ChatSubtaskLine.vue'
import ChatThought from './ChatThought.vue'
import { chatRows, type ActionEntry, type ChatEntry } from './chatTypes'
import { failureKey, useSubtaskText } from './subtaskText'
import { useChatClock } from './chatClock'

export type SubtaskQuery = { beforeSeq?: number; sinceRev?: number; epoch?: string }
const props = defineProps<{
  action: ActionEntry | null
  anchor?: DialogAnchor | null
  load: (actionId: string, q: SubtaskQuery) => Promise<ConvSubtaskProcess>
}>()
const emit = defineEmits<{ close: [] }>()

const TIMEOUT_MS = 10_000
const BOTTOM_EPS = 4
const conv = computed(() => convMessages[locale.value])

// 关掉之后先留着上一份内容，等收回动画播完；父条目消失（撤回、换窗）也不关，保留最后一份（I10）。
const shown = ref<ActionEntry | null>(props.action)
watch(
  () => props.action,
  (a) => {
    if (a) shown.value = a
  },
)
const open = computed(() => !!props.action)
const text = useSubtaskText(() => shown.value!, useChatClock())
const { words, w, state } = text

type Phase = 'loading' | 'ready' | 'failed'
const phase = ref<Phase>('loading')
const reason = ref('')
const items = ref<ConvItem[]>([])
const epoch = ref('')
const rev = ref(0)
const olderSeq = ref(0)
const headOmitted = ref(false)
const loadingOlder = ref(false)
const body = ref<HTMLElement | null>(null)

// ── 取数 ──
let gen = 0 // 每次打开 / 关闭加一：迟到的回包一律丢弃
let inflight = false
let dirty = false
// 超时（10 s）与请求失败一律按 unavailable。
async function request(q: SubtaskQuery): Promise<ConvSubtaskProcess> {
  const id = shown.value!.id
  const unavailable: ConvSubtaskProcess = { sessionId: '', actionId: id, ok: false, reason: 'unavailable' }
  let timer: ReturnType<typeof setTimeout> | undefined
  const timeout = new Promise<ConvSubtaskProcess>((resolve) => (timer = setTimeout(() => resolve(unavailable), TIMEOUT_MS)))
  try {
    return await Promise.race([props.load(id, q).catch(() => unavailable), timeout])
  } finally {
    clearTimeout(timer)
  }
}
const atBottom = () => !body.value || body.value.scrollHeight - body.value.scrollTop - body.value.clientHeight <= BOTTOM_EPS
function toBottom() {
  if (body.value) body.value.scrollTop = body.value.scrollHeight
}
function merge(prev: ConvItem[], r: ConvSubtaskProcess): ConvItem[] {
  if (!r.delta) return r.items ?? []
  const gone = new Set(r.retracted ?? [])
  const byId = new Map(prev.filter((it) => !gone.has(it.id)).map((it) => [it.id, it]))
  for (const it of r.items ?? []) byId.set(it.id, it)
  return [...byId.values()].sort((a, b) => a.seq - b.seq)
}
async function first() {
  const my = ++gen
  inflight = false
  dirty = false
  phase.value = 'loading'
  reason.value = ''
  items.value = []
  olderSeq.value = 0
  headOmitted.value = false
  const r = await request({})
  if (my !== gen) return
  if (!r.ok) {
    phase.value = 'failed'
    reason.value = r.reason ?? ''
    return
  }
  items.value = r.items ?? []
  epoch.value = r.epoch ?? ''
  rev.value = r.rev ?? 0
  olderSeq.value = r.olderSeq ?? 0
  headOmitted.value = !!r.headOmitted
  phase.value = 'ready'
  await nextTick()
  toBottom()
}
async function refresh() {
  // 刚派出时过程可能还读不到：之后父条目一有变化就整份重取，取到前保持原样。
  const missing = phase.value === 'failed' && reason.value === 'not_found'
  if (phase.value !== 'ready' && !missing) return
  if (inflight) {
    dirty = true // 在途期间又变了：回来后补一次（不叠加、不轮询）
    return
  }
  inflight = true
  const my = gen
  const r = await request(missing ? {} : { sinceRev: rev.value, epoch: epoch.value })
  inflight = false
  if (my !== gen) return
  if (r.ok) {
    const stick = atBottom()
    items.value = merge(items.value, r)
    epoch.value = r.epoch ?? epoch.value
    rev.value = r.rev ?? rev.value
    if (!r.delta) {
      olderSeq.value = r.olderSeq ?? 0
      headOmitted.value = !!r.headOmitted
    }
    phase.value = 'ready'
    if (stick) {
      await nextTick()
      toBottom()
    }
  } // 增量失败：保持现有内容、不报错，下次变化再取
  if (dirty) {
    dirty = false
    void refresh()
  }
}
async function older() {
  if (loadingOlder.value || phase.value !== 'ready' || !olderSeq.value) return
  loadingOlder.value = true
  const my = gen
  const r = await request({ beforeSeq: olderSeq.value })
  loadingOlder.value = false
  if (my !== gen || !r.ok) return
  const el = body.value
  const before = el ? el.scrollHeight : 0
  const have = new Set(items.value.map((it) => it.id))
  items.value = [...(r.items ?? []).filter((it) => !have.has(it.id)), ...items.value]
  olderSeq.value = r.olderSeq ?? 0
  await nextTick()
  if (el) el.scrollTop += el.scrollHeight - before // 前插后锚定可视位置
}
watch(
  open,
  (o) => {
    if (o) void first()
    else gen++
  },
  { immediate: true },
)
// 换成另一个子任务（同一时刻只开一个）：重新取。
watch(
  () => props.action?.id,
  (id, was) => {
    if (id && was && id !== was) void first()
  },
)
// I8：只在父条目的 steps / state / endedAt / rounds 变化时取增量。
watch(
  () => (shown.value?.subtask ? [shown.value.subtask.steps, shown.value.subtask.state, shown.value.subtask.endedAt, shown.value.subtask.rounds].join('|') : ''),
  () => void refresh(),
)

// ── 展示 ──
// 子任务自己的条目：第一条 user 是「交给它的任务」；其余按主对话同一套规则成行（I6）。
// 子任务里的编辑本版不可点开（U3）：去掉 edit、diffable 置 false。
const entries = computed<ChatEntry[]>(() =>
  chatEntriesOf(items.value).map((e) => (e.kind === 'action' ? { ...e, edit: undefined, change: e.change ? { ...e.change, diffable: false } : e.change } : e)),
)
const task = computed(() => {
  const e = entries.value.find((x) => x.kind === 'user')
  return e && e.kind === 'user' ? e.text.trim() : ''
})
const taskId = computed(() => entries.value.find((x) => x.kind === 'user')?.id)
const rows = computed(() => chatRows(entries.value.filter((e) => e.id !== taskId.value)))
const expandKey = (key: string) => `sub:${shown.value?.id ?? ''}:${key}`
const taskOpen = ref(false)
watch(open, (o) => o && (taskOpen.value = false))

const whyCode = computed(() => (['not_found', 'unavailable', 'outdated', 'ended'].includes(reason.value) ? reason.value : 'unknown'))
const whyText = computed(() => words.value[`subtaskProcessWhy_${whyCode.value}` as ChatMessageKey])
const retryable = computed(() => whyCode.value === 'unavailable' || whyCode.value === 'unknown')
</script>

<template>
  <ViewerOverlay :open="open" :anchor="anchor" :label="shown ? w('subtaskDialogLabel', { title: shown.subtask?.title ?? '' }) : ''" testid="subtask-dialog" @close="emit('close')">
    <section v-if="shown?.subtask" class="csd" data-testid="subtask-dialog-panel" :data-state="state" :data-phase="phase">
      <header class="csd-head">
        <h2 class="csd-title" data-testid="subtask-dialog-title">{{ text.st.value.title }}</h2>
        <p class="csd-status" data-testid="subtask-dialog-status">
          <i class="csd-dot" :data-state="state" aria-hidden="true"></i>
          <span>{{ text.stateText.value }}</span>
          <span v-if="text.elapsed.value">{{ text.elapsed.value }}</span>
          <span v-if="text.stepsText.value">{{ text.stepsText.value }}</span>
          <span v-if="text.usageText.value">{{ text.usageText.value }}</span>
          <span v-if="text.modelText.value" data-testid="subtask-dialog-model">{{ text.modelText.value }}</span>
        </p>
      </header>
      <div ref="body" class="csd-body" data-testid="subtask-dialog-body" tabindex="0">
        <section v-if="task" class="csd-task" data-testid="subtask-dialog-task">
          <h3 class="csd-h">{{ words.subtaskTask }}</h3>
          <p class="csd-task-text" :class="{ clamp: !taskOpen }">{{ task }}</p>
          <button type="button" class="csd-more" :aria-expanded="taskOpen" data-testid="subtask-dialog-task-toggle" @click="taskOpen = !taskOpen">{{ taskOpen ? words.subtaskTaskLess : words.subtaskTaskMore }}</button>
        </section>
        <section class="csd-process" data-testid="subtask-dialog-process">
          <p v-if="phase === 'loading'" class="csd-note" role="status">{{ words.subtaskProcessLoading }}</p>
          <div v-else-if="phase === 'failed'" class="csd-note" data-testid="subtask-dialog-why" :data-code="whyCode">
            <p>{{ whyText }}</p>
            <button v-if="retryable" type="button" class="csd-retry" data-testid="subtask-dialog-retry" @click="first">{{ conv.loadRetry }}</button>
          </div>
          <template v-else>
            <p v-if="headOmitted" class="csd-note" data-testid="subtask-dialog-head-omitted">{{ words.subtaskProcessHeadOmitted }}</p>
            <button v-if="olderSeq" type="button" class="csd-older" :disabled="loadingOlder" data-testid="subtask-dialog-older" @click="older">{{ words.subtaskProcessOlder }}</button>
            <p v-if="!rows.length" class="csd-note" data-testid="subtask-dialog-empty">{{ words.subtaskProcessEmpty }}</p>
            <div class="csd-rows" data-testid="subtask-dialog-rows">
              <template v-for="r in rows" :key="r.key">
                <ChatActionRow v-if="r.type === 'actions'" :expand-key="expandKey(r.key)" :kind="r.kind" :server="r.server" :actions="r.actions" :halted="r.halted" />
                <ChatRunningRow v-else-if="r.type === 'running'" :kind="r.kind" :command="r.command" />
                <ChatThought v-else-if="r.type === 'thought'" :text="r.entry.text ?? ''" :expand-key="expandKey(r.key)" />
                <ChatSubtaskLine v-else-if="r.type === 'subtask'" :action="r.action" disabled />
                <div v-else-if="r.type === 'entry' && r.entry.kind === 'text'" class="csd-text" data-testid="subtask-dialog-text">
                  <MarkdownRenderer :text="r.entry.text" :embeds="r.entry.embeds" variant="chat" />
                </div>
              </template>
            </div>
          </template>
        </section>
        <section class="csd-end" data-testid="subtask-dialog-end">
          <p v-if="state === 'running'" class="csd-hint">{{ words.subtaskStillWorking }}</p>
          <template v-else-if="state === 'done'">
            <template v-if="text.st.value.result">
              <h3 class="csd-h">{{ words.subtaskResult }}</h3>
              <div class="csd-result" data-testid="subtask-dialog-result"><MarkdownRenderer :text="text.st.value.result" variant="chat" /></div>
            </template>
          </template>
          <p v-else class="csd-fail" data-testid="subtask-dialog-failure">{{ w('subtaskFailedWhy', { why: words[failureKey(text.st.value)] }) }}</p>
        </section>
      </div>
    </section>
  </ViewerOverlay>
</template>

<style scoped>
.csd {
  display: flex; flex-direction: column; box-sizing: border-box;
  width: min(860px, calc(100vw - 32px)); max-height: calc(100dvh - 96px);
  border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2);
  box-shadow: 0 24px 60px rgba(var(--shadow-rgb), 0.28); overflow: hidden;
}
.csd-head { flex: none; padding: 14px 64px 12px 18px; border-bottom: 1px solid var(--line-2); min-width: 0; }
.csd-title { margin: 0; font-size: 15px; font-weight: 600; color: var(--ink); overflow-wrap: anywhere; }
.csd-status { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 10px; margin: 4px 0 0; font-size: 12.5px; color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.csd-dot { flex: none; width: 8px; height: 8px; border-radius: 50%; background: var(--ink-faint); }
.csd-dot[data-state='running'] { background: var(--azure); animation: csd-breathe 1.6s ease-in-out infinite; }
.csd-dot[data-state='done'] { background: var(--teal, #2a9d8f); }
.csd-dot[data-state='failed'] { background: var(--vermilion); }
@keyframes csd-breathe { 0%, 100% { opacity: 1; } 50% { opacity: .35; } }
@media (prefers-reduced-motion: reduce) { .csd-dot[data-state='running'] { animation: none; } }
.csd-body { flex: 1; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 12px 18px 16px; outline: none; display: flex; flex-direction: column; gap: 14px; }
.csd-h { margin: 0 0 4px; font-size: 12px; font-weight: 500; color: var(--ink-faint); }
.csd-task-text { margin: 0; font-size: 13px; color: var(--ink-2); white-space: pre-wrap; overflow-wrap: anywhere; text-wrap: pretty; }
.csd-task-text.clamp { display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.csd-more, .csd-older, .csd-retry { display: inline-flex; align-items: center; min-width: 24px; min-height: 24px; margin-top: 4px; padding: 0 2px; font: inherit; font-size: 12.5px; color: var(--azure-ink); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.csd-older { align-self: flex-start; margin: 0 0 8px; }
.csd-older:disabled { opacity: .5; cursor: default; }
.csd-more:focus-visible, .csd-older:focus-visible, .csd-retry:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 4px; }
.csd-process { min-width: 0; }
.csd-rows { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.csd-note { margin: 0 0 6px; font-size: 13px; color: var(--ink-faint); text-wrap: pretty; }
.csd-note p { margin: 0; }
.csd-text { font-size: 13.5px; color: var(--ink); min-width: 0; text-wrap: pretty; }
.csd-hint { margin: 0; font-size: 13px; color: var(--ink-faint); text-wrap: pretty; }
.csd-result { padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); min-width: 0; }
.csd-fail { margin: 0; font-size: 13px; color: var(--vermilion); text-wrap: pretty; }
</style>
