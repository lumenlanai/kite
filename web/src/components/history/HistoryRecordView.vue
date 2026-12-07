<script setup lang="ts">
// 历史会话的「对话」页签：只读的对话记录。多于一个对话时上面一行切换条，默认选主对话；
// 正文与进行中的对话是同一个组件（ChatPane source=record），原来输入框的位置是记录栏。
// 对话清单来自这场会话的记录（成员、各自的归档编号），记录读不到时退回左栏已带下的会话。
import { computed, ref, watch } from 'vue'
import ChatPane from '../chat/ChatPane.vue'
import { getTaskRecord, type TaskMemberView } from '../../api/tasks'
import { useFleetStore } from '../../stores/fleet'
import type { WorkGroup } from '../../stores/agentWork'
import { agentWorkLabel } from '../../stores/agentWork'
import { t } from '../../i18n'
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
      members.value = (rec.members ?? []).filter((m) => !m.removed).sort((a, b) => a.startedAt.localeCompare(b.startedAt))
      // 记录里的对话多半早已结束，不在已加载的会话列表里：按编号补取。
      void fleet.ensureSessions(members.value.map((m) => m.sessionId)).catch(() => {})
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

function chipLabel(s: Session): string {
  const m = memberOf(s.id)
  const name = (m?.lane ? m.title : m?.goal || m?.title) || agentWorkLabel(s)
  return s.id === mainId.value ? `${t('tasks.main.chip')} · ${name}` : name
}
</script>

<template>
  <section class="hrv" data-testid="history-record">
    <nav v-if="sessions.length > 1" class="hrv-chips" data-testid="history-record-chips">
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
.hrv-chip.on { border-color: var(--azure); color: var(--azure-strong); background: var(--paper-3); }
.hrv-pane { flex: 1 1 auto; min-height: 0; }
.hrv-empty { margin: 48px 24px; text-align: center; color: var(--ink-faint); font-size: 13px; }
</style>
