<script setup lang="ts">
// 群聊页（在「会话」页右侧主区打开，和终端、会话同一个位置）。
// 左：消息流 + 输入框（你发的靠右、气泡与对话页里你的消息一致；成员靠左，头像是它自己智能体的标识）。
// 右：成员 / 本话题 / 群文件 / 往期话题。提示一律浮层；新建与编辑一律弹框；会变长的列表只在自己的区域内滚动。
// 数据都来自 stores/groups.ts（服务端那份是唯一的真相），这里只负责显示和把操作交给服务端。
import './groupsTone.css'
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { downloadGroupFile, type GroupFileRef } from '../../api/groupFiles'
import { useChatColumn } from '../chat/chatColumn'
import { groupErrorText, groupsApi, plansApi } from '../../api/groups'
import { useAsideState } from '../../composables/useAsideState'
import { locale, t } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { chatStagedMessages } from '../../i18n/chatStaged'
import { useDeliveriesStore } from '../../stores/deliveries'
import { useFleetStore } from '../../stores/fleet'
import { useGroupsStore } from '../../stores/groups'
import { useStagedStore } from '../../stores/staged'
import { listTime } from '../../views/actionCenter/timeText'
import type { GroupFileView, GroupMemberView, GroupMessageView } from '../../wire/events'
import AnchoredPopover from '../AnchoredPopover.vue'
import ChatStatusKite from '../chat/ChatStatusKite.vue'
import ChevronIcon from '../icons/ChevronIcon.vue'
import FilePreviewModal from '../FilePreviewModal.vue'
import HeadBarButton from '../HeadBarButton.vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import GroupAvatar from './GroupAvatar.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import GroupModal from './GroupModal.vue'
import { groupToast, groupToastError, groupToastOk } from './groupToast'
import { agentName, g, initialOf, isBot, isHuman, isJoinFailed, isJoining, isMinutesPath, memberName, memberPill, memberRing, minutesTitleOf, memberSub, systemText, topicClosed, topicPill, usageText, waitingText, waitNote } from './groupsModel'
import { blankPick, memberAdd, memberCount, type MemberPick } from './memberDraft'

const props = defineProps<{ groupId: string }>()
const router = useRouter()
const groups = useGroupsStore()
const fleet = useFleetStore()
const staged = useStagedStore()
const deliveries = useDeliveriesStore()

const group = computed(() => groups.get(props.groupId))
const topic = computed(() => group.value?.topic)
const members = computed(() => group.value?.members ?? [])
const files = computed<GroupFileView[]>(() => groups.files[props.groupId] ?? [])
const memberOf = (id: string | undefined): GroupMemberView | undefined => members.value.find((m) => m.memberId === id)
const nameOf = (id: string): string => {
  const m = id === 'owner' ? undefined : memberOf(id)
  return id === 'owner' ? g('groups.msg.you') : m ? memberName(m) : ''
}
// 能被 @ 的只有智能体成员；外部成员不收对话消息。
// 消息区底部等待浮层：在想的智能体成员，按群视图里的成员顺序；外部成员不计，话题暂停时仍在想的照样计入。
const agents = computed(() => members.value.filter((m) => !isHuman(m) && !isBot(m)))
const namedAgents = computed(() => agents.value.filter((m) => m.name).sort((a, b) => b.name.length - a.name.length))
const thinkingNames = computed(() => agents.value.filter((m) => m.name && !m.ended && m.state === 'thinking').map((m) => m.name))
const askable = computed(() => agents.value.filter((m) => m.name && !m.ended))
const isBotAuthor = (id: string | undefined) => { const m = memberOf(id); return !!m && isBot(m) }
const machineOf = (m: GroupMemberView) => fleet.machineLabel(m.machineId) || m.machineId
const topicState = computed(() => topic.value?.state ?? 'ended')
const statePill = computed(() => topicPill(topic.value))
// 正在写纪要与话题已结束都不能发言：成员不再收这个话题的消息。
const closed = computed(() => topicClosed(topic.value))

// 打开时读一次整群、最近的发言和群文件，之后靠帧保持最新；离开时释放「正在看」。
watch(
  () => props.groupId,
  (id, old) => {
    if (old) groups.close(old)
    void groups.open(id).then(() => scrollToEnd())
  },
  { immediate: true },
)
onBeforeUnmount(() => groups.close(props.groupId))

// 右栏收起与否与对话页同一份记忆（useAsideState），在哪边收起，另一边跟着收。
const { asideCollapsed, toggleAsideCollapsed } = useAsideState()
const railSections = computed(() => [
  { key: 'members', icon: '/icons/wb/group.svg', label: g('groups.aside.members') },
  { key: 'topic', icon: '/icons/groups/flag.svg', label: g('groups.aside.topic') },
  { key: 'files', icon: '/icons/groups/file.svg', label: g('groups.aside.files') },
])
const asideEl = ref<HTMLElement | null>(null)
// 点 rail 上的图标：展开右栏，并滚到对应的那一节。
async function openAsideAt(key: string) {
  if (asideCollapsed.value) toggleAsideCollapsed()
  await nextTick()
  asideEl.value?.querySelector(`[data-sec="${key}"]`)?.scrollIntoView?.({ block: 'start' })
}

// ── 版式：对话栏的宽度与左右留白与对话页同一份（chat/chatColumn.ts），页头、消息、输入框同在这一栏里 ──
const main = ref<HTMLElement | null>(null)
const { layout, frame } = useChatColumn(main)


// ── 消息流 ──
type Row = { key: string; kind: 'msg'; m: GroupMessageView } | { key: string; kind: 'skips'; names: string[] } | { key: string; kind: 'sys'; text: string }
// 连续的「跳过」合成一行，不占多行；系统消息按事件码取文案，认不得的码不显示。
const rows = computed<Row[]>(() => {
  const grp = group.value
  const out: Row[] = []
  if (!grp) return out
  for (const m of groups.messages[props.groupId] ?? []) {
    const last = out[out.length - 1]
    if (m.kind === 'skip') {
      const name = nameOf(m.authorMemberId ?? '')
      if (!name) continue
      if (last && last.kind === 'skips') last.names.push(name)
      else out.push({ key: `s${m.seq}`, kind: 'skips', names: [name] })
    } else if (m.kind === 'system') {
      const text = systemText(m, grp, nameOf)
      if (text) out.push({ key: `y${m.seq}`, kind: 'sys', text })
    } else out.push({ key: `m${m.seq}`, kind: 'msg', m })
  }
  return out
})
// 你的消息里 @ 到的名字高亮（与对话页里你的消息同一种高亮）。
function matchingMentions(text: string) {
  const hits: { member: GroupMemberView; start: number; end: number }[] = []
  for (const { index } of text.matchAll(/@/g)) {
    if (index === undefined) continue
    const found = namedAgents.value.find((m) => text.startsWith(m.name, index + 1) &&
      !/^[\p{L}\p{N}\p{M}_]/u.test(text.slice(index + 1 + m.name.length)))
    if (found) hits.push({ member: found, start: index, end: index + 1 + found.name.length })
  }
  return hits
}

function segments(m: GroupMessageView): { t: string; at: boolean }[] {
  const out: { t: string; at: boolean }[] = []
  let from = 0
  for (const { start, end } of matchingMentions(m.text)) {
    if (start > from) out.push({ t: m.text.slice(from, start), at: false })
    out.push({ t: m.text.slice(start, end), at: true })
    from = end
  }
  if (from < m.text.length) out.push({ t: m.text.slice(from), at: false })
  return out
}

function parseGroupFileLink(link: string | undefined, groupId: string): GroupFileRef | undefined {
  const prefix = 'kite-group://' + groupId + '/files/'
  if (!link?.startsWith(prefix)) return
  const match = /^([^?#]+)\?version=([0-9]+)$/.exec(link.slice(prefix.length))
  const version = Number(match?.[2])
  if (!match?.[1] || !Number.isSafeInteger(version) || version < 1) return
  try {
    const parts = match[1].split('/').map(decodeURIComponent)
    if (parts.some((p) => !p || p === '.' || p === '..' || /[/\\]/.test(p))) return
    return { groupId, path: parts.join('/'), version }
  } catch { return }
}

function openFullMessage(link: string | undefined) {
  const file = parseGroupFileLink(link, props.groupId)
  if (file) openGroupFile(file.path, file.version)
  else groupToastError(g('groups.file.unavailable'))
}

const flow = ref<HTMLElement | null>(null)
// 消息区右边的留白层：滚轮在那儿转，也要滚消息流（与对话页一样）。
function onGutterWheel(e: WheelEvent) {
  const el = flow.value
  if (!el) return
  const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaMode === 2 ? e.deltaY * el.clientHeight : e.deltaY
  if (!dy) return
  if (typeof el.scrollBy === 'function') el.scrollBy({ top: dy })
  else el.scrollTop += dy
  e.preventDefault()
}
async function scrollToEnd() {
  await nextTick()
  if (flow.value) flow.value.scrollTop = flow.value.scrollHeight
}
// 新发言来了：你正停在底部（或是你自己发的）才跟到底，翻着看旧的不拽。
watch(() => rows.value.length, async () => {
  const el = flow.value
  const nearEnd = !el || el.scrollHeight - el.scrollTop - el.clientHeight < 120
  const lastMine = rows.value[rows.value.length - 1]?.kind === 'msg' && (rows.value[rows.value.length - 1] as { m: GroupMessageView }).m.authorKind === 'owner'
  if (nearEnd || lastMine) await scrollToEnd()
})
async function olderMessages() {
  const el = flow.value
  const before = el?.scrollHeight ?? 0
  await groups.loadOlder(props.groupId)
  await nextTick()
  if (el) el.scrollTop = el.scrollHeight - before
}

// ── 输入框：@ 与问全群 ──
const draft = ref('')
const sending = ref(false)
const mentioned = computed(() => [...new Set(matchingMentions(draft.value).map((hit) => hit.member))])
const composerHint = computed(() => {
  if (!draft.value.trim()) return ''
  if (mentioned.value.length) return g('groups.composer.hintAt', { names: mentioned.value.map((m) => m.name).join('、') })
  return g('groups.composer.hintAll', { n: askable.value.length })
})
const maxChars = computed(() => group.value?.maxChars ?? 200)
const overLimit = computed(() => draft.value.length > maxChars.value)
const placeholder = computed(() => {
  if (topicState.value === 'paused') return g('groups.composer.placeholderPaused')
  if (topicState.value === 'ending') return g('groups.composer.placeholderEnding')
  if (topicState.value === 'ended') return g('groups.composer.placeholderEnded')
  return g('groups.composer.placeholder')
})
const atOpen = ref(false)
function insertAt(m: GroupMemberView) {
  if (!m.name || m.ended) return
  draft.value = `${draft.value.replace(/@$/, '')}@${m.name} `
  atOpen.value = false
}
function onDraftInput() {
  atOpen.value = draft.value.endsWith('@')
}
async function send() {
  const text = draft.value.trim()
  if (!text || closed.value || sending.value) return
  if (mentioned.value.some((m) => m.ended)) {
    groupToastError(g('groups.member.ended'))
    return
  }
  sending.value = true
  const ok = await groups.say(props.groupId, text, mentioned.value.map((m) => m.memberId))
  sending.value = false
  if (!ok) return
  draft.value = ''
  atOpen.value = false
  void scrollToEnd()
}

// ── 控场与成员菜单 ──
const togglePause = () => groups.control(props.groupId, topicState.value === 'paused' ? { op: 'resume' } : { op: 'pause' })
// 成员「⋯」菜单：用产品统一的锚点浮层（Esc、点外面、滚动都会收起），不自己写弹层。
const menuFor = ref('')
const menuAnchor = ref<HTMLElement | null>(null)
const menuMember = computed(() => members.value.find((m) => m.memberId === menuFor.value) ?? null)
function toggleMenu(m: GroupMemberView, e: MouseEvent) {
  if (menuFor.value === m.memberId) { menuFor.value = ''; return }
  menuAnchor.value = e.currentTarget as HTMLElement
  menuFor.value = m.memberId
}
// 菜单动作先取成员、再收菜单：收菜单会让 menuMember 变成 null，动作拿到的必须是用户点开菜单的那一位。
function menuAct(run: (m: GroupMemberView) => unknown) {
  const m = menuMember.value
  menuFor.value = ''
  if (m) void run(m)
}
const nominate = (m: GroupMemberView) => {
  if (!m.ended) return groups.control(props.groupId, { op: 'nominate', memberId: m.memberId })
}
async function makeModerator(m: GroupMemberView) {
  if (await groups.control(props.groupId, { op: 'set_moderator', memberId: m.memberId })) groupToastOk(g('groups.member.moderatorDone', { name: m.name }))
}
async function toggleInvite(m: GroupMemberView) {
  const allow = !m.canInvite
  if (await groups.control(props.groupId, { op: 'set_can_invite', memberId: m.memberId, allow }) && allow) groupToastOk(g('groups.member.inviteAllowed', { name: m.name }))
}
const retryJoin = (m: GroupMemberView) => groups.updateMembers(props.groupId, { retry: [m.memberId] })
const removeMember = (m: GroupMemberView) => groups.updateMembers(props.groupId, { remove: [m.memberId] })
const openConversation = (m: GroupMemberView) => void router.push({ path: '/actions', query: { session: m.sessionId } })
// 自动化成员：成员视图带着它是哪个自动化，直接落到那一个。
const openAutomation = (m: GroupMemberView) => void router.push({ path: '/automations', query: m.botId ? { automation: m.botId } : {} })

// 群主在成员菜单里按「立即发送」「强制送达」：调用的都是对话页的原方法，群自己从不插话、不按 ESC。
const stagedWords = computed(() => chatStagedMessages[locale.value])
const chatWords = computed(() => chatMessages[locale.value])
const canNudge = (m: GroupMemberView) => !!m.sessionId && m.state === 'queued'
async function sendNow(m: GroupMemberView) {
  const sid = m.sessionId
  if (!sid) return
  const release = staged.watch(sid)
  try {
    await staged.load(sid)
    // 群的排队条条目：来源是群本身（from 为空，fromName 是群名）。
    const item = staged.list(sid)?.items.find((x) => !x.from && x.fromName === group.value?.name)
    if (item) await staged.insertNow(sid, item.id)
  } finally {
    release()
  }
  void groups.refreshOne(props.groupId)
}
const FORCE_NOTE: Record<string, 'delForceOffline' | 'delForceClaudeUpgrade'> = {
  machine_offline: 'delForceOffline',
  claude_send_now_upgrade_required: 'delForceClaudeUpgrade',
}
async function forceNow(m: GroupMemberView) {
  if (!m.sessionId) return
  const r = await deliveries.forceQueue(m.sessionId)
  if (r.ok || r.code === 'nothing_queued') return void groups.refreshOne(props.groupId)
  groupToastError(chatWords.value[FORCE_NOTE[r.code] ?? 'delForceUnavailable'])
}

const usagePct = computed(() => {
  const tp = topic.value
  return tp && tp.budgetUsd > 0 ? Math.min(100, Math.round((tp.usedUsd / tp.budgetUsd) * 100)) : 0
})

// ── 弹框 ──
const pickOpen = ref(false)
const topicOpen = ref(false)
const endOpen = ref(false)
const planOpen = ref(false)
const rulesOpen = ref(false)
const searchOpen = ref(false)
const filesOpen = ref(false)
const busy = ref(false)

const pick = ref<MemberPick>(blankPick())
const inGroup = (sid: string) => members.value.some((m) => m.sessionId === sid)
function openPick() {
  pick.value = blankPick()
  pickOpen.value = true
}
const pickCount = computed(() => memberCount(pick.value))
async function submitPick() {
  if (busy.value || !pickCount.value) return
  busy.value = true
  const mode = pick.value.mode
  const n = pickCount.value
  const ok = await groups.updateMembers(props.groupId, { add: memberAdd(pick.value) })
  busy.value = false
  if (!ok) return
  pickOpen.value = false
  groupToastOk(mode === 'new' ? g('groups.join.done', { n }) : g('groups.pick.done', { n }))
}

const topicForm = ref({ title: '', maxRounds: 5, budget: 5 })
function openTopic() {
  topicForm.value = { title: '', maxRounds: 5, budget: 5 }
  topicOpen.value = true
}
async function submitTopic() {
  if (busy.value) return
  busy.value = true
  const f = topicForm.value
  const ok = await groups.startTopic(props.groupId, { title: f.title.trim(), maxRounds: f.maxRounds, budgetUsd: f.budget })
  busy.value = false
  if (!ok) return
  topicOpen.value = false
  groupToastOk(g('groups.topic.done', { n: members.value.length }))
}

// 结束话题：指定一位成员执笔写纪要；纪要写好（话题变成已结束）时提示，纪要卡出现在消息流里。
const writer = ref('')
const awaitingMinutes = ref(false)
function openEnd() {
  const previous = writerOptions.value.find((m) => m.value === topic.value?.writerMemberId && !m.disabled)
  writer.value = (previous ?? writerOptions.value.find((m) => !m.disabled))?.value ?? ''
  endOpen.value = true
}
const writerOptions = computed<KOption[]>(() => agents.value.filter((m) => !m.ended).map((m) => ({ value: m.memberId, label: [m.name || agentName(m), machineOf(m)].join(' · '), disabled: isJoining(m) || isJoinFailed(m) })))
async function confirmEnd() {
  if (busy.value || !writer.value || memberOf(writer.value)?.ended) return
  busy.value = true
  const name = memberOf(writer.value)?.name ?? ''
  const ok = await groups.endTopic(props.groupId, { writerMemberId: writer.value })
  busy.value = false
  if (!ok) return
  endOpen.value = false
  awaitingMinutes.value = true
  groupToast(g('groups.end.writing', { name }))
}
watch(topicState, (now, was) => {
  if (!awaitingMinutes.value || now !== 'ended' || was === 'ended') return
  awaitingMinutes.value = false
  groupToastOk(g('groups.end.done'))
})

// 纪要就是一份群文件（纪要/<话题>.md 的某一版）：消息流里的纪要卡、页头「纪要」、右栏「往期话题」都用产品里看文件的同一个预览器打开。
// 只有最近一份纪要（话题已结束）才能转成会话草稿或项目预案；往期的只能看和下载。
const latestMinutes = computed(() => group.value?.latestMinutes)
const previewDoc = ref<GroupFileRef | null>(null)
const previewDocName = computed(() => previewDoc.value?.path.split('/').pop() ?? '')
const minutesDocIsLatest = computed(() => {
  const d = previewDoc.value
  const l = latestMinutes.value
  return !!d && !!l && d.path === l.path && d.version === l.version && topicState.value === 'ended'
})
const openGroupFile = (path: string, version: number) => { previewDoc.value = { groupId: props.groupId, path, version } }
async function downloadPreview() {
  const d = previewDoc.value
  if (d && !(await downloadGroupFile(d))) groupToastError(g('groups.file.unavailable'))
}
async function downloadMinutesOf(path: string, version: number) {
  if (!(await downloadGroupFile({ groupId: props.groupId, path, version }))) groupToastError(g('groups.file.unavailable'))
}
// 往期话题：群文件里「纪要/」下除最近一份以外的纪要，新的在前。
const pastTopics = computed(() =>
  files.value
    .filter((f) => isMinutesPath(f.path) && f.path !== latestMinutes.value?.path)
    .sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))
    .map((f) => ({ path: f.path, version: f.version, title: minutesTitleOf(f.path), at: f.createdAt })),
)
async function toDraft() {
  const l = latestMinutes.value
  if (!l || busy.value) return
  busy.value = true
  try {
    const r = await groupsApi.toDraft(props.groupId, l.topicId, l.title)
    previewDoc.value = null
    const to = r.actionId ? { path: '/actions', query: { task: `task:${r.actionId}` } } : { path: '/actions' }
    groupToast(g('groups.minutes.draftDone'), 6000, 'success', { label: g('groups.minutes.openDraft'), run: () => void router.push(to) })
  } catch (e) {
    groupToastError(groupErrorText(e))
  } finally {
    busy.value = false
  }
}
const planProject = ref('')
const planTitle = ref('')
const planProjects = ref<string[]>([])
async function openPlan() {
  planProject.value = ''
  planTitle.value = g('groups.plan.defaultTitle', { topic: latestMinutes.value?.title ?? topic.value?.title ?? '' })
  previewDoc.value = null // 预览器在最上层：先收起，再问存到哪个项目
  planOpen.value = true
  try {
    planProjects.value = [...new Set((await plansApi.list()).plans.map((p) => p.project))]
    if (!planProject.value) planProject.value = planProjects.value[0] ?? ''
  } catch {
    planProjects.value = []
  }
}
async function submitPlan() {
  const l = latestMinutes.value
  if (!l || busy.value) return
  busy.value = true
  const project = planProject.value.trim()
  try {
    const r = await groupsApi.toPlan(props.groupId, l.topicId, { project, title: planTitle.value.trim() })
    planOpen.value = false
    groupToast(g('groups.minutes.planDone', { project }), 6000, 'success', { label: g('groups.minutes.openPlan'), run: () => void router.push({ path: '/knowledge', query: { tab: 'docs', ...(r.planId ? { plan: r.planId } : {}) } }) })
  } catch (e) {
    groupToastError(groupErrorText(e))
  } finally {
    busy.value = false
  }
}

const rulesForm = ref({ maxChars: 200, maxRounds: 5, budget: 5 })
function openRules() {
  rulesForm.value = { maxChars: maxChars.value, maxRounds: topic.value?.maxRounds ?? 5, budget: topic.value?.budgetUsd ?? 5 }
  rulesOpen.value = true
}
async function saveRules() {
  if (busy.value) return
  busy.value = true
  const f = rulesForm.value
  const ok = await groups.control(props.groupId, { op: 'set_rules', maxChars: f.maxChars, maxRounds: f.maxRounds, budgetUsd: f.budget })
  busy.value = false
  if (!ok) return
  rulesOpen.value = false
  groupToastOk(g('groups.rules.done'))
}

// 搜索聊天记录：关键词（至少 2 个字）和成员由服务端检索，按页往下取。
const searchQ = ref('')
const searchMember = ref('')
const memberFilterOptions = computed<KOption[]>(() => [{ value: '', label: g('groups.search.member') }, ...members.value.map((m) => ({ value: m.memberId, label: memberName(m) }))])
const searchHits = ref<GroupMessageView[]>([])
const searchMore = ref<number | undefined>(undefined)
let searchTimer: ReturnType<typeof setTimeout> | undefined
async function runSearch(before?: number) {
  const q = searchQ.value.trim()
  if (q.length < 2 && !searchMember.value) { searchHits.value = []; searchMore.value = undefined; return }
  try {
    const page = await groupsApi.messages(props.groupId, { q: q.length >= 2 ? q : undefined, memberId: searchMember.value || undefined, beforeSeq: before, limit: 50 })
    const hits = page.messages.filter((m) => m.kind === 'say' || m.kind === 'minutes').sort((a, b) => b.seq - a.seq)
    searchHits.value = before === undefined ? hits : [...searchHits.value, ...hits]
    searchMore.value = page.nextBefore
  } catch (e) {
    groupToastError(groupErrorText(e))
  }
}
watch([searchQ, searchMember], () => {
  clearTimeout(searchTimer)
  searchTimer = setTimeout(() => void runSearch(), 300)
})
onBeforeUnmount(() => clearTimeout(searchTimer))
function openSearch() {
  searchQ.value = ''
  searchMember.value = ''
  searchHits.value = []
  searchMore.value = undefined
  searchOpen.value = true
}
const fileWriter = (f: GroupFileView) => (f.writerKind === 'owner' ? g('groups.msg.you') : nameOf(f.writerId ?? '') || g('groups.files.system'))
</script>

<template>
  <section v-if="group" class="gp wb-main" data-testid="group-pane">
    <div class="gp-body conv-body">
    <section ref="main" class="gp-main" :style="frame">
      <header class="gp-head">
       <div class="gp-col gp-head-in" data-testid="group-head-col">
        <div class="hl">
          <div class="title"><i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i><span class="tn">{{ group.name }}</span></div>
          <div class="sub">
            <span class="pill" :class="statePill.cls">{{ statePill.text }}</span>
            <span v-if="topic" class="topic">{{ g('groups.head.topic', { topic: topic.title }) }}</span>
          </div>
        </div>
        <div class="hr">
          <button type="button" class="btn icon" :title="g('groups.head.search')" :aria-label="g('groups.head.search')" @click="openSearch">
            <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
          </button>
          <template v-if="topicState === 'discussing' || topicState === 'paused'">
            <button type="button" class="btn lab" data-testid="group-pause" :aria-label="topicState === 'paused' ? g('groups.head.resume') : g('groups.head.pause')" @click="togglePause">
              <span class="ic" :style="{ '--ic': topicState === 'paused' ? 'url(/icons/groups/play.svg)' : 'url(/icons/groups/pause.svg)' }" />
              <span class="bl">{{ topicState === 'paused' ? g('groups.head.resume') : g('groups.head.pause') }}</span>
            </button>
            <button type="button" class="btn lab" data-testid="group-end" :aria-label="g('groups.head.end')" @click="openEnd">
              <span class="ic" style="--ic: url(/icons/groups/flag.svg)" /><span class="bl">{{ g('groups.head.end') }}</span>
            </button>
          </template>
          <button v-else-if="topicState === 'ended' && latestMinutes" type="button" class="btn" data-testid="group-minutes-head" @click="openGroupFile(latestMinutes.path, latestMinutes.version)">{{ g('groups.aside.minutes') }}</button>
          <button v-if="topicState === 'ended'" type="button" class="btn primary" data-testid="group-new-topic" @click="openTopic">{{ g('groups.head.newTopic') }}</button>
        </div>
       </div>
      </header>

      <!-- 消息区与对话页同一种写法：滚动元素宽 = 栏左边距 + 栏宽，滚动条贴在栏右边缘；右侧留白是单独一层，滚轮转给消息流。 -->
      <div class="gp-view">
      <div ref="flow" class="gp-flow">
       <div class="gp-col gp-msgs" data-testid="group-flow-col">
        <button v-if="groups.olderBefore[groupId] !== undefined" type="button" class="older" @click="olderMessages">{{ g('groups.msg.older') }}</button>
        <template v-for="r in rows" :key="r.key">
          <div v-if="r.kind === 'skips'" class="sysline">{{ r.names.length > 1 ? g('groups.msg.skippedMany', { names: r.names.join('、') }) : g('groups.msg.skipped', { name: r.names[0] }) }}</div>
          <div v-else-if="r.kind === 'sys'" class="sysline">{{ r.text }}</div>
          <!-- 纪要卡：话题结束后消息流里的一条系统消息，居中、底色同系统行，不跟在哪位成员的发言后面。摘要几行，「查看全文」用文件预览器打开；上滑仍是讨论历史。 -->
          <article v-else-if="r.m.kind === 'minutes' && r.m.minutes" class="mcard" data-testid="group-minutes-card">
            <header class="mcard-h">
              <span class="mcard-ic" aria-hidden="true"></span>
              <span class="mcard-t">{{ g('groups.minutes.cardTitle', { topic: minutesTitleOf(r.m.minutes.path) }) }}</span>
              <span class="mcard-by">{{ [nameOf(r.m.authorMemberId ?? ''), listTime(r.m.at)].filter(Boolean).join(' · ') }}</span>
            </header>
            <ul class="mcard-sum"><li v-for="x in r.m.minutes.summary" :key="x">{{ x }}</li></ul>
            <footer class="mcard-f">
              <HeadBarButton docked data-testid="group-minutes-open" @click="openGroupFile(r.m.minutes.path, r.m.minutes.version)">{{ g('groups.minutes.openFull') }}</HeadBarButton>
              <HeadBarButton docked data-testid="group-minutes-download" @click="downloadMinutesOf(r.m.minutes.path, r.m.minutes.version)"><span class="ic" style="--ic: url(/icons/wb/download.svg)" />{{ g('groups.minutes.download') }}</HeadBarButton>
              <span class="mcard-path">{{ r.m.minutes.path }} · {{ g('groups.minutes.version', { v: r.m.minutes.version }) }}</span>
            </footer>
          </article>
          <!-- 你发的：靠右的气泡（与对话页里你的消息同一种样子），上面一行小字只说「问全群」或时间 -->
          <div v-else-if="r.m.authorKind === 'owner'" class="mine" data-testid="group-msg-mine">
            <p class="mine-meta"><span v-if="r.m.toAll" class="tag">{{ g('groups.msg.toAll') }}</span><span>{{ listTime(r.m.at) }}</span></p>
            <div class="mine-bubble"><template v-for="(s, i) in segments(r.m)" :key="i"><span v-if="s.at" class="mention">{{ s.t }}</span><template v-else>{{ s.t }}</template></template></div>
          </div>
          <div v-else class="msg" data-testid="group-msg">
            <GroupAvatar v-if="r.m.authorKind === 'human' || isBotAuthor(r.m.authorMemberId)" vendor="" :size="30" :initial="initialOf(nameOf(r.m.authorMemberId ?? ''))" :label="nameOf(r.m.authorMemberId ?? '')" />
            <GroupAvatar v-else :vendor="memberOf(r.m.authorMemberId)?.vendor ?? ''" :size="30" :label="memberOf(r.m.authorMemberId) ? agentName(memberOf(r.m.authorMemberId)!) : undefined" />
            <div class="bd">
              <div class="mh">
                <span class="who">{{ nameOf(r.m.authorMemberId ?? '') }}</span>
                <small v-if="r.m.authorKind === 'human'" class="badge">{{ g('groups.member.external') }}</small>
                <small v-else-if="isBotAuthor(r.m.authorMemberId)" class="badge" data-testid="group-msg-bot-badge">{{ g('automations.runDlg.badge') }}</small>
                <span v-else-if="memberOf(r.m.authorMemberId) && !isBotAuthor(r.m.authorMemberId)" class="where">{{ machineOf(memberOf(r.m.authorMemberId)!) }} · {{ agentName(memberOf(r.m.authorMemberId)!) }}</span>
                <span class="at">{{ listTime(r.m.at) }}</span>
              </div>
              <div class="tx"><MarkdownRenderer :text="r.m.text" variant="chat" /></div>
              <button v-if="r.m.truncated" type="button" class="fileref" @click="openFullMessage(r.m.fullLink)">
                <span class="ic" style="--ic: url(/icons/groups/file.svg)" />{{ g('groups.msg.truncated') }}<template v-if="parseGroupFileLink(r.m.fullLink, groupId)"> · {{ parseGroupFileLink(r.m.fullLink, groupId)?.path }}</template>
              </button>
            </div>
          </div>
        </template>
       </div>
      </div>
      <!-- 等待浮层：浮在消息区底部的留白里，不在消息流里、不占位；出现与消失都不改变任何消息的位置与高度。 -->
      <p v-if="thinkingNames.length" class="gp-waiting" role="status" aria-live="polite" data-testid="group-waiting"><ChatStatusKite state="working" :size="14" /><span>{{ waitingText(thinkingNames) }}</span></p>
      <div v-if="layout.mode === 'center'" class="gp-gutter" @wheel="onGutterWheel"></div>
      </div>

      <div class="gp-foot"><div class="gp-col" data-testid="group-compose-col">
      <div class="gp-compose" :class="{ off: closed }">
        <div v-if="atOpen" class="atpop">
          <button v-for="m in askable" :key="m.memberId" type="button" @click="insertAt(m)">
            <GroupAvatar :vendor="m.vendor" :size="20" />{{ m.name }}<span class="where">{{ machineOf(m) }}</span>
          </button>
        </div>
        <textarea v-model="draft" rows="2" :placeholder="placeholder" :disabled="closed" data-testid="group-draft" @input="onDraftInput" @keydown.enter.exact.prevent="send" />
        <div class="cbar">
          <button type="button" class="btn icon" :disabled="closed" :aria-label="g('groups.composer.at')" @click="atOpen = !atOpen">
            <span class="ic" style="--ic: url(/icons/groups/at.svg)" />
          </button>
          <span class="chint" :class="{ warn: overLimit }">{{ overLimit ? g('groups.composer.limit', { n: draft.length, max: maxChars }) : composerHint }}</span>
          <button type="button" class="btn primary" :disabled="!draft.trim() || closed || sending" data-testid="group-send" @click="send">{{ g('groups.composer.send') }}</button>
        </div>
      </div>
      </div></div>
    </section>

    <aside ref="asideEl" class="gp-aside conv-aside" :class="{ collapsed: asideCollapsed }" data-testid="group-aside" :data-collapsed="asideCollapsed ? '1' : '0'">
      <!-- 收起态：细 rail（展开钮 + 成员、本话题、群文件三个图标，点图标 = 展开并滚到那一节）。 -->
      <template v-if="asideCollapsed">
        <button type="button" class="gp-aside-btn" data-testid="group-aside-expand" :title="t('aside.expand')" :aria-label="t('aside.expand')" @click="toggleAsideCollapsed"><ChevronIcon :size="15" dir="left" /></button>
        <button v-for="s in railSections" :key="s.key" type="button" class="gp-aside-btn" :data-testid="`group-aside-rail-${s.key}`" :title="s.label" :aria-label="s.label" @click="openAsideAt(s.key)"><span class="ic" :style="{ '--ic': `url(${s.icon})` }" /></button>
      </template>
      <template v-else>
      <div class="gp-aside-top">
        <button type="button" class="gp-aside-btn" data-testid="group-aside-collapse" :title="t('aside.collapse')" :aria-label="t('aside.collapse')" @click="toggleAsideCollapsed"><ChevronIcon :size="16" dir="right" /></button>
      </div>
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
        <div v-for="m in members" :key="m.memberId" class="mem" :data-state="m.state" data-testid="group-member">
          <GroupAvatar v-if="isHuman(m) || isBot(m)" vendor="" :size="26" :initial="initialOf(memberName(m))" :label="memberName(m)" />
          <GroupAvatar v-else :vendor="m.vendor" :size="26" :dim="m.offline || isJoining(m) || isJoinFailed(m)" :label="agentName(m)" :ring="memberRing(m)" />
          <span class="mcol">
            <span class="mn"><span class="nm">{{ memberName(m) }}</span><small v-if="isHuman(m)" class="badge">{{ g('groups.member.external') }}</small><small v-if="isBot(m)" class="badge" data-testid="group-member-bot-badge">{{ g('automations.runDlg.badge') }}</small><small v-if="group.moderatorMemberId === m.memberId" class="badge">{{ g('groups.member.moderator') }}</small><small v-if="m.canInvite" class="badge">{{ g('groups.member.canInvite') }}</small></span>
            <span v-if="!isHuman(m) && !isBot(m)" class="where" :class="{ off: memberSub(m, machineOf(m), closed).warn }">{{ memberSub(m, machineOf(m), closed).text }}</span>
            <span v-if="waitNote(m)" class="where" data-testid="group-member-wait">{{ waitNote(m) }}</span>
            <span v-if="m.role" class="role" :title="m.role">{{ m.role }}</span>
          </span>
          <span v-if="memberPill(m, topic)" class="ms" :class="memberPill(m, topic)?.cls" data-testid="group-member-pill">{{ memberPill(m, topic)?.text }}</span>
          <button type="button" class="more" :aria-label="m.name" :aria-expanded="menuFor === m.memberId" aria-haspopup="menu" data-testid="group-member-more" @click="toggleMenu(m, $event)">⋯</button>
        </div>
      </section>

      <section v-if="topic" data-sec="topic">
        <div class="sh">
          <span>{{ g('groups.aside.topic') }}</span>
          <button v-if="topicState !== 'ended'" type="button" class="lnk" @click="openRules">{{ g('groups.aside.editRules') }}</button>
        </div>
        <div class="kv"><span>{{ g('groups.aside.rounds') }}</span><span>{{ g('groups.aside.roundsValue', { n: topic.round, max: topic.maxRounds }) }}</span></div>
        <div class="kv">
          <span>{{ g('groups.aside.usage') }}</span>
          <span>{{ usageText(topic) }}</span>
        </div>
        <div v-if="topic.usageMode !== 'rounds_only'" class="meter"><span :style="{ width: usagePct + '%' }" :class="{ full: usagePct >= 100 }" /></div>
        <div class="kv"><span>{{ g('groups.aside.rules') }}</span><span>{{ g('groups.aside.rulesValue', { n: maxChars }) }}</span></div>
      </section>

      <section data-sec="files">
        <div class="sh">
          <span>{{ g('groups.aside.files') }}</span>
          <button type="button" class="lnk" @click="filesOpen = true">{{ g('groups.aside.filesMore', { n: files.length }) }}</button>
        </div>
        <button v-for="f in files.slice(0, 4)" :key="f.path" type="button" class="file" @click="openGroupFile(f.path, f.version)">
          <span class="ic" style="--ic: url(/icons/groups/file.svg)" />
          <span class="fn">{{ f.path }}</span>
          <span class="fv">v{{ f.version }}</span>
        </button>
      </section>

      <section v-if="pastTopics.length">
        <div class="sh"><span>{{ g('groups.aside.history') }}</span></div>
        <button v-for="p in pastTopics" :key="p.path" type="button" class="file" @click="openGroupFile(p.path, p.version)">
          <span class="fn">{{ p.title }}</span><span class="fv">{{ listTime(p.at) }}</span>
        </button>
      </section>
      </template>
    </aside>
    </div>

    <AnchoredPopover :open="!!menuMember" :anchor="menuAnchor" placement="bottom-end" :gap="4" role="menu" :label="menuMember?.name" testid="group-member-menu" @close="menuFor = ''">
      <div v-if="menuMember" class="mmenu">
        <button v-if="isJoinFailed(menuMember)" type="button" role="menuitem" @click="menuAct(retryJoin)">{{ g('groups.member.retry') }}</button>
        <button v-else-if="isBot(menuMember)" type="button" role="menuitem" data-testid="group-member-open-automation" @click="menuAct(openAutomation)">{{ g('automations.act.openAutomation') }}</button>
        <template v-else-if="!isHuman(menuMember)">
          <button type="button" role="menuitem" :disabled="topicState !== 'discussing' || isJoining(menuMember) || menuMember.ended" @click="menuAct(nominate)">{{ g('groups.member.nominate') }}</button>
          <button type="button" role="menuitem" @click="menuAct(makeModerator)">{{ g('groups.member.makeModerator') }}</button>
          <button type="button" role="menuitem" @click="menuAct(toggleInvite)">{{ menuMember.canInvite ? g('groups.member.stopInvite') : g('groups.member.allowInvite') }}</button>
          <button v-if="canNudge(menuMember)" type="button" role="menuitem" data-testid="group-member-send-now" @click="menuAct(sendNow)">{{ stagedWords.insert }}</button>
          <button v-if="canNudge(menuMember)" type="button" role="menuitem" data-testid="group-member-force" @click="menuAct(forceNow)">{{ chatWords.delForce }}</button>
          <button v-if="menuMember.sessionId" type="button" role="menuitem" @click="menuAct(openConversation)">{{ g('groups.member.openConversation') }}</button>
        </template>
        <button type="button" role="menuitem" class="danger" data-testid="group-member-remove" @click="menuAct(removeMember)">
          <i class="wb-ico" style="--src: url(/icons/wb/trash.svg)" aria-hidden="true"></i>{{ g('groups.member.remove') }}
        </button>
      </div>
    </AnchoredPopover>

    <!-- 拉人进群：默认新开对话（电脑 → 智能体 → 模型 → 思考深度 + 角色与要求），次要方式从进行中的对话里选 -->
    <GroupModal :open="pickOpen" :title="g('groups.pick.title')" wide tall @close="pickOpen = false">
      <GroupMemberPicker v-model="pick" :in-group="inGroup" />
      <template #actions>
        <button type="button" class="btn" @click="pickOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!pickCount || busy" data-testid="group-pick-submit" @click="submitPick">{{ pick.mode === 'new' ? g('groups.join.submit', { n: pickCount }) : g('groups.pick.submit', { n: pickCount }) }}</button>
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
        <button type="button" class="btn primary" :disabled="!topicForm.title.trim() || busy" @click="submitTopic">{{ g('groups.topic.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="endOpen" :title="g('groups.end.title', { topic: topic?.title ?? '' })" @close="endOpen = false">
      <p class="p">{{ g('groups.end.body') }}</p>
      <label class="f">
        <span>{{ g('groups.end.writer') }}</span>
        <KSelect v-model="writer" :options="writerOptions" :label="g('groups.end.writer')" testid="group-end-writer" />
      </label>
      <template #actions>
        <button type="button" class="btn" @click="endOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!writer || busy" data-testid="group-end-confirm" @click="confirmEnd">{{ g('groups.end.confirm') }}</button>
      </template>
    </GroupModal>

    <!-- 纪要全文：产品里看文件的同一个预览器（群文件来源，只读，可全屏，Esc 关闭）；下载等操作放在它的表头。 -->
    <FilePreviewModal v-if="previewDoc" :name="previewDocName" :group-file="previewDoc" @close="previewDoc = null">
      <template #actions>
        <button type="button" class="fp-btn" data-testid="group-doc-download" @click="downloadPreview">{{ g('groups.minutes.download') }}</button>
        <template v-if="minutesDocIsLatest">
          <button type="button" class="fp-btn" :disabled="busy" data-testid="group-doc-plan" @click="openPlan">{{ g('groups.minutes.toPlan') }}</button>
          <button type="button" class="fp-btn" :disabled="busy" data-testid="group-doc-draft" @click="toDraft">{{ g('groups.minutes.toDraft') }}</button>
        </template>
      </template>
    </FilePreviewModal>

    <GroupModal :open="planOpen" :title="g('groups.plan.title')" @close="planOpen = false">
      <label class="f">
        <span>{{ g('groups.plan.project') }}</span>
        <input v-model="planProject" list="gp-projects" />
        <datalist id="gp-projects"><option v-for="p in planProjects" :key="p" :value="p" /></datalist>
        <small>{{ g('groups.plan.projectHint') }}</small>
      </label>
      <label class="f"><span>{{ g('groups.plan.docName') }}</span><input v-model="planTitle" /></label>
      <template #actions>
        <button type="button" class="btn" @click="planOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!planProject.trim() || !planTitle.trim() || busy" @click="submitPlan">{{ g('groups.plan.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="rulesOpen" :title="g('groups.rules.title')" @close="rulesOpen = false">
      <div class="rules col">
        <label>{{ g('groups.create.maxChars') }} <input v-model.number="rulesForm.maxChars" type="number" min="50" max="1000" /> {{ g('groups.create.maxCharsUnit') }}</label>
        <label>{{ g('groups.create.maxRounds') }} <input v-model.number="rulesForm.maxRounds" type="number" min="1" max="50" /> {{ g('groups.create.maxRoundsUnit') }}</label>
        <label>{{ g('groups.create.budget') }} $ <input v-model.number="rulesForm.budget" type="number" min="0" step="0.5" /></label>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="rulesOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="busy" @click="saveRules">{{ g('groups.rules.submit') }}</button>
      </template>
    </GroupModal>

    <GroupModal :open="searchOpen" :title="g('groups.search.title')" wide @close="searchOpen = false">
      <div class="srow">
        <input v-model="searchQ" :placeholder="g('groups.search.ph')" />
        <KSelect v-model="searchMember" :options="memberFilterOptions" :label="g('groups.search.member')" testid="group-search-member" />
      </div>
      <div class="hits">
        <div v-for="m in searchHits" :key="m.seq" class="hit"><b>{{ nameOf(m.authorMemberId ?? (m.authorKind === 'owner' ? 'owner' : '')) }}</b> <span class="where">{{ listTime(m.at) }}</span><div>{{ m.text }}</div></div>
        <button v-if="searchMore !== undefined" type="button" class="lnk" @click="runSearch(searchMore)">{{ g('groups.search.more') }}</button>
        <div v-if="!searchHits.length" class="where">{{ g('groups.search.empty') }}</div>
      </div>
    </GroupModal>

    <GroupModal :open="filesOpen" :title="g('groups.files.title')" wide @close="filesOpen = false">
      <div class="hits">
        <button v-for="f in files" :key="f.path" type="button" class="file wide" @click="filesOpen = false; openGroupFile(f.path, f.version)">
          <span class="ic" style="--ic: url(/icons/groups/file.svg)" />
          <span class="fn">{{ f.path }}</span>
          <span class="fv">{{ g('groups.files.version', { n: f.version }) }}</span>
          <span class="where">{{ g('groups.files.by', { name: fileWriter(f), time: listTime(f.createdAt) }) }}</span>
        </button>
      </div>
    </GroupModal>
  </section>
</template>

<style scoped>
/* 与「会话」页主区同一套骨架：左边内容直接放在页面底色上，右边详情是一块卡片（同 .ac-details-panel）。 */
/* 主区骨架与右栏宽度、收起、窄屏浮层与对话页同一份（styles/convFrame.css 的 .conv-body / .conv-aside）。 */
.gp { flex: 1 1 auto; min-width: 0; min-height: 0; color: var(--ink); }
.gp-body { min-height: 0; }
.gp-main { flex: 1 1 0; container-type: inline-size; container-name: gpmain; display: flex; flex-direction: column; min-width: 0; min-height: 0; }
.gp-aside { display: flex; flex-direction: column; gap: 16px; min-width: 0; padding: 12px 14px; overflow-y: auto; box-sizing: border-box; background: var(--paper-2); border-left: 1px solid var(--line); }
.gp-aside.collapsed { padding: 10px 4px; align-items: center; gap: 8px; overflow: hidden; }
.gp-aside-top { display: flex; justify-content: flex-end; flex: none; margin: -4px 0 -8px; }
.gp-aside-btn { display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border: none; background: transparent; color: var(--ink-faint); border-radius: 8px; cursor: pointer; }
.gp-aside-btn:hover { color: var(--azure); background: var(--paper-3); }
.gp-aside-btn:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
/* 页头、消息、输入框同在对话栏里：.gp-col 与对话页的 .chv-col 同一种规则，数值来自 chat/chatColumn.ts 挂的 --chv-x / --chv-col / --chv-pad。 */
.gp-col { box-sizing: border-box; width: var(--chv-col); margin-left: var(--chv-x); padding: 0 var(--chv-pad); }
.gp-head { padding: 4px 0 10px; border-bottom: 1px solid var(--line); }
.gp-head-in { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.hl { min-width: 0; }
.title { display: flex; align-items: center; gap: 8px; min-width: 0; font-size: 16px; font-weight: 600; }
.tn { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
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

/* 消息区：滚动元素宽 = 栏左边距 + 栏宽（占满版式等于整宽），滚动条贴在栏右边缘；栏内上下留白与对话页相同（20 / 24）。 */
.gp-view { position: relative; flex: 1; min-height: 0; display: flex; flex-direction: column; }
.gp-flow { box-sizing: border-box; width: calc(var(--chv-x, 0px) + var(--chv-col, 100%)); max-width: 100%; flex: 1; min-height: 0; overflow-y: auto; overscroll-behavior: contain; scrollbar-gutter: stable; }
/* 消息块、纪要卡、系统行之间同一个间距 16px（对话页每行之间是 6px，没有现成变量可复用）；同一条消息里头像与正文之间的间距不动。 */
.gp-msgs { display: flex; flex-direction: column; gap: 16px; width: auto; padding-top: 20px; padding-bottom: 24px; }
.gp-waiting { position: absolute; bottom: 2px; left: calc(var(--chv-x, 0px) + var(--chv-pad, 0px)); z-index: 1; margin: 0; display: inline-flex; align-items: center; gap: 6px; box-sizing: border-box; height: 20px; padding: 0 8px; border-radius: 999px; background: var(--paper-2); color: var(--ink-2); font-size: 12px; line-height: 20px; white-space: nowrap; max-width: calc(var(--chv-col, 100%) - 2 * var(--chv-pad, 0px)); overflow: hidden; text-overflow: ellipsis; pointer-events: none; }
.gp-gutter { position: absolute; top: 0; bottom: 0; left: calc(var(--chv-x, 0px) + var(--chv-col, 100%)); right: 0; z-index: 2; }
.older { align-self: center; flex: none; padding: 3px 12px; border: 1px solid var(--line-2); border-radius: 999px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; }
.older:hover { background: var(--paper-3); }
.sysline { align-self: center; max-width: 80%; font-size: 12px; color: var(--ink-2); padding: 2px 10px; border-radius: 999px; background: var(--paper-3); text-align: center; text-wrap: balance; }
.msg { display: flex; gap: 10px; max-width: min(86%, 720px); }
.bd { min-width: 0; flex: 1; }
.mh { display: flex; align-items: baseline; gap: 6px; font-size: 13px; }
.who { font-weight: 600; }
.where { color: var(--gt-meta); font-size: 12px; }
.mh .at { margin-left: 8px; color: var(--gt-meta); font-size: 12px; }
.tx { margin-top: 3px; line-height: 1.65; color: var(--ink); text-wrap: pretty; }
.fileref { margin-top: 6px; display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--gt-accent); background: none; border: 1px dashed var(--line-2); border-radius: 8px; padding: 3px 8px; cursor: pointer; }
/* 你的消息：与对话页 ChatUserBubble 同一种气泡（靠右、浅一级底色、16px 圆角），@ 到的名字同一种高亮。 */
.mine { display: flex; flex-direction: column; align-items: flex-end; gap: 4px; }
.mine-meta { display: flex; align-items: center; gap: 6px; margin: 0; font-size: 12px; color: var(--gt-meta); }
.mine-bubble { max-width: min(78%, 560px); padding: 9px 14px; border-radius: 16px; background: var(--paper-3); color: var(--ink); line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; }
/* 纪要卡是系统消息：与「你开了新话题」那类系统行一样居中、底色同 .sysline，不跟在哪位成员的发言后面；宽度适中。 */
.mcard { display: flex; flex-direction: column; align-items: stretch; flex: none; align-self: center; box-sizing: border-box; width: min(520px, 92%); margin: 6px 0; padding: 12px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-3); }
.mcard-h { display: flex; align-items: center; gap: 8px; min-width: 0; }
.mcard-ic { flex: none; width: 16px; height: 16px; background: var(--ink-2); -webkit-mask: url(/icons/wb/doc.svg) center / contain no-repeat; mask: url(/icons/wb/doc.svg) center / contain no-repeat; }
.mcard-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; font-size: 14px; color: var(--ink); }
.mcard-by { flex: none; margin-left: auto; font-size: 12px; color: var(--gt-meta); }
.mcard-sum { margin: 8px 0 10px; padding-left: 18px; font-size: 13px; line-height: 1.65; color: var(--ink); }
.mcard-f { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.mcard-path { margin-left: auto; font-size: 12px; color: var(--gt-meta); }
.mention { color: var(--gt-accent); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.tag { font-size: 11px; color: var(--gt-accent); background: var(--azure-wash); padding: 0 6px; border-radius: 6px; }

/* 输入栏：与对话页的输入区同一种排法，底部留白 4px 0 14px。 */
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
.mn { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 4px; min-width: 0; font-size: 13px; }
.nm { max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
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
.mmenu { display: flex; flex-direction: column; min-width: 160px; }
.mmenu button { display: flex; align-items: center; gap: 8px; text-align: left; padding: 6px 10px; border: 0; background: none; color: var(--ink); border-radius: 6px; cursor: pointer; font: inherit; font-size: 13px; }
.mmenu button:hover:not(:disabled), .mmenu button:focus-visible { background: var(--paper-3); outline: none; }
.mmenu button:disabled { opacity: .45; cursor: default; }
/* 危险项：文字走 --gt-bad（浅色 --ink、深色 --verm-ink，都过 AA），前面一枚 --vermilion 的图标，悬停底色 --verm-wash。 */
.mmenu .danger { color: var(--gt-bad); }
.mmenu .danger .wb-ico { width: 14px; height: 14px; color: var(--vermilion); }
.mmenu .danger:hover:not(:disabled), .mmenu .danger:focus-visible { background: var(--verm-wash); }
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
.f input, .srow input { height: 32px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); padding: 0 10px; box-sizing: border-box; font: inherit; }
.f small, .p { color: var(--gt-meta); font-size: 12px; line-height: 1.6; }
.rules { display: flex; flex-wrap: wrap; gap: 10px 16px; font-size: 13px; color: var(--ink-2); }
.rules.col { flex-direction: column; }
.rules input { width: 72px; height: 28px; margin: 0 4px; border-radius: 6px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); }
.srow { display: flex; gap: 8px; margin-bottom: 10px; }
.srow input { flex: 1; }
.hits { display: flex; flex-direction: column; gap: 8px; flex: 1 1 auto; min-height: 0; overflow: auto; }
.hit { font-size: 13px; line-height: 1.6; padding: 6px 8px; border-radius: 8px; background: var(--paper-2); }
/* 主栏窄（≤ 480）：页头的暂停、结束话题只留图标（aria-label 写全），群名单行省略，不挤成一字一行。 */
@container gpmain (max-width: 480px) {
  .btn.lab { width: 30px; padding: 0; justify-content: center; }
  .btn.lab .bl { display: none; }
}
</style>
