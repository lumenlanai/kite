<script setup lang="ts">
// 已结束的陪同行动：在「历史」里选中它，右栏是这场行动的记录——
// 前后多久、谁主持过、派出了哪些对话、每个做到了哪、什么时候交接过。
// 终端是次要的：点某个对话才看它最后的画面（可恢复的给「恢复会话」）。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import PersistentTaskRecord from './PersistentTaskRecord.vue'
import ActionRenameDialog from './ActionRenameDialog.vue'
import LoadFailed from '../ui/LoadFailed.vue'
import type { TaskRecordView } from '../../api/tasks'
import TerminalView from '../TerminalView.vue'
import { useAgentWorkStore, agentWorkLabel, isPlainSession, type WorkGroup } from '../../stores/agentWork'
import { useFleetStore } from '../../stores/fleet'
import { useSessionActions } from '../../composables/useSessionActions'
import { getTaskRecord, TaskApiError, type TaskHandoffView } from '../../api/tasks'
import { sessionTreeLabel } from '../../util/format'
import { t, locale } from '../../i18n'
import type { Session } from '../../wire/view'

// light：轻量行动（还没有代号的会话）的记录——标题与状态已在页头，这里不再重复，也不用「陪同 / 主对话」的说法。
const props = defineProps<{ groupKey: string; light?: boolean }>()
const emit = defineEmits<{ 'view-talk': [sessionId: string] }>()
const store = useAgentWorkStore()
const fleet = useFleetStore()
const actions = useSessionActions()

const group = computed<WorkGroup | undefined>(() => store.groups.find((g) => g.key === props.groupKey))
// 单纯会话的失败提示只说「会话」，不称「行动」。
const plain = computed(() => !!group.value && isPlainSession(group.value))
const record = ref<TaskRecordView>()
// 读不到分两种：服务端回 404（记录不在当前账号名下，多半是别的账号发起的会话）重试永远一样，只如实说明；其余（网络、服务暂不可用）给重试。
const loadError = ref<'' | 'unavailable' | 'failed'>('')
const renaming = ref(false)
const renamable = computed(() => !!group.value?.taskId && !group.value.codename)
const reload = ref(0)
const handoffs = ref<TaskHandoffView[]>([])
const openId = ref('')
const openBrief = ref(-1)

// 收起轮询的计时器与起点（须在下面的 watch 之前声明：它 immediate 触发时就会用到）。
let tidyTimer: ReturnType<typeof setTimeout> | undefined
let tidyStarted = 0

// 🔴 多源按值比：机群快照一到分组就重算，若这里返回一个新数组，Vue 每次都当「变了」，
// 记录页清空重挂、成员动态从第一页重翻——已结束的记录页因此不停刷新（生产实撞 15 秒 4 轮）。
watch(
  [() => group.value?.taskId, reload],
  async ([id], _, onCleanup) => {
    let stale = false
    onCleanup(() => { stale = true })
    record.value = undefined
    stopTidyPoll() // 换了一条行动：收起轮询的预算重新算
    loadError.value = ''
    handoffs.value = []
    openId.value = ''
    openBrief.value = -1
    if (!id) return
    try {
      const result = await getTaskRecord(id)
      if (stale) return
      record.value = result
      handoffs.value = result.handoffs
      // 记录里的成员对话多半早已结束，不在已加载的会话列表里：按编号补取，点开才有终端可看。
      void fleet.ensureSessions((result.members ?? []).map((m) => m.sessionId)).catch(() => {})
    } catch (e) {
      if (!stale) loadError.value = e instanceof TaskApiError && e.status === 404 ? 'unavailable' : 'failed'
    }
  },
  { immediate: true },
)

// 结束行动后，勾选的对话在后台收起：记录页不用手动刷新，收起期间每 2 秒静默取一次，直到没有「正在收起」的成员
// （最多 3 分钟，之后收起不再进行，剩下的是没收掉或在等机器上线）。只在成员状态变了时才换记录，页面不会闪。
const TIDY_POLL_MS = 2000
const TIDY_POLL_MAX_MS = 180_000
function tidyFingerprint(r?: TaskRecordView): string {
  return (r?.members ?? []).map((m) => `${m.sessionId}:${m.removed ? 'r' : ''}${m.tidying ? 't' : ''}${m.waitingOnline ? 'w' : ''}${m.removeNow ? 'x' : ''}${m.notTidied ? 'n' : ''}`).join('|')
}
function stopTidyPoll() { if (tidyTimer) clearTimeout(tidyTimer); tidyTimer = undefined; tidyStarted = 0 }
function scheduleTidyPoll() {
  const id = group.value?.taskId
  if (!id || !record.value?.members?.some((m) => m.tidying)) { stopTidyPoll(); return }
  if (!tidyStarted) tidyStarted = Date.now()
  if (Date.now() - tidyStarted > TIDY_POLL_MAX_MS) { stopTidyPoll(); return }
  if (tidyTimer) clearTimeout(tidyTimer)
  tidyTimer = setTimeout(async () => {
    tidyTimer = undefined
    // 标签页在后台时不取（也不耗预算），回到前台再继续。
    if (typeof document !== 'undefined' && document.hidden) { tidyStarted += TIDY_POLL_MS; scheduleTidyPoll(); return }
    try {
      const next = await getTaskRecord(id)
      if (group.value?.taskId === id && tidyFingerprint(next) !== tidyFingerprint(record.value)) {
        record.value = next
        handoffs.value = next.handoffs
      }
    } catch { /* 下一轮再试 */ }
    scheduleTidyPoll()
  }, TIDY_POLL_MS)
}
watch(record, scheduleTidyPoll)
// 用户在记录页里「现在移除」了一个对话：静默重取一次，页面不重挂（展开着的成员列表不会收回去）。
async function refreshRecord() {
  const id = group.value?.taskId
  if (!id) return
  try {
    const next = await getTaskRecord(id)
    if (group.value?.taskId === id) { record.value = next; handoffs.value = next.handoffs }
  } catch { reload.value++ }
}
onBeforeUnmount(stopTidyPoll)

const all = computed(() => group.value?.sessions ?? [])
const startAt = computed(() => all.value.map((s) => s.startedAt).sort()[0] ?? '')
const endAt = computed(() => all.value.map((s) => s.endedAt ?? s.updatedAt).sort().at(-1) ?? '')
const mains = computed(() => {
  const g = group.value
  if (!g) return [] as Session[]
  return [...g.former, ...(g.main ? [g.main] : [])].sort((a, b) => (a.startedAt < b.startedAt ? -1 : 1))
})
const members = computed(() => [...(group.value?.members ?? [])].sort((a, b) => (a.startedAt < b.startedAt ? -1 : 1)))
const machines = computed(() => [...new Set(all.value.map((s) => fleet.machineLabel(s.machineId)))].join('、'))

function fmtTime(v?: string): string {
  if (!v) return ''
  const d = new Date(v)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleString(locale.value, { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
}
// 起止时间：两头都有写「起 – 止」，只有一头就只写那一头，都没有就整段不显示。
const timeRange = computed(() => [fmtTime(startAt.value), fmtTime(endAt.value)].filter(Boolean).join(' – '))
const facts = computed(() => [
  timeRange.value,
  fmtDuration(startAt.value, endAt.value),
  props.light ? t('tasks.record.conversationCount', { n: all.value.length }) : t('tasks.record.summary', { mains: mains.value.length, members: members.value.length }),
  handoffs.value.length ? t('tasks.record.handoffCount', { n: handoffs.value.length }) : '',
  machines.value,
].filter(Boolean))
function fmtDuration(from?: string, to?: string): string {
  if (!from || !to) return ''
  const ms = new Date(to).getTime() - new Date(from).getTime()
  if (!(ms > 0)) return ''
  const m = Math.round(ms / 60000)
  if (m < 60) return t('tasks.record.minutes', { n: m })
  const h = Math.floor(m / 60)
  return t('tasks.record.hours', { h, m: m % 60 })
}
function nameOf(id: string): string {
  const s = all.value.find((x) => x.id === id)
  if (!s) return t('tasks.record.unknownConversation')
  return mains.value.some((x) => x.id === id) ? `${s.agent} · ${fleet.machineLabel(s.machineId)}` : agentWorkLabel(s)
}

interface Row {
  at: string
  kind: 'start' | 'dispatch' | 'done' | 'ended' | 'handoff' | 'finish'
  text: string
  detail?: string
  sessionId?: string
  handoffIndex?: number
}
const timeline = computed<Row[]>(() => {
  const rows: Row[] = []
  const first = mains.value[0]
  if (first) rows.push({ at: first.startedAt, kind: 'start', text: t('tasks.record.started', { who: nameOf(first.id) }), sessionId: first.id })
  for (const s of members.value) {
    rows.push({ at: s.startedAt, kind: 'dispatch', text: t('tasks.record.dispatched', { goal: agentWorkLabel(s), where: `${fleet.machineLabel(s.machineId)} · ${s.agent}` }), sessionId: s.id })
    const end = s.endedAt ?? s.updatedAt
    if (s.lastNotice?.kind === 'done') rows.push({ at: s.lastNotice.at, kind: 'done', text: t('tasks.record.done', { goal: agentWorkLabel(s) }), detail: s.lastNotice.text, sessionId: s.id })
    else if (s.endedAt) rows.push({ at: end, kind: 'ended', text: t('tasks.record.ended', { goal: agentWorkLabel(s) }), detail: s.lastNotice?.text, sessionId: s.id })
  }
  handoffs.value.forEach((h, i) =>
    rows.push({
      at: h.at,
      kind: 'handoff',
      text: t(h.by === 'agent' ? 'tasks.record.handoffAgent' : 'tasks.record.handoffUser', { to: nameOf(h.toSessionId) }),
      detail: t(h.briefSource === 'self' ? 'tasks.record.briefSelf' : 'tasks.record.briefRelay'),
      handoffIndex: i,
    }),
  )
  if (endAt.value) rows.push({ at: endAt.value, kind: 'finish', text: t('tasks.record.finished') })
  return rows.sort((a, b) => (a.at < b.at ? -1 : a.at > b.at ? 1 : 0))
})

const openSession = computed(() => all.value.find((s) => s.id === openId.value))
function toggleOpen(id?: string) {
  if (!id) return
  openId.value = openId.value === id ? '' : id
  if (openId.value) fleet.selectSession(openId.value)
}
</script>

<template>
  <LoadFailed v-if="loadError === 'unavailable'" :message="t(plain ? 'actionNav.session.recordUnavailable' : 'tasks.end.recordUnavailable')" testid="task-record-unavailable" />
  <LoadFailed v-else-if="loadError" :message="t(plain ? 'actionNav.session.recordError' : 'tasks.end.recordError')" :retry-label="t('tasks.end.retry')" testid="task-record-failed" @retry="reload++" />
  <!-- 对话全被移除的行动，记录接口可能不带成员：照样按记录画，不落回按会话拼的旧版。 -->
  <PersistentTaskRecord v-else-if="record && (record.members || !all.length)" :record="record" :renamable="renamable" :light="light" @member-removed="refreshRecord" @rename="renaming = true" @view-talk="(id: string) => emit('view-talk', id)" />
  <section v-else-if="group" class="ctr" data-testid="companion-record">
    <header class="ctr-head">
      <div v-if="!light" class="ctr-line">
        <span class="ctr-kind">{{ t('tasks.record.kind') }}</span>
        <h1 :title="group.name">{{ group.name }}</h1>
        <button v-if="renamable" type="button" class="ctr-rename" :title="t('actionCodename.rename.entryTitle')" data-testid="record-rename" @click="renaming = true">{{ t('actionCodename.rename.entry') }}</button>
      </div>
      <div class="ctr-facts">
        <span v-for="(f, i) in facts" :key="i">{{ i ? '· ' : '' }}{{ f }}</span>
      </div>
    </header>

    <div class="ctr-body">
      <ol class="ctr-tl" data-testid="companion-record-timeline">
        <li v-for="(r, i) in timeline" :key="i" class="ctr-ev" :class="`k-${r.kind}`">
          <span class="ctr-at">{{ fmtTime(r.at) }}</span>
          <span class="ctr-dot" aria-hidden="true"></span>
          <div class="ctr-ev-main">
            <div class="ctr-ev-text">{{ r.text }}</div>
            <div v-if="r.detail" class="ctr-ev-detail">{{ r.detail }}</div>
            <div class="ctr-ev-acts">
              <button v-if="r.sessionId && r.kind !== 'finish'" type="button" class="ctr-link" @click="toggleOpen(r.sessionId)">
                {{ openId === r.sessionId ? t('tasks.record.hideScreen') : t('tasks.record.showScreen') }}
              </button>
              <button
                v-if="r.handoffIndex !== undefined && handoffs[r.handoffIndex]?.brief"
                type="button"
                class="ctr-link"
                @click="openBrief = openBrief === r.handoffIndex ? -1 : r.handoffIndex"
              >
                {{ openBrief === r.handoffIndex ? t('tasks.record.hideBrief') : t('tasks.record.showBrief') }}
              </button>
            </div>
            <pre v-if="r.handoffIndex !== undefined && openBrief === r.handoffIndex" class="ctr-brief">{{ handoffs[r.handoffIndex]?.brief }}</pre>
            <div v-if="r.sessionId && openId === r.sessionId && openSession" class="ctr-screen">
              <div class="ctr-screen-bar">
                <span>{{ mains.some((m) => m.id === openSession!.id) ? sessionTreeLabel(openSession) : agentWorkLabel(openSession) }} · {{ t('tasks.endedNote') }}</span>
                <button
                  v-if="actions.canResume(openSession)"
                  type="button"
                  class="ctr-resume"
                  @click="actions.resume(openSession)"
                >{{ t('session.resume.action') }}</button>
              </div>
              <div class="ctr-term"><TerminalView :key="openSession.id" :session-id="openSession.id" /></div>
            </div>
          </div>
        </li>
      </ol>
    </div>
  </section>
  <ActionRenameDialog
    v-if="renaming && group?.taskId"
    :task-id="group.taskId"
    :current="group.name"
    :has-codename="!!group.codename"
    :revision="group.dossierRev"
    @close="renaming = false"
    @renamed="renaming = false; store.refreshRecords(); reload++"
  />
</template>

<style scoped>
.ctr {
  display: flex;
  flex-direction: column;
  flex: 1 1 auto;
  align-self: stretch;
  width: 100%;
  min-width: 0;
  min-height: 0;
}
.ctr-head {
  padding: 14px 18px 12px;
  border-bottom: 1px solid var(--line);
}
.ctr-line {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.ctr-kind {
  flex: none;
  font-size: 11px;
  font-weight: 600;
  padding: 3px 6px;
  border-radius: 5px;
  color: var(--ink-2);
  background: color-mix(in srgb, var(--ink) 9%, transparent);
}
.ctr-line h1 {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ctr-rename { flex: none; padding: 3px 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; transition: border-color .18s, color .18s; }
.ctr-rename:hover { border-color: var(--azure); color: var(--azure); }
.ctr-facts {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 6px;
  margin-top: 6px;
  font-size: 12.5px;
  color: var(--ink-2);
}
.ctr-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  padding: 16px 18px 24px;
}
.ctr-tl {
  list-style: none;
  margin: 0;
  padding: 0;
  max-width: 920px;
}
.ctr-ev {
  display: grid;
  grid-template-columns: 92px 14px minmax(0, 1fr);
  gap: 0 10px;
  position: relative;
  padding-bottom: 14px;
}
.ctr-ev::before {
  content: '';
  position: absolute;
  left: calc(92px + 10px + 6px);
  top: 14px;
  bottom: -2px;
  border-left: 1px solid var(--line);
}
.ctr-ev:last-child::before {
  display: none;
}
.ctr-at {
  font-size: 12px;
  color: var(--ink-faint);
  font-variant-numeric: tabular-nums;
  padding-top: 1px;
  text-align: right;
}
.ctr-dot {
  width: 9px;
  height: 9px;
  margin: 4px 0 0 2px;
  border-radius: 50%;
  background: var(--paper-2);
  border: 2px solid var(--ink-faint);
  position: relative;
  z-index: 1;
}
.k-start .ctr-dot,
.k-handoff .ctr-dot {
  border-color: var(--azure);
  background: var(--azure);
}
.k-done .ctr-dot {
  border-color: var(--teal);
  background: var(--teal);
}
.k-finish .ctr-dot {
  border-color: var(--ink-2);
  background: var(--ink-2);
}
.ctr-ev-main {
  min-width: 0;
}
.ctr-ev-text {
  font-size: 13.5px;
  color: var(--ink);
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.k-handoff .ctr-ev-text {
  font-weight: 600;
}
.ctr-ev-detail {
  margin-top: 2px;
  font-size: 12.5px;
  color: var(--ink-2);
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.ctr-ev-acts {
  display: flex;
  gap: 12px;
}
.ctr-link {
  font: inherit;
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: 0;
  padding: 2px 0;
  cursor: pointer;
}
.ctr-brief {
  margin: 6px 0 0;
  padding: 10px 12px;
  font: inherit;
  font-size: 12.5px;
  line-height: 1.6;
  white-space: pre-wrap;
  color: var(--ink);
  background: var(--paper-3);
  border-radius: 8px;
  max-height: 280px;
  overflow-y: auto;
}
.ctr-screen {
  margin-top: 8px;
  border: 1px solid var(--line);
  border-radius: 10px;
  overflow: hidden;
}
.ctr-screen-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 6px 10px;
  font-size: 12px;
  color: var(--ink-2);
  background: var(--paper-3);
}
.ctr-resume {
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  padding: 4px 10px;
  border-radius: 6px;
  border: 1px solid var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  cursor: pointer;
}
.ctr-term {
  height: 320px;
  display: flex;
}
.ctr-term > :deep(*) {
  flex: 1 1 auto;
  min-width: 0;
}
</style>
