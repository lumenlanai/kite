<script setup lang="ts">
// 群聊页（在「会话」页右侧主区打开，和终端、会话同一个位置）。预览：假数据，不接后端。
// 左：消息流 + 输入框（你发的靠右、气泡与对话页里你的消息一致；成员靠左，头像是它自己智能体的标识）。
//   版式与对话页同一套：主栏量宽，对话栏宽度与左右留白取 chat/chatColumn.ts，页头、消息、输入框都排在这一栏里。
// 右：成员 / 本话题 / 群文件 / 往期话题。右栏与对话页右栏同宽、同一份收起记忆（styles/convFrame.css、useAsideState）。提示一律浮层；新建与编辑一律弹框；会变长的列表只在自己的区域内滚动。
import './groupsTone.css'
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { dismissToast, toast as rawToast, useToasts } from '../../composables/useToast'
import type { ToastAction, ToastItem } from '../../composables/useToast'
import GroupModal from './GroupModal.vue'
import FilePreviewModal from '../FilePreviewModal.vue'
import { downloadGroupFile, registerMockGroupFile, type GroupFileRef } from '../../api/groupFiles'
import GroupAvatar from './GroupAvatar.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import { candidateProjects, candidateSessions, minutesSample, type GroupMember, type GroupMessage, type GroupSummary } from './groupsMock'
import { savePlanPreview } from './plansPreview'
import ChevronIcon from '../icons/ChevronIcon.vue'
import { useChatColumn } from '../chat/chatColumn'
import { useAsideState } from '../../composables/useAsideState'
import '../../styles/convFrame.css'
import { blankDraft, memberRing, newMemberLook, uniqueMemberName, type MemberPick } from './groupsPreview'

const props = defineProps<{ group: GroupSummary }>()
const g = (key: string, p?: TParams) => t(key as MessageKey, p)
const router = useRouter()

// 本页的结果提示一次只留一条：新的一条出现前先收起上一条，避免两条叠在同一位置互相压住。
const toastItems = useToasts().items
function toast(message: string, ttlMs = 4000, kind: ToastItem['kind'] = 'info', action?: ToastAction) {
  for (const it of [...toastItems.value]) dismissToast(it.id)
  rawToast(message, ttlMs, kind, action)
}
const toastSuccess = (message: string) => toast(message, 3500, 'success')

const group = computed(() => props.group)
function memberOf(id: string): GroupMember | undefined {
  return group.value.members.find((m) => m.memberId === id)
}
function who(id: string): string {
  return id === 'owner' ? g('groups.msg.you') : memberOf(id)?.name ?? ''
}
const topicState = computed(() => group.value.topic?.state ?? 'ended')
const statePill = computed(() => {
  const tp = group.value.topic
  if (!tp) return { text: g('groups.head.noTopic'), cls: 'idle' }
  if (tp.state === 'paused') return { text: g(tp.pauseReason === 'budget' ? 'groups.state.pausedBudget' : tp.pauseReason === 'rounds' ? 'groups.state.pausedRounds' : 'groups.state.paused'), cls: 'paused' }
  if (tp.state === 'ending') return { text: g('groups.state.ending'), cls: 'ending' }
  if (tp.state === 'ended') return { text: g('groups.state.ended'), cls: 'ended' }
  return { text: g('groups.state.discussing'), cls: 'live' }
})
function money(v: number): string {
  return `$${v.toFixed(2)}`
}
function sysText(m: GroupMessage): string {
  const tp = group.value.topic
  switch (m.text) {
    case 'topicStart': return g('groups.sys.topicStart', { who: g('groups.msg.you'), topic: tp?.title ?? '' })
    case 'rounds': return g('groups.sys.rounds', { n: tp?.maxRounds ?? 0 })
    case 'pausedBudget': return g('groups.sys.pausedBudget', { limit: money(tp?.budgetUsd ?? 0) })
    case 'paused': return g('groups.sys.paused')
    case 'resumed': return g('groups.sys.resumed')
    case 'inviteAsk': return g('groups.sys.inviteAsk', { who: who(m.from), name: 'DeepSeek V4', role: '只算成本' })
    default: return m.text
  }
}
// 连续的「跳过」合成一行，不占多行。
type Row = { key: string; kind: 'msg'; m: GroupMessage } | { key: string; kind: 'skips'; names: string[] }
const rows = computed<Row[]>(() => {
  const out: Row[] = []
  for (const m of group.value.messages) {
    const last = out[out.length - 1]
    if (m.kind === 'skip') {
      if (last && last.kind === 'skips') last.names.push(who(m.from))
      else out.push({ key: `s${m.seq}`, kind: 'skips', names: [who(m.from)] })
    } else out.push({ key: `m${m.seq}`, kind: 'msg', m })
  }
  return out
})
// 你的消息里 @ 到的名字高亮（与对话页里你的消息同一种高亮）。
function segments(m: GroupMessage): { t: string; at: boolean }[] {
  const names = group.value.members.map((x) => `@${x.name}`)
  const out: { t: string; at: boolean }[] = []
  let rest = m.text
  while (rest) {
    let hit = -1
    let name = ''
    for (const n of names) {
      const i = rest.indexOf(n)
      if (i >= 0 && (hit < 0 || i < hit)) { hit = i; name = n }
    }
    if (hit < 0) { out.push({ t: rest, at: false }); break }
    if (hit > 0) out.push({ t: rest.slice(0, hit), at: false })
    out.push({ t: name, at: true })
    rest = rest.slice(hit + name.length)
  }
  return out
}

const flow = ref<HTMLElement | null>(null)
const mainEl = ref<HTMLElement | null>(null)
const { layout: colLayout, frame: colFrame } = useChatColumn(mainEl)
const { asideCollapsed, toggleAsideCollapsed } = useAsideState()
const asideEl = ref<HTMLElement | null>(null)
function onGutterWheel(e: WheelEvent) {
  const el = flow.value
  if (e.ctrlKey || !el) return
  const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaMode === 2 ? e.deltaY * el.clientHeight : e.deltaY
  if (!dy) return
  el.scrollTop += dy
  e.preventDefault()
}
// 收起态的 rail 上点某一节的图标 = 展开右栏并滚到那一节（与对话页 rail 上点页签图标同一种做法）。
async function openAsideAt(section: string) {
  if (asideCollapsed.value) toggleAsideCollapsed()
  await nextTick()
  asideEl.value?.querySelector<HTMLElement>(`[data-sec="${section}"]`)?.scrollIntoView({ block: 'start' })
}
async function scrollToEnd() {
  await nextTick()
  if (flow.value) flow.value.scrollTop = flow.value.scrollHeight
}
watch(() => props.group.groupId, () => void scrollToEnd())
onMounted(() => void scrollToEnd())

// ── 输入框：@ 与问全群 ──
const draft = ref('')
const mentioned = computed(() => group.value.members.filter((m) => draft.value.includes(`@${m.name}`)))
const composerHint = computed(() => {
  if (!draft.value.trim()) return ''
  if (mentioned.value.length) return g('groups.composer.hintAt', { names: mentioned.value.map((m) => m.name).join('、') })
  return g('groups.composer.hintAll', { n: group.value.members.length })
})
const overLimit = computed(() => draft.value.length > group.value.maxChars)
const placeholder = computed(() => {
  if (topicState.value === 'paused') return g('groups.composer.placeholderPaused')
  if (topicState.value === 'ending') return g('groups.composer.placeholderEnding')
  if (topicState.value === 'ended') return g('groups.composer.placeholderEnded')
  return g('groups.composer.placeholder')
})
// 正在写纪要与话题已结束都不能发言：成员不再收这个话题的消息。
const closed = computed(() => topicState.value === 'ending' || topicState.value === 'ended')
const atOpen = ref(false)
function insertAt(m: GroupMember) {
  draft.value = `${draft.value.replace(/@$/, '')}@${m.name} `
  atOpen.value = false
}
function onDraftInput() {
  atOpen.value = draft.value.endsWith('@')
}
function now(): string {
  const d = new Date()
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}
function push(m: Omit<GroupMessage, 'seq' | 'at'>) {
  const grp = group.value
  grp.messages.push({ ...m, seq: grp.messages.length + 1, at: now() } as GroupMessage)
  grp.lastText = m.kind === 'say' ? m.text : grp.lastText
  grp.latest = new Date().toISOString()
  void scrollToEnd()
}
function send() {
  if (!draft.value.trim() || closed.value) return
  const ids = mentioned.value.map((m) => m.memberId)
  push({ kind: 'say', from: 'owner', text: draft.value.trim(), mentions: ids, toAll: !ids.length })
  if (topicState.value === 'discussing') {
    for (const m of group.value.members) if ((!ids.length || ids.includes(m.memberId)) && !m.state.startsWith('join')) m.state = m.offline ? 'queued' : 'thinking'
  }
  draft.value = ''
}

// ── 控场 ──
function togglePause() {
  const tp = group.value.topic
  if (!tp) return
  if (tp.state === 'paused') {
    tp.state = 'discussing'
    tp.pauseReason = ''
    push({ kind: 'system', from: 'owner', text: 'resumed' })
    for (const m of group.value.members) if (m.state === 'paused') m.state = 'read'
  } else {
    tp.state = 'paused'
    tp.pauseReason = 'owner'
    push({ kind: 'system', from: 'owner', text: 'paused' })
    for (const m of group.value.members) if (!m.state.startsWith('join')) m.state = 'paused'
  }
}
const menuFor = ref('')
// 成员「⋯」菜单：Esc 关闭（实现时换成产品的 AnchoredPopover，自带 Esc 与点外面关闭）。
function onMenuKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && menuFor.value) { e.stopPropagation(); menuFor.value = '' }
}
watch(menuFor, (v) => (v ? window.addEventListener('keydown', onMenuKey, true) : window.removeEventListener('keydown', onMenuKey, true)))
onBeforeUnmount(() => window.removeEventListener('keydown', onMenuKey, true))
const moderator = ref('')
function nominate(m: GroupMember) {
  push({ kind: 'system', from: 'owner', text: g('groups.sys.nominate', { who: g('groups.msg.you'), name: m.name }) })
  m.state = 'thinking'
  menuFor.value = ''
}
function makeModerator(m: GroupMember) {
  moderator.value = m.memberId
  menuFor.value = ''
  toastSuccess(g('groups.member.moderatorDone', { name: m.name }))
}
function toggleInvite(m: GroupMember) {
  m.canInvite = !m.canInvite
  menuFor.value = ''
  if (m.canInvite) toastSuccess(g('groups.member.inviteAllowed', { name: m.name }))
}
function retryJoin(m: GroupMember) {
  menuFor.value = ''
  m.state = 'joining'
  window.setTimeout(() => { if (m.state === 'joining') m.state = 'read' }, 1600)
}
// 成员胶囊跟着话题走：写纪要时只有执笔的那位显示「在写纪要」，其余不显示；话题结束后都不显示。入群中 / 没开起来任何时候都显示。
const writer = ref('gm_fable')
function memberPill(m: GroupMember): { text: string; cls: string } | null {
  if (m.state === 'joining') return { text: g('groups.member.joining'), cls: 'thinking' }
  if (m.state === 'joinFailed') return { text: g('groups.member.joinFailed'), cls: 'failed' }
  const st = topicState.value
  if (st === 'ending') return m.memberId === writer.value ? { text: g('groups.member.writingMinutes'), cls: 'thinking' } : null
  if (st === 'ended') return null
  if (st === 'paused') return { text: g('groups.member.paused'), cls: 'paused' }
  return { text: g(`groups.member.${m.state}`), cls: m.state }
}
function memberSub(m: GroupMember): { text: string; warn: boolean } {
  if (m.state === 'joining') return { text: g('groups.member.joiningSub', { machine: m.machine }), warn: false }
  if (m.state === 'joinFailed') return { text: g('groups.member.joinFailedSub', { machine: m.machine }), warn: true }
  if (m.offline && !closed.value) return { text: `${m.machine} · ${g('groups.member.offline')}`, warn: true }
  return { text: `${m.machine} · ${m.agent}`, warn: false }
}
const usagePct = computed(() => {
  const tp = group.value.topic
  return tp ? Math.min(100, Math.round((tp.usedUsd / tp.budgetUsd) * 100)) : 0
})

// ── 弹框 ──
const pickOpen = ref(false)
const topicOpen = ref(false)
const endOpen = ref(false)
const planOpen = ref(false)
const rulesOpen = ref(false)
const searchOpen = ref(false)
const filesOpen = ref(false)

const pick = ref<MemberPick>({ mode: 'new', drafts: [blankDraft()], picked: [], filter: '' })
const inGroup = (sid: string) => group.value.members.some((m) => m.sessionId === sid)
function openPick() {
  pick.value = { mode: 'new', drafts: [blankDraft()], picked: [], filter: '' }
  pickOpen.value = true
}
const pickCount = computed(() => (pick.value.mode === 'new' ? pick.value.drafts.filter((d) => d.machineId && d.agent).length : pick.value.picked.length))
function submitPick() {
  const grp = group.value
  pickOpen.value = false
  if (pick.value.mode === 'pick') {
    for (const sid of pick.value.picked) {
      const c = candidateSessions.find((x) => x.sessionId === sid)
      if (!c) continue
      grp.members.push({ memberId: `gm_${sid}`, sessionId: sid, name: c.title, machine: c.machine, agent: c.agent, vendor: c.vendor, state: 'read' })
      push({ kind: 'system', from: 'owner', text: g('groups.sys.joinedPlain', { name: c.title }) })
    }
    toastSuccess(g('groups.pick.done', { n: pick.value.picked.length }))
    return
  }
  const ready = pick.value.drafts.filter((d) => d.machineId && d.agent)
  for (const [i, d] of ready.entries()) {
    const look = newMemberLook(d.machineId, d.agent)
    const name = uniqueMemberName(`${d.agent} · ${look.machine}`, grp.members.map((x) => x.name))
    const m: GroupMember = { memberId: `gm_new_${Date.now()}_${i}`, sessionId: '', name, machine: look.machine, agent: d.agent, vendor: look.vendor, state: 'joining', role: d.role.trim() || undefined }
    grp.members.push(m)
    window.setTimeout(() => {
      const live = grp.members.find((x) => x.memberId === m.memberId)
      if (!live || live.state !== 'joining') return
      live.state = 'thinking'
      push({ kind: 'system', from: 'owner', text: live.role ? g('groups.sys.joined', { name, role: live.role }) : g('groups.sys.joinedPlain', { name }) })
    }, 1600 + i * 400)
  }
  toastSuccess(g('groups.join.done', { n: ready.length }))
}
const topicForm = ref({ title: '', maxRounds: 5, budget: 5 })
function openTopic() {
  topicForm.value = { title: '', maxRounds: 5, budget: 5 }
  topicOpen.value = true
}
function submitTopic() {
  const tp = group.value.topic
  topicOpen.value = false
  if (!tp) return
  group.value.topic = { ...tp, title: topicForm.value.title || tp.title, state: 'discussing', pauseReason: '', round: 1, maxRounds: topicForm.value.maxRounds, budgetUsd: topicForm.value.budget, usedUsd: 0, usageComplete: true }
  for (const m of group.value.members) m.state = 'thinking'
  push({ kind: 'system', from: 'owner', text: 'topicStart' })
  toastSuccess(g('groups.topic.done', { n: group.value.members.length }))
}
function confirmEnd() {
  const grp = group.value
  if (!grp.topic) return
  endOpen.value = false
  grp.topic.state = 'ending'
  const name = memberOf(writer.value)?.name ?? ''
  toast(g('groups.end.writing', { name }))
  window.setTimeout(() => {
    if (!grp.topic || grp.topic.state !== 'ending') return
    grp.topic.state = 'ended'
    for (const m of grp.members) if (m.state !== 'joinFailed') m.state = 'read'
    const path = `纪要/${grp.topic.title}.md`
    grp.files.unshift({ path, version: 1, by: name, at: now() })
    const summary = minutesSummaryOf(minutesSample)
    push({ kind: 'minutes', from: writer.value, text: '', minutes: { topic: grp.topic.title, summary, path, version: 1 } })
    grp.minutesSummary = summary
    grp.pastTopics.unshift({ title: grp.topic.title, endedAt: now(), minutes: path })
    toastSuccess(g('groups.end.done'))
  }, 1600)
}
// 摘要（预览按设计 §2.12 的规则从纪要里取）：结论 / 分歧 / 待定各取一句，最多 5 行。
function minutesSummaryOf(m: typeof minutesSample): string[] {
  const pick = (label: string, xs: string[]) => (xs[0] ? [`${label}：${xs[0]}`] : [])
  return [...pick(g('groups.minutes.conclusion'), m.conclusion), ...pick(g('groups.minutes.disagreement'), m.disagreement), ...pick(g('groups.minutes.open'), m.open)].slice(0, 5)
}
const minutesFor = ref<GroupMessage | null>(null)
const minutesBody = computed(() => minutesFor.value?.minutes?.body ?? minutesSample)
const lastMinutes = computed(() => [...group.value.messages].reverse().find((m) => m.kind === 'minutes') ?? null)
// 纪要就是一份群文件（纪要/<话题>.md 的某一版）：「查看全文」用产品里看文件的同一个预览器打开（可全屏），不另造弹窗。
const minutesDoc = ref<GroupFileRef | null>(null)
const minutesDocName = computed(() => minutesDoc.value?.path.split('/').pop() ?? '')
function minutesRef(m: GroupMessage | null): GroupFileRef {
  const tp = m?.minutes?.topic ?? group.value.topic?.title ?? ''
  return { groupId: group.value.groupId, path: m?.minutes?.path ?? group.value.pastTopics[0]?.minutes ?? `纪要/${tp}.md`, version: m?.minutes?.version ?? 1 }
}
function openMinutes(m: GroupMessage | null) {
  minutesFor.value = m
  const doc = minutesRef(m)
  registerMockGroupFile(doc, minutesMarkdown(m)) // 离线预览：把这份纪要的正文登记给预览器读
  minutesDoc.value = doc
}
function minutesMarkdown(m: GroupMessage | null): string {
  const tp = m?.minutes?.topic ?? group.value.topic?.title ?? ''
  const sec = (h: string, xs: string[]) => `## ${h}\n\n${xs.map((x) => `- ${x}`).join('\n')}\n`
  const b = m?.minutes?.body ?? minutesSample
  return [`# ${tp}`, '', `## ${g('groups.minutes.summary')}`, '', ...(m?.minutes?.summary ?? []).map((x) => `- ${x}`), '', sec(g('groups.minutes.conclusion'), b.conclusion), sec(g('groups.minutes.disagreement'), b.disagreement), sec(g('groups.minutes.open'), b.open)].join('\n')
}
async function downloadMinutes(m: GroupMessage | null) {
  const doc = minutesRef(m)
  registerMockGroupFile(doc, minutesMarkdown(m))
  if (!(await downloadGroupFile(doc))) toast(g('groups.file.unavailable'), 4000, 'error')
}
function toDraft() {
  minutesDoc.value = null
  toast(g('groups.minutes.draftDone'), 6000, 'success', { label: g('groups.minutes.openDraft'), run: () => void router.push('/actions') })
}
const planProject = ref(candidateProjects[0] ?? '')
const planTitle = ref('')
function openPlan() {
  minutesDoc.value = null // 文档视图在最上层：先收起，再问存到哪个项目
  planTitle.value = `预案：${group.value.topic?.title ?? ''}`
  planOpen.value = true
}
function submitPlan() {
  planOpen.value = false
  const id = savePlanPreview({ project: planProject.value, title: planTitle.value, from: group.value.name, minutes: minutesBody.value })
  toast(g('groups.minutes.planDone', { project: planProject.value }), 6000, 'success', { label: g('groups.minutes.openPlan'), run: () => void router.push({ path: '/knowledge', query: { tab: 'docs', plan: id } }) })
}
function saveRules() {
  rulesOpen.value = false
  toastSuccess(g('groups.rules.done'))
}
const searchQ = ref('')
const searchMember = ref('')
const searchHits = computed(() => group.value.messages.filter((m) => m.kind === 'say' && (!searchQ.value || m.text.includes(searchQ.value)) && (!searchMember.value || m.from === searchMember.value)))
</script>

<template>
  <section class="wb-main gp" data-testid="group-pane">
    <div class="gp-body conv-body">
    <section ref="mainEl" class="gp-main" :class="`lay-${colLayout.mode}`" :style="colFrame" data-testid="group-main" :data-layout="colLayout.mode">
      <header class="gp-head">
        <div class="gp-col gp-head-in" data-testid="group-head-col">
        <div class="hl">
          <div class="title" :title="group.name"><i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i><span class="tn">{{ group.name }}</span></div>
          <div class="sub">
            <span class="pill" :class="statePill.cls">{{ statePill.text }}</span>
            <span v-if="group.topic" class="topic">{{ g('groups.head.topic', { topic: group.topic.title }) }}</span>
          </div>
        </div>
        <div class="hr">
          <button type="button" class="btn icon" :title="g('groups.head.search')" :aria-label="g('groups.head.search')" @click="searchOpen = true">
            <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
          </button>
          <template v-if="topicState === 'discussing' || topicState === 'paused'">
            <button type="button" class="btn" :aria-label="topicState === 'paused' ? g('groups.head.resume') : g('groups.head.pause')" @click="togglePause">
              <span class="ic" :style="{ '--ic': topicState === 'paused' ? 'url(/icons/groups/play.svg)' : 'url(/icons/groups/pause.svg)' }" />
              <span class="bt">{{ topicState === 'paused' ? g('groups.head.resume') : g('groups.head.pause') }}</span>
            </button>
            <button type="button" class="btn" data-testid="group-end" :aria-label="g('groups.head.end')" @click="endOpen = true">
              <span class="ic" style="--ic: url(/icons/groups/flag.svg)" /><span class="bt">{{ g('groups.head.end') }}</span>
            </button>
          </template>
          <button v-else-if="topicState === 'ended'" type="button" class="btn" @click="openMinutes(lastMinutes)">{{ g('groups.aside.minutes') }}</button>
          <button v-if="topicState === 'ended'" type="button" class="btn primary" @click="openTopic">{{ g('groups.head.newTopic') }}</button>
        </div>
        </div>
      </header>

      <!-- 与对话页同一种滚动：滚动元素只占「左侧留白 + 对话栏」那么宽，滚动条贴在栏右边缘；右侧留白单独一层，滚轮转给消息流。 -->
      <div class="gp-flowwrap">
      <div ref="flow" class="gp-flow" data-testid="group-flow">
        <div class="gp-col gp-flow-in" data-testid="group-flow-col">
        <template v-for="r in rows" :key="r.key">
          <div v-if="r.kind === 'skips'" class="sysline">{{ r.names.length > 1 ? g('groups.msg.skippedMany', { names: r.names.join('、') }) : g('groups.msg.skipped', { name: r.names[0] }) }}</div>
          <div v-else-if="r.m.kind === 'system'" class="sysline">{{ sysText(r.m) }}</div>
          <!-- 纪要文档卡：话题结束后消息流里的一条系统消息（就是纪要那条消息本身），居中。卡上是 3–5 行摘要；「查看全文」用看文件的同一个预览器打开（可全屏），可下载；上滑仍是讨论历史。 -->
          <article v-else-if="r.m.kind === 'minutes' && r.m.minutes" class="mcard" data-testid="group-minutes-card">
            <header class="mcard-h">
              <span class="mcard-ic" aria-hidden="true"></span>
              <span class="mcard-t">{{ g('groups.minutes.cardTitle', { topic: r.m.minutes.topic }) }}</span>
              <span class="mcard-by">{{ who(r.m.from) }} · {{ r.m.at }}</span>
            </header>
            <ul class="mcard-sum"><li v-for="x in r.m.minutes.summary" :key="x">{{ x }}</li></ul>
            <footer class="mcard-f">
              <button type="button" class="btn" data-testid="group-minutes-open" @click="openMinutes(r.m)">{{ g('groups.minutes.openFull') }}</button>
              <button type="button" class="btn" data-testid="group-minutes-download" @click="downloadMinutes(r.m)"><span class="ic" style="--ic: url(/icons/wb/download.svg)" />{{ g('groups.minutes.download') }}</button>
              <span class="mcard-path">{{ r.m.minutes.path }} · {{ g('groups.minutes.version', { v: r.m.minutes.version }) }}</span>
            </footer>
          </article>
          <!-- 你发的：靠右的气泡（与对话页里你的消息同一种样子），上面一行小字只说「问全群」或时间 -->
          <div v-else-if="r.m.from === 'owner'" class="mine" data-testid="group-msg-mine">
            <p class="mine-meta"><span v-if="r.m.toAll" class="tag">{{ g('groups.msg.toAll') }}</span><span>{{ r.m.at }}</span></p>
            <div class="mine-bubble"><template v-for="(s, i) in segments(r.m)" :key="i"><span v-if="s.at" class="mention">{{ s.t }}</span><template v-else>{{ s.t }}</template></template></div>
          </div>
          <div v-else class="msg" data-testid="group-msg">
            <GroupAvatar :vendor="memberOf(r.m.from)?.vendor ?? ''" :size="30" :label="memberOf(r.m.from)?.agent" />
            <div class="bd">
              <div class="mh">
                <span class="who">{{ who(r.m.from) }}</span>
                <span v-if="memberOf(r.m.from)" class="where">{{ memberOf(r.m.from)?.machine }} · {{ memberOf(r.m.from)?.agent }}</span>
                <span class="at">{{ r.m.at }}</span>
              </div>
              <div class="tx">{{ r.m.text }}</div>
              <button v-if="r.m.truncatedFile" type="button" class="fileref" @click="filesOpen = true">
                <span class="ic" style="--ic: url(/icons/groups/file.svg)" />{{ g('groups.msg.truncated') }} · {{ r.m.truncatedFile }}
              </button>
            </div>
          </div>
        </template>
        </div>
      </div>
      <div class="gp-gutter" @wheel="onGutterWheel" />
      </div>

      <div class="gp-foot">
      <div class="gp-col" data-testid="group-compose-col">
      <div class="gp-compose" :class="{ off: closed }">
        <div v-if="atOpen" class="atpop">
          <button v-for="m in group.members" :key="m.memberId" type="button" @click="insertAt(m)">
            <GroupAvatar :vendor="m.vendor" :size="20" />{{ m.name }}<span class="where">{{ m.machine }}</span>
          </button>
        </div>
        <textarea v-model="draft" rows="2" :placeholder="placeholder" :disabled="closed" @input="onDraftInput" @keydown.enter.exact.prevent="send" />
        <div class="cbar">
          <button type="button" class="btn icon" :disabled="closed" :aria-label="g('groups.composer.at')" @click="atOpen = !atOpen">
            <span class="ic" style="--ic: url(/icons/groups/at.svg)" />
          </button>
          <span class="chint" :class="{ warn: overLimit }">{{ overLimit ? g('groups.composer.limit', { n: draft.length, max: group.maxChars }) : composerHint }}</span>
          <button type="button" class="btn primary" :disabled="!draft.trim() || closed" @click="send">{{ g('groups.composer.send') }}</button>
        </div>
      </div>
      </div>
      </div>
    </section>

    <aside ref="asideEl" class="gp-aside conv-aside" :class="{ collapsed: asideCollapsed }" data-testid="group-aside" :data-collapsed="asideCollapsed ? '1' : '0'">
      <div v-if="asideCollapsed" class="gp-rail">
        <button type="button" class="rail-btn" data-testid="group-aside-expand" :title="t('aside.expand')" :aria-label="t('aside.expand')" @click="toggleAsideCollapsed"><ChevronIcon :size="15" dir="left" /></button>
        <button type="button" class="rail-btn" :title="g('groups.aside.members')" :aria-label="g('groups.aside.members')" @click="openAsideAt('members')"><span class="ic" style="--ic: url(/icons/wb/group.svg)" /></button>
        <button v-if="group.topic" type="button" class="rail-btn" :title="g('groups.aside.topic')" :aria-label="g('groups.aside.topic')" @click="openAsideAt('topic')"><span class="ic" style="--ic: url(/icons/groups/flag.svg)" /></button>
        <button type="button" class="rail-btn" :title="g('groups.aside.files')" :aria-label="g('groups.aside.files')" @click="openAsideAt('files')"><span class="ic" style="--ic: url(/icons/groups/file.svg)" /></button>
      </div>
      <template v-else>
      <div class="gp-aside-head">
        <button type="button" class="aside-collapse" data-testid="group-aside-collapse" :title="t('aside.collapse')" :aria-label="t('aside.collapse')" @click="toggleAsideCollapsed"><ChevronIcon :size="16" dir="right" /></button>
      </div>
      <div class="gp-aside-scroll">
      <section data-sec="members">
        <div class="sh">
          <span>{{ g('groups.aside.members') }}</span>
          <button type="button" class="lnk" data-testid="group-add-member" @click="openPick">+ {{ g('groups.aside.addMember') }}</button>
        </div>
        <div class="mem owner">
          <span class="av-you" aria-hidden="true">{{ g('groups.msg.you') }}</span>
          <span class="mn">{{ g('groups.msg.you') }}</span>
          <span class="ms host">{{ g('groups.member.host') }}</span>
        </div>
        <div v-for="m in group.members" :key="m.memberId" class="mem" :data-state="m.state">
          <GroupAvatar :vendor="m.vendor" :size="26" :dim="m.offline || m.state === 'joining' || m.state === 'joinFailed'" :label="m.agent" :ring="memberRing(m.state)" />
          <span class="mcol">
            <span class="mn">{{ m.name }}<small v-if="moderator === m.memberId" class="badge">{{ g('groups.member.moderator') }}</small><small v-if="m.canInvite" class="badge">{{ g('groups.member.canInvite') }}</small></span>
            <span class="where" :class="{ off: memberSub(m).warn }">{{ memberSub(m).text }}</span>
            <span v-if="m.role" class="role" :title="m.role">{{ m.role }}</span>
          </span>
          <span v-if="memberPill(m)" class="ms" :class="memberPill(m)?.cls">{{ memberPill(m)?.text }}</span>
          <button type="button" class="more" :aria-label="m.name" @click="menuFor = menuFor === m.memberId ? '' : m.memberId">⋯</button>
          <div v-if="menuFor === m.memberId" class="mmenu">
            <button v-if="m.state === 'joinFailed'" type="button" @click="retryJoin(m)">{{ g('groups.member.retry') }}</button>
            <template v-else>
              <button type="button" :disabled="topicState !== 'discussing'" @click="nominate(m)">{{ g('groups.member.nominate') }}</button>
              <button type="button" @click="makeModerator(m)">{{ g('groups.member.makeModerator') }}</button>
              <button type="button" @click="toggleInvite(m)">{{ m.canInvite ? g('groups.member.stopInvite') : g('groups.member.allowInvite') }}</button>
              <button type="button" @click="router.push('/actions')">{{ g('groups.member.openConversation') }}</button>
            </template>
            <button type="button" class="danger" @click="menuFor = ''"><i class="dico" aria-hidden="true"></i>{{ g('groups.member.remove') }}</button>
          </div>
        </div>
      </section>

      <section v-if="group.topic" data-sec="topic">
        <div class="sh">
          <span>{{ g('groups.aside.topic') }}</span>
          <button v-if="topicState !== 'ended'" type="button" class="lnk" @click="rulesOpen = true">{{ g('groups.aside.editRules') }}</button>
        </div>
        <div class="kv"><span>{{ g('groups.aside.rounds') }}</span><span>{{ g('groups.aside.roundsValue', { n: group.topic.round, max: group.topic.maxRounds }) }}</span></div>
        <div class="kv">
          <span>{{ g('groups.aside.usage') }}</span>
          <span>{{ group.topic.usageComplete ? g('groups.aside.usageValue', { used: money(group.topic.usedUsd), limit: money(group.topic.budgetUsd) }) : g('groups.aside.usageUnknown', { used: money(group.topic.usedUsd) }) }}</span>
        </div>
        <div class="meter"><span :style="{ width: usagePct + '%' }" :class="{ full: usagePct >= 100 }" /></div>
        <div class="kv"><span>{{ g('groups.aside.rules') }}</span><span>{{ g('groups.aside.rulesValue', { n: group.maxChars }) }}</span></div>
      </section>

      <section data-sec="files">
        <div class="sh">
          <span>{{ g('groups.aside.files') }}</span>
          <button type="button" class="lnk" @click="filesOpen = true">{{ g('groups.aside.filesMore', { n: group.files.length }) }}</button>
        </div>
        <button v-for="f in group.files.slice(0, 4)" :key="f.path" type="button" class="file" @click="filesOpen = true">
          <span class="ic" style="--ic: url(/icons/groups/file.svg)" />
          <span class="fn">{{ f.path }}</span>
          <span class="fv">v{{ f.version }}</span>
        </button>
      </section>

      <section v-if="group.pastTopics.length">
        <div class="sh"><span>{{ g('groups.aside.history') }}</span></div>
        <button v-for="p in group.pastTopics" :key="p.title" type="button" class="file" @click="openMinutes(lastMinutes)">
          <span class="fn">{{ p.title }}</span><span class="fv">{{ p.endedAt }}</span>
        </button>
      </section>
      </div>
      </template>
    </aside>
    </div>

    <!-- 拉人进群：默认新开对话（电脑 → 智能体 → 模型 → 思考深度 + 角色与要求），次要方式从进行中的对话里选 -->
    <GroupModal :open="pickOpen" :title="g('groups.pick.title')" wide tall @close="pickOpen = false">
      <GroupMemberPicker v-model="pick" :in-group="inGroup" />
      <template #actions>
        <button type="button" class="btn" @click="pickOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!pickCount" @click="submitPick">{{ pick.mode === 'new' ? g('groups.join.submit', { n: pickCount }) : g('groups.pick.submit', { n: pickCount }) }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="topicOpen" :title="g('groups.topic.title')" @close="topicOpen = false">
      <label class="f"><span>{{ g('groups.topic.name') }}</span><input v-model="topicForm.title" :placeholder="g('groups.create.topicPh')" /></label>
      <div class="rules col">
        <label>{{ g('groups.create.maxRounds') }} <input v-model.number="topicForm.maxRounds" type="number" min="1" max="50" /> {{ g('groups.create.maxRoundsUnit') }}</label>
        <label>{{ g('groups.create.budget') }} $ <input v-model.number="topicForm.budget" type="number" min="0" step="0.5" /></label>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="topicOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!topicForm.title.trim()" @click="submitTopic">{{ g('groups.topic.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="endOpen" :title="g('groups.end.title', { topic: group.topic?.title ?? '' })" @close="endOpen = false">
      <p class="p">{{ g('groups.end.body') }}</p>
      <label class="f">
        <span>{{ g('groups.end.writer') }}</span>
        <select v-model="writer">
          <option v-for="m in group.members" :key="m.memberId" :value="m.memberId">{{ m.name }} · {{ m.machine }}</option>
        </select>
      </label>
      <template #actions>
        <button type="button" class="btn" @click="endOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" @click="confirmEnd">{{ g('groups.end.confirm') }}</button>
      </template>
    </GroupModal>

    <FilePreviewModal v-if="minutesDoc" :name="minutesDocName" :group-file="minutesDoc" data-testid="group-minutes-doc" @close="minutesDoc = null">
      <template #actions>
        <button type="button" class="fp-btn" data-testid="group-doc-download" @click="downloadMinutes(minutesFor)">{{ g('groups.minutes.download') }}</button>
        <button type="button" class="fp-btn" data-testid="group-doc-plan" @click="openPlan">{{ g('groups.minutes.toPlan') }}</button>
        <button type="button" class="fp-btn primary" data-testid="group-doc-draft" @click="toDraft">{{ g('groups.minutes.toDraft') }}</button>
      </template>
    </FilePreviewModal>

    <GroupModal :open="planOpen" :title="g('groups.plan.title')" @close="planOpen = false">
      <label class="f">
        <span>{{ g('groups.plan.project') }}</span>
        <input v-model="planProject" list="gp-projects" />
        <datalist id="gp-projects"><option v-for="p in candidateProjects" :key="p" :value="p" /></datalist>
        <small>{{ g('groups.plan.projectHint') }}</small>
      </label>
      <label class="f"><span>{{ g('groups.plan.docName') }}</span><input v-model="planTitle" /></label>
      <template #actions>
        <button type="button" class="btn" @click="planOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!planProject.trim() || !planTitle.trim()" @click="submitPlan">{{ g('groups.plan.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="rulesOpen" :title="g('groups.rules.title')" @close="rulesOpen = false">
      <div class="rules col">
        <label>{{ g('groups.create.maxChars') }} <input type="number" :value="group.maxChars" /> {{ g('groups.create.maxCharsUnit') }}</label>
        <label>{{ g('groups.create.maxRounds') }} <input type="number" :value="group.topic?.maxRounds" /> {{ g('groups.create.maxRoundsUnit') }}</label>
        <label>{{ g('groups.create.budget') }} $ <input type="number" :value="group.topic?.budgetUsd" /></label>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="rulesOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" @click="saveRules">{{ g('groups.rules.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="searchOpen" :title="g('groups.search.title')" wide @close="searchOpen = false">
      <div class="srow">
        <input v-model="searchQ" :placeholder="g('groups.search.ph')" />
        <select v-model="searchMember">
          <option value="">{{ g('groups.search.member') }}</option>
          <option value="owner">{{ g('groups.msg.you') }}</option>
          <option v-for="m in group.members" :key="m.memberId" :value="m.memberId">{{ m.name }}</option>
        </select>
      </div>
      <div class="hits">
        <div v-for="m in searchHits" :key="m.seq" class="hit"><b>{{ who(m.from) }}</b> <span class="where">{{ m.at }}</span><div>{{ m.text }}</div></div>
        <div v-if="!searchHits.length" class="where">{{ g('groups.search.empty') }}</div>
      </div>
    </GroupModal>

    <GroupModal :open="filesOpen" :title="g('groups.files.title')" wide @close="filesOpen = false">
      <div class="hits">
        <div v-for="f in group.files" :key="f.path" class="file wide">
          <span class="ic" style="--ic: url(/icons/groups/file.svg)" />
          <span class="fn">{{ f.path }}</span>
          <span class="fv">{{ g('groups.files.version', { n: f.version }) }}</span>
          <span class="where">{{ g('groups.files.by', { name: f.by, time: f.at }) }}</span>
        </div>
      </div>
    </GroupModal>
  </section>
</template>

<style scoped>
/* 与对话页同一套骨架（styles/convFrame.css）：主栏 + 可收成 rail 的右栏。主栏里的页头、消息、输入框都排在对话栏（.gp-col）里，
   对话栏的宽度、居中与左右留白取 chat/chatColumn.ts，和对话页的对话栏逐像素对齐；右栏样子同对话页右栏（SessionAside）。 */
.gp { flex: 1 1 auto; color: var(--ink); }
.gp-main { background: var(--paper); }
.gp-main { display: flex; flex-direction: column; flex: 1 1 auto; min-width: 0; min-height: 0; }
.gp-col { box-sizing: border-box; width: var(--chv-col); margin-left: var(--chv-x); padding: 0 var(--chv-pad); }
.gp-aside { display: flex; flex-direction: column; min-width: 0; min-height: 0; padding: 12px 14px; overflow: hidden; background: var(--paper-2); border-left: 1px solid var(--line); box-sizing: border-box; }
.gp-aside.collapsed { padding: 10px 4px; align-items: center; }
.gp-aside-head { display: flex; flex: none; margin-bottom: 6px; }
.gp-aside-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 16px; }
.gp-rail { display: flex; flex-direction: column; align-items: center; gap: 8px; }
.aside-collapse { margin-left: auto; display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border: none; background: transparent; color: var(--ink-faint); border-radius: 8px; cursor: pointer; transition: color 0.12s, background 0.12s; }
.aside-collapse:hover { color: var(--azure); background: var(--paper-3); }
.aside-collapse:focus-visible, .rail-btn:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
.rail-btn { width: 28px; height: 28px; display: inline-flex; align-items: center; justify-content: center; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink-faint); border-radius: 7px; cursor: pointer; transition: color 0.12s, border-color 0.12s, background 0.12s; }
.rail-btn:hover { color: var(--azure); border-color: var(--azure-soft); }
.rail-btn .ic { width: 14px; height: 14px; }
.gp-head { flex: none; padding: 12px 0 10px; border-bottom: 1px solid var(--line); }
.gp-head-in { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
/* 主栏窄时（对话栏占满的那一档以下再窄）：页头按钮只留图标，群名一行放不下就省略，不把名字挤成一字一行。 */
.gp-main { container-type: inline-size; container-name: gpmain; }
@container gpmain (max-width: 480px) {
  .hr .btn .bt { display: none; }
  .hr .btn { width: 30px; padding: 0; justify-content: center; }
}
.hl { flex: 1 1 auto; min-width: 0; }
.title { display: flex; align-items: center; gap: 8px; min-width: 0; font-size: 16px; font-weight: 600; }
.title .tn { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.title .wb-ico { width: 16px; height: 16px; color: var(--ink-2); }
.sub { display: flex; align-items: center; gap: 8px; margin-top: 4px; font-size: 13px; color: var(--ink-2); min-width: 0; }
.topic { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pill { padding: 1px 8px; border-radius: 999px; font-size: 12px; border: 1px solid var(--line); white-space: nowrap; }
.pill.live { color: var(--ink); background: var(--azure-wash); border-color: var(--azure); }
.pill.paused { color: var(--ink); background: var(--gold-wash); border-color: var(--gold-line); }
.pill.ending { color: var(--ink); background: var(--azure-wash); border-color: var(--azure); }
.pill.ended, .pill.idle { color: var(--ink-2); }
.hr { display: flex; gap: 6px; flex: none; }
.btn { display: inline-flex; align-items: center; gap: 6px; height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); cursor: pointer; font: inherit; font-size: 13px; }
.btn.primary { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.btn.icon { width: 30px; padding: 0; justify-content: center; }
.btn:disabled { opacity: .45; cursor: default; }
.btn .wb-ico { width: 15px; height: 15px; }
.ic { display: inline-block; width: 15px; height: 15px; background: currentColor; -webkit-mask: var(--ic) center / contain no-repeat; mask: var(--ic) center / contain no-repeat; flex: none; }

.gp-flowwrap { position: relative; display: flex; flex-direction: column; flex: 1; min-height: 0; }
.gp-flow { flex: 1; min-height: 0; width: calc(var(--chv-x) + var(--chv-col)); overflow-y: auto; overscroll-behavior: contain; scrollbar-gutter: stable; }
.gp-main.lay-full .gp-flow { width: 100%; }
.gp-gutter { position: absolute; top: 0; bottom: 0; left: calc(var(--chv-x) + var(--chv-col)); right: 0; }
.gp-main.lay-full .gp-gutter { display: none; }
.gp-flow .gp-flow-in { width: auto; display: flex; flex-direction: column; gap: 14px; padding-top: 20px; padding-bottom: 24px; }
.sysline { align-self: center; max-width: 80%; font-size: 12px; color: var(--ink-2); padding: 2px 10px; border-radius: 999px; background: var(--paper-3); text-align: center; text-wrap: balance; }
.msg { display: flex; gap: 10px; max-width: min(86%, 720px); }
.bd { min-width: 0; flex: 1; }
.mh { display: flex; flex-wrap: wrap; align-items: baseline; gap: 0 6px; font-size: 13px; }
.who { font-weight: 600; white-space: nowrap; }
.where { color: var(--gt-meta); font-size: 12px; }
.mh .at { margin-left: 8px; color: var(--gt-meta); font-size: 12px; }
.tx { margin-top: 3px; line-height: 1.65; color: var(--ink); text-wrap: pretty; }
.fileref { margin-top: 6px; display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--gt-accent); background: none; border: 1px dashed var(--line-2); border-radius: 8px; padding: 3px 8px; cursor: pointer; }
/* 你的消息：与对话页 ChatUserBubble 同一种气泡（靠右、浅一级底色、16px 圆角），@ 到的名字同一种高亮。 */
/* 纪要卡是系统消息：与「你开了新话题」那类系统行一样居中、底色同 .sysline，不跟在哪位成员的发言后面；宽度适中。 */
.mcard { display: flex; flex-direction: column; align-items: stretch; flex: none; align-self: center; box-sizing: border-box; width: min(520px, 92%); margin: 6px 0; padding: 12px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-3); }
.mcard-h { display: flex; align-items: center; gap: 8px; min-width: 0; }
.mcard-ic { flex: none; width: 16px; height: 16px; background: var(--ink-2); -webkit-mask: url(/icons/wb/doc.svg) center / contain no-repeat; mask: url(/icons/wb/doc.svg) center / contain no-repeat; }
.mcard-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; font-size: 14px; color: var(--ink); }
.mcard-by { flex: none; margin-left: auto; font-size: 12px; color: var(--gt-meta); }
.mcard-sum { margin: 8px 0 10px; padding-left: 18px; font-size: 13px; line-height: 1.65; color: var(--ink); }
.mcard-f { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.mcard-path { margin-left: auto; font-size: 12px; color: var(--gt-meta); }
.mine { display: flex; flex-direction: column; align-items: flex-end; gap: 4px; }
.mine-meta { display: flex; align-items: center; gap: 6px; margin: 0; font-size: 12px; color: var(--gt-meta); }
.mine-bubble { max-width: min(78%, 560px); padding: 9px 14px; border-radius: 16px; background: var(--paper-3); color: var(--ink); line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; }
.mention { color: var(--gt-accent); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.tag { font-size: 11px; color: var(--gt-accent); background: var(--azure-wash); padding: 0 6px; border-radius: 6px; }

.gp-foot { flex: none; padding: 4px 0 14px; }
.gp-compose { position: relative; border: 1px solid var(--line-2); border-radius: 12px; background: var(--paper-2); }
.gp-compose textarea { width: 100%; border: 0; background: none; color: var(--ink); resize: none; padding: 10px 12px; box-sizing: border-box; font: inherit; outline: none; }
.gp-compose textarea::placeholder { color: var(--ink-faint); }
.cbar { display: flex; align-items: center; gap: 8px; padding: 0 8px 8px; }
.chint { flex: 1; font-size: 12px; color: var(--ink-2); min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.chint.warn { color: var(--gt-warn); }
.atpop { position: absolute; left: 8px; bottom: calc(100% + 6px); z-index: 5; background: var(--paper); border: 1px solid var(--line-2); border-radius: 10px; padding: 4px; display: flex; flex-direction: column; min-width: 240px; box-shadow: 0 8px 24px rgba(var(--shadow-rgb), .3); }
.atpop button { display: flex; align-items: center; gap: 8px; padding: 6px 8px; border: 0; background: none; color: var(--ink); border-radius: 6px; cursor: pointer; text-align: left; font: inherit; font-size: 13px; }
.atpop button:hover { background: var(--paper-3); }
.atpop .where { margin-left: auto; }

.sh { display: flex; justify-content: space-between; align-items: center; font-size: 13px; font-weight: 600; margin-bottom: 6px; }
.lnk { background: none; border: 0; color: var(--gt-accent); cursor: pointer; font: inherit; font-size: 12px; }
.mem { position: relative; display: flex; align-items: center; gap: 8px; padding: 5px 0; }
.av-you { flex: none; display: inline-flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 8px; background: var(--azure-wash); color: var(--gt-accent); font-size: 11px; font-weight: 600; }
.mcol { display: flex; flex-direction: column; min-width: 0; flex: 1; }
.mcol .where, .role { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.role { font-size: 12px; color: var(--ink-2); }
.mn { display: flex; align-items: center; gap: 4px; font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mem.owner .mn { flex: 1; }
.badge { flex: none; font-size: 11px; color: var(--gt-accent); }
.ms { flex: none; font-size: 12px; padding: 0 8px; border-radius: 999px; white-space: nowrap; border: 1px solid var(--line); color: var(--ink-2); }
.ms.thinking { color: var(--ink); background: var(--azure-wash); border-color: var(--azure); }
.ms.queued { color: var(--ink); background: var(--gold-wash); border-color: var(--gold-line); }
.ms.failed { color: var(--ink); background: var(--verm-wash); border-color: var(--vermilion); }
.ms.read { color: var(--ink-2); border-color: var(--teal); }
.ms.skipped, .ms.paused { color: var(--ink-2); }
.ms.host { color: var(--gt-accent); }
.more { background: none; border: 0; color: var(--ink-2); cursor: pointer; width: 20px; font: inherit; }
.mmenu { position: absolute; right: 0; top: 100%; z-index: 5; display: flex; flex-direction: column; background: var(--paper); border: 1px solid var(--line-2); border-radius: 10px; padding: 4px; min-width: 160px; box-shadow: 0 8px 24px rgba(var(--shadow-rgb), .3); }
.mmenu button { text-align: left; padding: 6px 10px; border: 0; background: none; color: var(--ink); border-radius: 6px; cursor: pointer; font: inherit; font-size: 13px; }
.mmenu button:hover { background: var(--paper-3); }
.mmenu button:disabled { opacity: .45; }
.mmenu .danger { display: flex; align-items: center; gap: 6px; color: var(--verm-ink); }
.mmenu .danger .dico { width: 14px; height: 14px; background: var(--vermilion); -webkit-mask: url(/icons/wb/trash.svg) center / contain no-repeat; mask: url(/icons/wb/trash.svg) center / contain no-repeat; }
.mmenu .danger:hover { background: var(--verm-wash); }
/* 浅色下朱红小字对纸色不足 4.5：字用墨色，危险色交给前面的朱红图标与悬停底色。 */
:root[data-theme='light'] .mmenu .danger { color: var(--ink); }
.kv { display: flex; justify-content: space-between; gap: 8px; font-size: 13px; padding: 3px 0; color: var(--ink-2); }
.kv span:last-child { color: var(--ink); text-align: right; }
.meter { height: 6px; border-radius: 3px; background: var(--paper-3); overflow: hidden; margin: 2px 0 6px; }
.meter span { display: block; height: 100%; background: var(--teal); }
.meter span.full { background: var(--gold); }
.file { display: flex; align-items: center; gap: 6px; width: 100%; padding: 5px 6px; border: 0; border-radius: 6px; background: none; color: var(--ink); cursor: pointer; font: inherit; font-size: 13px; text-align: left; }
.file:hover { background: var(--paper-3); }
.file .fn { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.file .fv { color: var(--gt-meta); font-size: 12px; }
.file.wide { cursor: default; }
.where.off { color: var(--gt-warn); }

.f { display: flex; flex-direction: column; gap: 6px; margin-bottom: 14px; font-size: 13px; }
.f > span { font-weight: 600; }
.f input, .f select, .srow input, .srow select { height: 32px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); padding: 0 10px; box-sizing: border-box; font: inherit; }
.f small, .p { color: var(--gt-meta); font-size: 12px; line-height: 1.6; }
.rules { display: flex; flex-wrap: wrap; gap: 10px 16px; font-size: 13px; color: var(--ink-2); }
.rules.col { flex-direction: column; }
.rules input { width: 72px; height: 28px; margin: 0 4px; border-radius: 6px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); }
.srow { display: flex; gap: 8px; margin-bottom: 10px; }
.srow input { flex: 1; }
.hits { display: flex; flex-direction: column; gap: 8px; flex: 1 1 auto; min-height: 0; overflow: auto; }
.hit { font-size: 13px; line-height: 1.6; padding: 6px 8px; border-radius: 8px; background: var(--paper-2); }

</style>
