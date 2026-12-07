<script setup lang="ts">
// 行动记录（引入， 改版）：首屏只回答「这场行动干成了什么」——
// 起止与时长、结局、产出（按类收拢）、关键节点；各对话、完整时间线是次级信息，点开才看。
import { computed, ref } from 'vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import { splitSummaryPreview } from '../../util/summaryPreview'
import { removeTaskMemberNow, type TaskRecordView, type TaskMemberView } from '../../api/tasks'
import { t, locale, type MessageKey } from '../../i18n'

// light：轻量行动（还没有代号的会话）的记录——标题与状态已在页头，这里不再重复，也不挂「陪同」标签。
const props = defineProps<{ record: TaskRecordView; renamable?: boolean; light?: boolean }>()
// 用户把一个等机器上线才收起的对话「现在移除」了：上层重新取一次记录。
const emit = defineEmits<{ (e: 'member-removed'): void; (e: 'rename'): void; (e: 'view-talk', sessionId: string): void }>()

const members = computed<TaskMemberView[]>(() => [...(props.record.members ?? [])].sort((a, b) => a.startedAt.localeCompare(b.startedAt)))
function name(id: string) {
  const m = props.record.members?.find((s) => s.sessionId === id)
  return (m?.lane ? m.title : m?.goal || m?.title) || t('tasks.record.unknownConversation')
}
function date(value?: string) { return value ? new Date(value).toLocaleString(locale.value) : '' }
// 起止时间：两头都有写「起 – 止」，只有一头就只写那一头，都没有就整段不显示（不留孤零零的「–」）。
const range = computed(() => [date(props.record.createdAt), date(props.record.endedAt)].filter(Boolean).join(' – '))
function clock(value?: string) {
  if (!value) return ''
  const d = new Date(value)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleString(locale.value, { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
}
const duration = computed(() => {
  const { createdAt, endedAt } = props.record
  if (!createdAt || !endedAt) return ''
  const ms = new Date(endedAt).getTime() - new Date(createdAt).getTime()
  if (!(ms > 0)) return ''
  const m = Math.round(ms / 60000)
  return m < 60 ? t('tasks.record.minutes', { n: m }) : t('tasks.record.hours', { h: Math.floor(m / 60), m: m % 60 })
})
const sep = computed(() => (locale.value === 'zh' ? '、' : ', '))
const machines = computed(() => [...new Set(members.value.map((m) => m.machineName).filter(Boolean))].join(sep.value))

const reason = computed(() => props.record.endReason === 'sessions_ended' ? t('tasks.end.sessionsEnded') : ['done', 'abandoned', 'changed_course', 'other'].includes(props.record.endReason || '') ? t(`tasks.end.reason.${props.record.endReason}` as MessageKey) : '')
// 收尾记录只在首屏放第一段，其余点开看。
const summaryParts = computed(() => splitSummaryPreview(props.record.summary ?? ''))
const summaryOpen = ref(false)

// 产出按类收拢：版本、合并请求、链接、文件。
const OUTPUT_ORDER = ['version', 'pr', 'link', 'path'] as const
const outputGroups = computed(() => {
  const outs = props.record.outputs ?? []
  const known = OUTPUT_ORDER.map((kind) => ({ kind, items: outs.filter((o) => o.kind === kind).map((o) => o.value) })).filter((g) => g.items.length)
  const other = outs.filter((o) => !(OUTPUT_ORDER as readonly string[]).includes(o.kind)).map((o) => o.value)
  return other.length ? [...known, { kind: 'other', items: other }] : known
})
function outputLabel(kind: string) {
  return t((['version', 'pr', 'link', 'path'].includes(kind) ? `tasks.record.out.${kind}` : 'tasks.record.out.other') as MessageKey)
}
function shortLink(v: string) { return v.replace(/^https?:\/\//, '') }
function isLink(v: string) { return /^https?:\/\//.test(v) }

// 关键节点：只放里程碑级的事——开始、派出（相隔不到 10 分钟的并成一批）、交接、产出出现、结束。
interface Moment { at: string; text: string; kind: 'start' | 'dispatch' | 'handoff' | 'output' | 'end' }
const BATCH_MS = 10 * 60 * 1000
const moments = computed<Moment[]>(() => {
  const rows: Moment[] = []
  if (props.record.createdAt && props.record.status !== 'draft') rows.push({ at: props.record.createdAt, kind: 'start', text: t('tasks.record.begin') })
  const dispatched = members.value.filter((m) => m.role === 'member')
  let batch: TaskMemberView[] = []
  const flush = () => {
    if (!batch.length) return
    const first = batch[0]!
    rows.push({
      at: first.startedAt,
      kind: 'dispatch',
      text: batch.length === 1 ? t('tasks.record.dispatchedOne', { goal: name(first.sessionId) }) : t('tasks.record.dispatchedBatch', { n: batch.length }),
    })
    batch = []
  }
  for (const m of dispatched) {
    const last = batch.at(-1)
    if (last && new Date(m.startedAt).getTime() - new Date(last.startedAt).getTime() > BATCH_MS) flush()
    batch.push(m)
  }
  flush()
  for (const h of props.record.handoffs ?? []) {
    rows.push({ at: h.at, kind: 'handoff', text: t(h.by === 'agent' ? 'tasks.record.handoffAgent' : 'tasks.record.handoffUser', { to: name(h.toSessionId) }) })
  }
  // 产出出现在哪个对话的最后进展里，就记在那一刻；同一项只记第一次。
  const claimed = new Set<string>()
  const values = (props.record.outputs ?? []).map((o) => o.value)
  const notices = members.value.filter((m) => m.lastNotice?.text).sort((a, b) => a.lastNotice!.at.localeCompare(b.lastNotice!.at))
  for (const m of notices) {
    const found = values.filter((v) => !claimed.has(v) && m.lastNotice!.text.includes(v))
    if (!found.length) continue
    found.forEach((v) => claimed.add(v))
    const shown = found.slice(0, 3).map((v) => (isLink(v) ? shortLink(v) : v)).join(sep.value)
    rows.push({ at: m.lastNotice!.at, kind: 'output', text: found.length > 3 ? t('tasks.record.outputsMore', { list: shown, n: found.length }) : t('tasks.record.outputsAppeared', { list: shown }) })
  }
  if (props.record.endedAt) rows.push({ at: props.record.endedAt, kind: 'end', text: reason.value ? `${t('tasks.end.actionEnded')} · ${reason.value}` : t('tasks.end.actionEnded') })
  return rows.sort((a, b) => a.at.localeCompare(b.at))
})

// 完整时间线（次级）：每个对话的派出、进展、结束都在。
const timeline = computed(() => {
  const rows: { at: string; text: string; detail?: string }[] = []
  if (props.record.createdAt) rows.push({ at: props.record.createdAt, text: props.record.title })
  for (const m of props.record.members || []) {
    rows.push({ at: m.startedAt, text: t('tasks.record.dispatched', { goal: name(m.sessionId), where: [m.machineName, m.agent].filter(Boolean).join(' · ') }) })
    if (m.lastNotice) rows.push({ at: m.lastNotice.at, text: name(m.sessionId), detail: m.lastNotice.text })
    if (m.endedAt) rows.push({ at: m.endedAt, text: t('tasks.record.ended', { goal: name(m.sessionId) }) })
  }
  for (const h of props.record.handoffs ?? []) rows.push({ at: h.at, text: t(h.by === 'agent' ? 'tasks.record.handoffAgent' : 'tasks.record.handoffUser', { to: name(h.toSessionId) }), detail: h.brief })
  if (props.record.endedAt) rows.push({ at: props.record.endedAt, text: t('tasks.end.actionEnded') })
  return rows.sort((a, b) => a.at.localeCompare(b.at))
})

// 次级详情默认收起。
const open = ref<Record<'members' | 'timeline', boolean>>({ members: false, timeline: false })
function onToggle(key: keyof typeof open.value, e: Event) { open.value[key] = (e.target as HTMLDetailsElement).open }
const fullNotice = ref<Record<string, boolean>>({})

// 等机器上线的对话：说清等哪台；云鸢判为已结束、机器离线的可以不等，二次确认后现在移除。
function machineOf(m: TaskMemberView) { return m.machineName || t('tasks.end.thisMachine') }
const removing = ref<TaskMemberView>()
const removeBusy = ref(false)
const removeFailed = ref(false)
function askRemove(m: TaskMemberView) { removeFailed.value = false; removing.value = m }
async function confirmRemove() {
  const m = removing.value
  if (!m || removeBusy.value) return
  removeBusy.value = true; removeFailed.value = false
  try {
    await removeTaskMemberNow(props.record.id, m.sessionId)
    removing.value = undefined
    emit('member-removed')
  } catch (e) {
    // 已经不是「等机器」的状态了（别处刚收起或机器刚上线）：关掉弹框并刷新，不当成失败。
    if ((e as { code?: string }).code === 'not_removable') { removing.value = undefined; emit('member-removed') }
    else removeFailed.value = true
  } finally { removeBusy.value = false }
}
</script>

<template>
  <section class="persistent-record" data-testid="persistent-task-record">
    <header class="pr-head">
      <span v-if="!light" class="pr-kind" data-testid="task-record-kind">{{ t(record.status === 'ended' ? 'tasks.record.kind' : 'tasks.record.kindOpen') }}</span>
      <div v-if="!light" class="pr-titleline">
        <h1 :title="record.title">{{ record.title }}</h1>
        <button v-if="renamable" type="button" class="pr-rename" :title="t('actionCodename.rename.entryTitle')" data-testid="record-rename" @click="emit('rename')">{{ t('actionCodename.rename.entry') }}</button>
      </div>
      <p class="pr-facts" data-testid="task-record-facts">
        <span v-if="range">{{ range }}</span>
        <span v-if="duration">{{ duration }}</span>
        <span>{{ t('tasks.record.conversationCount', { n: members.length }) }}</span>
        <span v-if="machines">{{ machines }}</span>
        <span v-if="record.handoffs?.length">{{ t('tasks.record.handoffCount', { n: record.handoffs.length }) }}</span>
      </p>
    </header>

    <div class="record-scroll">
      <section class="pr-outcome" data-testid="task-record-outcome">
        <h2>{{ t('tasks.record.outcome') }}</h2>
        <p v-if="reason" class="pr-reason">{{ reason }}</p>
        <!-- 结束原因说明与收尾记录是 Markdown：和对话页用同一个渲染组件，标题、加粗、列表不以原始标记露出来。 -->
        <MarkdownRenderer v-if="record.endNote" class="pr-md" data-testid="task-record-note" :text="record.endNote" />
        <template v-if="summaryParts.first">
          <MarkdownRenderer class="pr-md pr-summary" data-testid="task-record-summary" :text="summaryParts.first" />
          <MarkdownRenderer v-if="summaryParts.more && summaryOpen" class="pr-md pr-summary" data-testid="task-record-summary-more" :text="summaryParts.more" />
          <button v-if="summaryParts.more" type="button" class="pr-link" @click="summaryOpen = !summaryOpen">
            {{ summaryOpen ? t('tasks.record.showLess') : t('tasks.record.showMore') }}
          </button>
        </template>
        <p v-if="!members.length" class="pr-muted" data-testid="task-record-no-members">{{ t(record.status === 'draft' ? 'tasks.record.noMembersDraft' : 'tasks.record.noMembers') }}</p>
        <p v-else-if="!reason && !record.endNote && !summaryParts.first" class="pr-muted">{{ t('tasks.end.noConclusion') }}</p>
      </section>

      <section v-if="outputGroups.length" class="pr-outputs" data-testid="task-record-outputs">
        <h2>{{ t('tasks.end.outputs') }}</h2>
        <dl>
          <template v-for="g in outputGroups" :key="g.kind">
            <dt>{{ outputLabel(g.kind) }}</dt>
            <dd>
              <template v-for="v in g.items" :key="v">
                <a v-if="isLink(v)" class="pr-chip pr-chip-link" :href="v" :title="v" target="_blank" rel="noopener noreferrer">{{ shortLink(v) }}</a>
                <span v-else class="pr-chip" :title="v">{{ v }}</span>
              </template>
            </dd>
          </template>
        </dl>
      </section>

      <section v-if="moments.length" class="pr-moments">
        <h2>{{ t('tasks.record.highlights') }}</h2>
        <ol data-testid="task-record-moments">
          <li v-for="(m, i) in moments" :key="i" :class="`k-${m.kind}`">
            <time :datetime="m.at">{{ clock(m.at) }}</time>
            <i class="pr-dot" aria-hidden="true"></i>
            <span>{{ m.text }}</span>
          </li>
        </ol>
      </section>

      <details v-if="members.length" class="pr-more" data-testid="task-record-members" @toggle="onToggle('members', $event)">
        <summary>{{ t('tasks.record.conversations', { n: members.length }) }}</summary>
        <div v-if="open.members" class="record-members">
          <article v-for="m in members" :key="m.sessionId">
            <h3 :title="name(m.sessionId)">{{ name(m.sessionId) }}</h3>
            <p class="pr-meta">
              {{ [m.machineName, m.agent].filter(Boolean).join(' · ') }} · {{ t(m.role === 'main' ? 'tasks.main.chip' : m.role === 'former' ? 'tasks.former.tag' : 'tasks.member.chip') }}
              · {{ t(m.removed ? 'tasks.end.removed' : m.running ? 'tasks.end.memberRunning' : m.endedAt ? 'tasks.end.memberEnded' : 'tasks.end.memberOffline') }}
              <template v-if="m.tidying"> · <span class="pr-tidying" data-testid="member-tidying">{{ t('tasks.end.tidying') }}</span></template>
              <template v-else-if="m.waitingOnline"> · <span class="pr-waiting-online" data-testid="member-waiting-online">{{ m.machineName ? t('tasks.end.waitingOnlineOn', { machine: m.machineName }) : t('tasks.end.waitingOnline') }}</span></template>
              <template v-else-if="m.notTidied"> · <span class="pr-not-tidied" data-testid="member-not-tidied">{{ t('tasks.end.notTidied') }}</span></template>
            </p>
            <p class="preserve pr-notice" :class="{ clamp: !fullNotice[m.sessionId] }">{{ m.lastNotice?.text || t('tasks.end.noConclusion') }}</p>
            <div class="pr-acts">
              <button v-if="(m.lastNotice?.text?.length ?? 0) > 80" type="button" class="pr-link" @click="fullNotice[m.sessionId] = !fullNotice[m.sessionId]">
                {{ fullNotice[m.sessionId] ? t('tasks.record.showLess') : t('tasks.record.showMore') }}
              </button>
              <button v-if="m.archiveId" type="button" class="pr-link" :data-testid="`member-view-talk-${m.sessionId}`" @click="emit('view-talk', m.sessionId)">{{ t('history.viewTalk') }}</button>
              <button v-if="m.removeNow" type="button" class="pr-link pr-remove-now" data-testid="member-remove-now" @click="askRemove(m)">{{ t('tasks.end.removeNow') }}</button>
            </div>
          </article>
        </div>
      </details>

      <details class="pr-more" data-testid="task-record-timeline" @toggle="onToggle('timeline', $event)">
        <summary>{{ t('tasks.record.fullTimeline') }}</summary>
        <ol v-if="open.timeline" class="pr-full" data-testid="companion-record-timeline">
          <li v-for="(row, i) in timeline" :key="i"><time>{{ date(row.at) }}</time><div>{{ row.text }}<p v-if="row.detail" class="preserve">{{ row.detail }}</p></div></li>
        </ol>
      </details>
    </div>
    <ConfirmDialog
      :open="!!removing"
      :title="t('tasks.end.removeNowTitle')"
      :message="removing ? t('tasks.end.removeNowMessage', { machine: machineOf(removing) }) : ''"
      :lines="[t('tasks.end.removeNowLine1'), t('tasks.end.removeNowLine2'), ...(removeFailed ? [t('tasks.end.removeNowFailed')] : [])]"
      :confirm-label="t('tasks.end.removeNow')"
      danger
      :busy="removeBusy"
      data-testid="remove-now-dialog"
      @confirm="confirmRemove"
      @cancel="removing = undefined"
    />
  </section>
</template>

<style scoped>
.persistent-record { display: flex; flex-direction: column; min-width: 0; min-height: 0; width: 100%; height: 100%; color: var(--ink); }
.pr-head { padding: 14px 20px 12px; border-bottom: 1px solid var(--line); min-width: 0; }
.pr-kind { display: inline-block; font-size: 11px; font-weight: 600; padding: 3px 6px; border-radius: 5px; color: var(--ink-2); background: color-mix(in srgb, var(--ink) 9%, transparent); }
.pr-titleline { display: flex; align-items: flex-start; gap: 10px; margin: 6px 0 4px; min-width: 0; }
.pr-rename { flex: none; margin-top: 2px; padding: 3px 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; transition: border-color .18s, color .18s; }
.pr-rename:hover { border-color: var(--azure); color: var(--azure); }
.pr-head h1 { flex: 0 1 auto; min-width: 0; font-size: 17px; font-weight: 600; line-height: 1.45; margin: 0; overflow-wrap: anywhere; text-wrap: balance; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.pr-facts { display: flex; flex-wrap: wrap; gap: 2px 0; margin: 0; font-size: 12.5px; color: var(--ink-2); }
.pr-facts span + span::before { content: '·'; margin: 0 6px; color: var(--ink-faint); }
.record-scroll { flex: 1 1 auto; min-height: 0; overflow: auto; padding: 16px 20px 28px; overflow-wrap: anywhere; }
.record-scroll > section { max-width: 920px; margin-bottom: 20px; }
h2 { font-size: 13px; font-weight: 600; color: var(--ink-2); margin: 0 0 8px; }
p { margin: 4px 0; line-height: 1.6; }
.preserve { white-space: pre-wrap; }
.pr-outcome { padding: 12px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); }
.pr-reason { font-size: 15px; font-weight: 600; margin-top: 0; }
.pr-summary { font-size: 13.5px; }
.pr-md { margin: 6px 0; min-width: 0; overflow-wrap: anywhere; }
.pr-muted { color: var(--ink-2); font-size: 13.5px; }
.pr-link { font: inherit; font-size: 12.5px; color: var(--azure); background: none; border: 0; padding: 2px 0; cursor: pointer; text-decoration: none; }
.pr-outputs dl { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 8px 14px; margin: 0; align-items: baseline; }
.pr-outputs dt { font-size: 12.5px; color: var(--ink-2); }
.pr-outputs dd { margin: 0; display: flex; flex-wrap: wrap; gap: 6px; min-width: 0; }
.pr-chip { display: inline-block; max-width: 100%; padding: 2px 8px; border-radius: 6px; font-size: 12.5px; line-height: 1.6; background: var(--paper-3); color: var(--ink); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; font-variant-numeric: tabular-nums; }
.pr-chip-link { max-width: min(360px, 100%); color: var(--azure); text-decoration: none; }
.pr-moments ol { list-style: none; margin: 0; padding: 0; }
.pr-moments li { display: grid; grid-template-columns: 96px 14px minmax(0, 1fr); gap: 0 10px; position: relative; padding-bottom: 10px; font-size: 13.5px; line-height: 1.5; }
.pr-moments li::before { content: ''; position: absolute; left: calc(96px + 10px + 6px); top: 14px; bottom: -2px; border-left: 1px solid var(--line); }
.pr-moments li:last-child::before { display: none; }
.pr-moments time { font-size: 12px; color: var(--ink-faint); text-align: right; padding-top: 1px; font-variant-numeric: tabular-nums; }
.pr-dot { width: 9px; height: 9px; margin: 5px 0 0 2px; border-radius: 50%; background: var(--paper-2); border: 2px solid var(--ink-faint); position: relative; z-index: 1; }
.k-start .pr-dot, .k-handoff .pr-dot { border-color: var(--azure); background: var(--azure); }
.k-output .pr-dot { border-color: var(--teal); background: var(--teal); }
.k-end .pr-dot { border-color: var(--ink-2); background: var(--ink-2); }
.pr-more { max-width: 920px; border-top: 1px solid var(--line); }
.pr-more:last-child { border-bottom: 1px solid var(--line); }
.pr-more > summary { cursor: pointer; padding: 10px 2px; font-size: 13.5px; font-weight: 600; color: var(--ink); list-style-position: inside; }
.pr-more[open] > summary { color: var(--ink-2); }
.record-members { display: grid; gap: 8px; padding-bottom: 12px; }
article { padding: 10px 12px; border: 1px solid var(--line); border-radius: 8px; min-width: 0; }
article h3 { font-size: 13.5px; font-weight: 600; margin: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.pr-meta { font-size: 12px; color: var(--ink-2); margin: 2px 0 4px; }
.pr-not-tidied { color: var(--gold-ink); font-weight: 600; }
.pr-tidying, .pr-waiting-online { color: var(--azure-ink); font-weight: 600; }
.pr-notice { font-size: 13px; margin: 0; }
.pr-notice.clamp { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.pr-acts { display: flex; gap: 14px; }
.pr-acts:empty { display: none; }
.pr-full { padding: 0 0 12px; margin: 0; list-style: none; }
.pr-full li { display: grid; grid-template-columns: 150px minmax(0, 1fr); gap: 12px; padding: 10px 0; border-bottom: 1px solid var(--line); font-size: 13px; }
.pr-full li:last-child { border-bottom: 0; }
.pr-full time { color: var(--ink-2); font-size: 12px; }
@media (max-width: 600px) {
  .pr-head { padding: 12px 14px 10px; }
  .record-scroll { padding: 14px; }
  .pr-outputs dl { grid-template-columns: minmax(0, 1fr); gap: 4px; }
  .pr-outputs dd { margin-bottom: 6px; }
  .pr-moments li { grid-template-columns: 78px 14px minmax(0, 1fr); }
  .pr-moments li::before { left: calc(78px + 10px + 6px); }
  .pr-full li { grid-template-columns: 1fr; gap: 4px; }
}
</style>
