<script setup lang="ts">
// 历史会话的「对话」页签：只读的对话记录。多于一个对话时上面一行切换条，默认选主对话；
// 正文与进行中的对话是同一个组件（ChatPane source=record），原来输入框的位置是记录栏。
// 对话清单来自这场会话的记录（成员、各自的归档编号），收起过的成员也在；记录读不到时退回左栏已带下的会话。
// 对话不超过 8 个时是一排胶囊；更多时只留主持、前任主持和当前所选，其余收进按钮展开的浮层清单。
import { computed, ref, watch } from 'vue'
import ChatPane from '../chat/ChatPane.vue'
import HistoryTalkPicker, { type TalkPickItem } from './HistoryTalkPicker.vue'
import { getTaskRecord, type TaskMemberView } from '../../api/tasks'
import { useFleetStore } from '../../stores/fleet'
import type { WorkGroup } from '../../stores/agentWork'
import { agentWorkLabel } from '../../stores/agentWork'
import { t } from '../../i18n'
import { agentDisplayOf } from '../../util/agentDisplay'
import { listTime } from '../../views/actionCenter/timeText'
import type { Session } from '../../wire/view'

const props = defineProps<{ group: WorkGroup; focusSessionId?: string }>()
const emit = defineEmits<{ deleted: [] }>()
const fleet = useFleetStore()

const members = ref<TaskMemberView[]>([])
let seq = 0
watch(
  () => props.group.taskId,
  async (id) => {
    const mine = ++seq
    members.value = []
    if (!id) return
    try {
      const rec = await getTaskRecord(id)
      if (mine !== seq) return
      members.value = [...(rec.members ?? [])].sort((a, b) => a.startedAt.localeCompare(b.startedAt))
      // 记录里的对话多半早已结束，不在已加载的会话列表里：按编号补取。已收起的成员必定不在机群里，不补取。
      void fleet.ensureSessions(members.value.filter((m) => !m.removed).map((m) => m.sessionId)).catch(() => {})
    } catch {
      // 记录读不到：退回左栏已带下的会话。
    }
  },
  { immediate: true },
)

const memberOf = (id: string) => members.value.find((m) => m.sessionId === id)
function fallbackSession(m: TaskMemberView): Session {
  const agent = m.agent ?? ''
  return { id: m.sessionId, machineId: '', agent, vendor: agent, workspace: '', title: m.title, running: false, startedAt: m.startedAt, updatedAt: m.endedAt ?? m.startedAt, endedAt: m.endedAt ?? m.startedAt }
}
const sessions = computed<Session[]>(() => {
  const fromGroup = props.group.sessions
  if (!members.value.length) return [...fromGroup].sort((a, b) => a.startedAt.localeCompare(b.startedAt))
  return members.value.map((m) => fleet.sessions.find((s) => s.id === m.sessionId) ?? fromGroup.find((s) => s.id === m.sessionId) ?? fallbackSession(m))
})
// 主对话：轻量会话的唯一对话 / 有代号会话最后一任主持。
const mainId = computed(() => props.group.main?.id ?? members.value.find((m) => m.role === 'main')?.sessionId ?? sessions.value[0]?.id ?? '')
const picked = ref('')
watch(
  [() => props.group.key, () => props.focusSessionId, mainId],
  ([, focus]) => {
    if (focus && sessions.value.some((s) => s.id === focus)) picked.value = focus
    else if (!sessions.value.some((s) => s.id === picked.value)) picked.value = mainId.value
  },
  { immediate: true },
)
watch(() => props.focusSessionId, (v) => { if (v) picked.value = v })
const current = computed(() => sessions.value.find((s) => s.id === picked.value) ?? sessions.value[0])
const isMain = computed(() => !!current.value && current.value.id === mainId.value)

function nameOf(s: Session): string {
  const m = memberOf(s.id)
  return (m?.lane ? m.title : m?.goal || m?.title) || agentWorkLabel(s)
}
const isFormer = (s: Session) => s.id !== mainId.value && (memberOf(s.id)?.role ?? s.task?.role) === 'former'
function chipLabel(s: Session): string {
  if (s.id === mainId.value) return `${t('tasks.main.chip')} · ${nameOf(s)}`
  return isFormer(s) ? t('history.record.formerHost', { name: nameOf(s) }) : nameOf(s)
}

// 超过 8 个对话：主持 + 前任主持 + 当前所选成员 + 两个按钮（成员清单、前任主持清单）。
const COMPACT_OVER = 8
const compact = computed(() => sessions.value.length > COMPACT_OVER)
const mainSession = computed(() => sessions.value.find((s) => s.id === mainId.value))
const formers = computed(() => sessions.value.filter(isFormer))
const talks = computed(() => sessions.value.filter((s) => s.id !== mainId.value && !isFormer(s)))
const pickedTalk = computed(() => (current.value && talks.value.some((s) => s.id === current.value!.id) ? current.value : undefined))
function pickItem(s: Session): TalkPickItem {
  const agent = s.agent ? agentDisplayOf(s.agent) ?? s.agent : ''
  return { id: s.id, label: nameOf(s), sub: t('history.record.endedAt', { agent, time: listTime(s.endedAt) }) }
}
const talkItems = computed(() => talks.value.map(pickItem))
const formerItems = computed(() => formers.value.map(pickItem))
const openMenu = ref<'' | 'talks' | 'formers'>('')
const talksBtn = ref<HTMLElement | null>(null)
const formersBtn = ref<HTMLElement | null>(null)
function pick(id: string) {
  picked.value = id
  openMenu.value = ''
}
</script>

<template>
  <section class="hrv" data-testid="history-record">
    <nav v-if="compact" class="hrv-chips" data-testid="history-record-chips">
      <button
        v-if="mainSession"
        type="button"
        class="hrv-chip"
        :class="{ on: mainSession.id === current?.id }"
        data-testid="history-record-chip-main"
        :title="chipLabel(mainSession)"
        @click="picked = mainSession.id"
      >{{ chipLabel(mainSession) }}</button>
      <button
        v-if="formers.length === 1"
        type="button"
        class="hrv-chip"
        :class="{ on: formers[0]!.id === current?.id }"
        data-testid="history-record-chip-former"
        :title="chipLabel(formers[0]!)"
        @click="picked = formers[0]!.id"
      >{{ chipLabel(formers[0]!) }}</button>
      <button
        v-else-if="formers.length > 1"
        ref="formersBtn"
        type="button"
        class="hrv-chip hrv-more"
        :class="{ on: formers.some((s) => s.id === current?.id) }"
        data-testid="history-record-formers"
        @click="openMenu = openMenu === 'formers' ? '' : 'formers'"
      >{{ t('history.record.formerHosts', { n: formers.length }) }}</button>
      <button
        v-if="pickedTalk"
        type="button"
        class="hrv-chip on"
        data-testid="history-record-chip-current"
        :title="chipLabel(pickedTalk)"
        @click="picked = pickedTalk.id"
      >{{ chipLabel(pickedTalk) }}</button>
      <button
        v-if="talks.length"
        ref="talksBtn"
        type="button"
        class="hrv-chip hrv-more"
        data-testid="history-record-talks"
        @click="openMenu = openMenu === 'talks' ? '' : 'talks'"
      >{{ t('history.record.talks', { n: talks.length }) }}</button>
    </nav>
    <nav v-else-if="sessions.length > 1" class="hrv-chips" data-testid="history-record-chips">
      <button
        v-for="(s, i) in sessions"
        :key="s.id"
        type="button"
        class="hrv-chip"
        :class="{ on: s.id === current?.id }"
        :data-testid="`history-record-chip-${i}`"
        :title="chipLabel(s)"
        @click="picked = s.id"
      >{{ chipLabel(s) }}</button>
    </nav>
    <HistoryTalkPicker :open="openMenu === 'talks'" :anchor="talksBtn" :items="talkItems" :current="current?.id" filterable testid="history-talk-picker" @pick="pick" @close="openMenu = ''" />
    <HistoryTalkPicker :open="openMenu === 'formers'" :anchor="formersBtn" :items="formerItems" :current="current?.id" testid="history-former-picker" @pick="pick" @close="openMenu = ''" />
    <ChatPane
      v-if="current"
      :key="current.id"
      class="hrv-pane"
      :session="current"
      source="record"
      :record-main="isMain"
      :record-archive-id="memberOf(current.id)?.archiveId"
      @deleted="emit('deleted')"
    />
    <p v-else class="hrv-empty" data-testid="history-record-empty">{{ t('history.record.noConversation') }}</p>
  </section>
</template>

<style scoped>
.hrv { display: flex; flex-direction: column; flex: 1 1 auto; height: 100%; min-height: 0; min-width: 0; }
.hrv-chips { display: flex; gap: 6px; flex-wrap: wrap; padding: 8px 14px 0; }
.hrv-chip { max-width: 22em; padding: 3px 10px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-soft); font-size: 12px; cursor: pointer; }
.hrv-more::after { content: ''; display: inline-block; margin-left: 6px; vertical-align: 2px; border: 4px solid transparent; border-top-color: currentColor; border-bottom-width: 0; }
.hrv-chip.on { border-color: var(--azure); color: var(--azure-strong); background: var(--paper-3); }
.hrv-pane { flex: 1 1 auto; min-height: 0; }
.hrv-empty { margin: 48px 24px; text-align: center; color: var(--ink-faint); font-size: 13px; }
</style>
