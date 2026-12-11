<script setup lang="ts">
// 群组页（信息架构预览，假数据，不接后端）。
// 布局沿用「会话」页三栏：左 群列表，中 消息流 + 输入框，右 成员 / 本话题 / 群文件。
// 提示一律浮层（toast），不插进文档流；新建 / 编辑一律弹框；消息流与群文件只在各自区域内滚动。
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { registerMessages, t, type TParams } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { dismissToast, toast as rawToast, useToasts } from '../composables/useToast'
import type { ToastAction, ToastItem } from '../composables/useToast'

// 本页的结果提示一次只留一条：新的一条出现前先收起上一条，避免两条叠在同一位置互相压住。
const toastItems = useToasts().items
function toast(message: string, ttlMs = 4000, kind: ToastItem['kind'] = 'info', action?: ToastAction) {
  for (const it of [...toastItems.value]) dismissToast(it.id)
  rawToast(message, ttlMs, kind, action)
}
function toastSuccess(message: string, ttlMs = 3500) {
  toast(message, ttlMs, 'success')
}
import GroupModal from './groups/GroupModal.vue'
import { groupsMessages } from './groups/groupsCopy'
import { candidateProjects, candidateSessions, groups as seedGroups, minutesSample, type GroupMember, type GroupMessage, type GroupSummary } from './groups/groupsMock'

registerMessages(groupsMessages)
const g = (key: string, p?: TParams) => t(key as MessageKey, p)

const route = useRoute()
const router = useRouter()

// ── 预览状态（只在预览里有，用来逐个看每种状态的样子）──
const PREVIEW_STATES = ['discussing', 'paused', 'ended', 'empty'] as const
type PreviewState = (typeof PREVIEW_STATES)[number]
const pv = ref<PreviewState>((PREVIEW_STATES as readonly string[]).includes(String(route.query.pv)) ? (route.query.pv as PreviewState) : 'discussing')
// 预览状态只在进入时从地址读取，切换时不改地址（改地址会让外层调试页重新载入本页）。

const all = ref<GroupSummary[]>(JSON.parse(JSON.stringify(seedGroups)))
const list = computed(() => (pv.value === 'empty' ? [] : all.value))
const selectedId = ref<string>('grp_prd')
watch(pv, (v) => {
  if (v === 'discussing') selectedId.value = 'grp_prd'
  if (v === 'paused') selectedId.value = 'grp_arch'
  if (v === 'ended') selectedId.value = 'grp_name'
}, { immediate: true })
const group = computed(() => list.value.find((x) => x.groupId === selectedId.value) ?? null)
const filter = ref('')
const shown = computed(() => list.value.filter((x) => !filter.value || x.name.includes(filter.value)))

function memberOf(id: string): GroupMember | undefined {
  return group.value?.members.find((m) => m.memberId === id)
}
function who(id: string): string {
  return id === 'owner' ? g('groups.msg.you') : memberOf(id)?.name ?? ''
}

const topicState = computed(() => group.value?.topic?.state ?? 'ended')
const statePill = computed(() => {
  const tp = group.value?.topic
  if (!tp) return { text: g('groups.head.noTopic'), cls: 'idle' }
  if (tp.state === 'paused') return { text: g(tp.pauseReason === 'budget' ? 'groups.state.pausedBudget' : tp.pauseReason === 'rounds' ? 'groups.state.pausedRounds' : 'groups.state.paused'), cls: 'paused' }
  if (tp.state === 'ending') return { text: g('groups.state.ending'), cls: 'ending' }
  if (tp.state === 'ended') return { text: g('groups.state.ended'), cls: 'ended' }
  return { text: g('groups.state.discussing'), cls: 'live' }
})
function listState(x: GroupSummary): { text: string; cls: string } {
  const s = x.topic?.state
  if (s === 'discussing') return { text: g('groups.list.discussing'), cls: 'live' }
  if (s === 'paused') return { text: g('groups.list.paused'), cls: 'paused' }
  if (s === 'ending') return { text: g('groups.state.ending'), cls: 'ending' }
  if (s === 'ended') return { text: g('groups.list.ended'), cls: 'ended' }
  return { text: g('groups.list.idle'), cls: 'idle' }
}

function sysText(m: GroupMessage): string {
  const tp = group.value?.topic
  switch (m.text) {
    case 'topicStart': return g('groups.sys.topicStart', { who: g('groups.msg.you'), topic: tp?.title ?? '' })
    case 'rounds': return g('groups.sys.rounds', { n: tp?.maxRounds ?? 0 })
    case 'pausedBudget': return g('groups.sys.pausedBudget', { limit: money(tp?.budgetUsd ?? 0) })
    case 'paused': return g('groups.sys.paused')
    case 'resumed': return g('groups.sys.resumed')
    default: return m.text
  }
}
function money(v: number): string {
  return `$${v.toFixed(2)}`
}

// 连续的「跳过」合成一行，不占多行。
type Row = { key: string; kind: 'msg'; m: GroupMessage } | { key: string; kind: 'skips'; names: string[] }
const rows = computed<Row[]>(() => {
  const out: Row[] = []
  for (const m of group.value?.messages ?? []) {
    const last = out[out.length - 1]
    if (m.kind === 'skip') {
      if (last && last.kind === 'skips') last.names.push(who(m.from))
      else out.push({ key: `s${m.seq}`, kind: 'skips', names: [who(m.from)] })
    } else out.push({ key: `m${m.seq}`, kind: 'msg', m })
  }
  return out
})

const flow = ref<HTMLElement | null>(null)
async function scrollToEnd() {
  await nextTick()
  if (flow.value) flow.value.scrollTop = flow.value.scrollHeight
}
watch(selectedId, () => void scrollToEnd())
onMounted(() => void scrollToEnd())

// ── 输入框：@ 与问全群 ──
const draft = ref('')
const mentioned = computed(() => (group.value?.members ?? []).filter((m) => draft.value.includes(`@${m.name}`)))
const composerHint = computed(() => {
  if (!draft.value.trim()) return ''
  if (mentioned.value.length) return g('groups.composer.hintAt', { names: mentioned.value.map((m) => m.name).join('、') })
  return g('groups.composer.hintAll', { n: group.value?.members.length ?? 0 })
})
const overLimit = computed(() => draft.value.length > (group.value?.maxChars ?? 200))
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
function send() {
  const grp = group.value
  if (!grp || !draft.value.trim() || closed.value) return
  const ids = mentioned.value.map((m) => m.memberId)
  grp.messages.push({ seq: grp.messages.length + 1, kind: 'say', from: 'owner', text: draft.value.trim(), mentions: ids, toAll: !ids.length, at: now() })
  if (topicState.value === 'discussing') {
    for (const m of grp.members) if (!ids.length || ids.includes(m.memberId)) m.state = m.offline ? 'queued' : 'thinking'
  }
  grp.lastText = draft.value.trim()
  draft.value = ''
  void scrollToEnd()
}
function now(): string {
  const d = new Date()
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

// ── 控场 ──
function togglePause() {
  const grp = group.value
  if (!grp?.topic) return
  if (grp.topic.state === 'paused') {
    grp.topic.state = 'discussing'
    grp.topic.pauseReason = ''
    grp.messages.push({ seq: grp.messages.length + 1, kind: 'system', from: 'owner', text: 'resumed', at: now() })
    for (const m of grp.members) m.state = 'read'
    pv.value = 'discussing'
  } else {
    grp.topic.state = 'paused'
    grp.topic.pauseReason = 'owner'
    grp.messages.push({ seq: grp.messages.length + 1, kind: 'system', from: 'owner', text: 'paused', at: now() })
    for (const m of grp.members) m.state = 'paused'
  }
  void scrollToEnd()
}
function nominate(m: GroupMember) {
  const grp = group.value
  if (!grp) return
  grp.messages.push({ seq: grp.messages.length + 1, kind: 'system', from: 'owner', text: g('groups.sys.nominate', { who: g('groups.msg.you'), name: m.name }), at: now() })
  m.state = 'thinking'
  menuFor.value = ''
  void scrollToEnd()
}
const menuFor = ref('')
const moderator = ref('')
function makeModerator(m: GroupMember) {
  moderator.value = m.memberId
  menuFor.value = ''
  toastSuccess(g('groups.member.moderatorDone', { name: m.name }))
}

// ── 弹框 ──
const createOpen = ref(false)
const topicOpen = ref(false)
const topicForm = ref({ title: '', maxRounds: 5, budget: 5 })
function openTopic() {
  topicForm.value = { title: '', maxRounds: 5, budget: 5 }
  topicOpen.value = true
}
function submitTopic() {
  const grp = group.value
  topicOpen.value = false
  if (!grp?.topic) return
  grp.topic = { ...grp.topic, title: topicForm.value.title || grp.topic.title, state: 'discussing', pauseReason: '', round: 1, maxRounds: topicForm.value.maxRounds, budgetUsd: topicForm.value.budget, usedUsd: 0, usageComplete: true }
  for (const m of grp.members) m.state = 'thinking'
  grp.messages.push({ seq: grp.messages.length + 1, kind: 'system', from: 'owner', text: 'topicStart', at: now() })
  toastSuccess(g('groups.topic.done', { n: grp.members.length }))
  void scrollToEnd()
}
const pickOpen = ref(false)
const endOpen = ref(false)
const minutesOpen = ref(false)
const planOpen = ref(false)
const rulesOpen = ref(false)
const searchOpen = ref(false)
const filesOpen = ref(false)

const form = ref({ name: '', topic: '', picked: [] as string[], maxChars: 200, maxRounds: 5, budget: 5 })
const pickFilter = ref('')
const pickList = computed(() => candidateSessions.filter((c) => !pickFilter.value || `${c.title}${c.machine}${c.agent}`.toLowerCase().includes(pickFilter.value.toLowerCase())))
function inGroup(sid: string) {
  return !!group.value?.members.some((m) => m.sessionId === sid) && pickOpen.value
}
function togglePick(sid: string) {
  const i = form.value.picked.indexOf(sid)
  if (i >= 0) form.value.picked.splice(i, 1)
  else form.value.picked.push(sid)
}
function openCreate() {
  form.value = { name: '', topic: '', picked: [], maxChars: 200, maxRounds: 5, budget: 5 }
  pickFilter.value = ''
  createOpen.value = true
}
function submitCreate() {
  createOpen.value = false
  toastSuccess(g('groups.create.done', { n: form.value.picked.length || 2 }))
  if (pv.value === 'empty') pv.value = 'discussing'
}
function openPick() {
  form.value.picked = []
  pickFilter.value = ''
  pickOpen.value = true
}
function submitPick() {
  const n = form.value.picked.length
  pickOpen.value = false
  toastSuccess(g('groups.pick.done', { n }))
}

const writer = ref('gm_fable')
function confirmEnd() {
  const grp = group.value
  if (!grp?.topic) return
  endOpen.value = false
  grp.topic.state = 'ending'
  const name = memberOf(writer.value)?.name ?? ''
  toast(g('groups.end.writing', { name }))
  window.setTimeout(() => {
    if (!grp.topic || grp.topic.state !== 'ending') return
    grp.topic.state = 'ended'
    grp.files.unshift({ path: `纪要/${grp.topic.title}.md`, version: 1, by: name, at: now() })
    toastSuccess(g('groups.end.done'))
    minutesOpen.value = true
  }, 1600)
}
function toDraft() {
  minutesOpen.value = false
  toast(g('groups.minutes.draftDone'), 6000, 'success', { label: g('groups.minutes.openDraft'), run: () => void router.push('/actions') })
}
const planProject = ref(candidateProjects[0])
function submitPlan() {
  planOpen.value = false
  minutesOpen.value = false
  toastSuccess(g('groups.minutes.planDone', { project: planProject.value }))
}
function saveRules() {
  rulesOpen.value = false
  toastSuccess(g('groups.rules.done'))
}

const searchQ = ref('')
const searchMember = ref('')
const searchHits = computed(() => (group.value?.messages ?? []).filter((m) => m.kind === 'say' && (!searchQ.value || m.text.includes(searchQ.value)) && (!searchMember.value || m.from === searchMember.value)))

// 成员胶囊跟着话题走：写纪要时只有执笔的那位显示「在写纪要」，其余不显示；话题结束后都不显示。
function memberPill(m: GroupMember): { text: string; cls: string } | null {
  const st = topicState.value
  if (st === 'ending') return m.memberId === writer.value ? { text: g('groups.member.writingMinutes'), cls: 'thinking' } : null
  if (st === 'ended') return null
  if (st === 'paused') return { text: g('groups.member.paused'), cls: 'paused' }
  return { text: g(`groups.member.${m.state}`), cls: m.state }
}
const usagePct = computed(() => {
  const tp = group.value?.topic
  return tp ? Math.min(100, Math.round((tp.usedUsd / tp.budgetUsd) * 100)) : 0
})
</script>

<template>
  <div class="gv" data-testid="groups-view">
    <!-- 左：群列表 -->
    <aside class="gv-list">
      <button type="button" class="gv-new" data-testid="group-new" @click="openCreate">
        <span class="ic" style="--ic: url(/icons/groups/plus.svg)" />{{ g('groups.new') }}
      </button>
      <input v-model="filter" class="gv-filter" :placeholder="g('groups.search')" />
      <div class="gv-rows">
        <button
          v-for="x in shown"
          :key="x.groupId"
          type="button"
          class="gv-row"
          :class="{ on: x.groupId === selectedId }"
          @click="selectedId = x.groupId"
        >
          <div class="r1">
            <span class="dot" :class="listState(x).cls" />
            <span class="name">{{ x.name }}</span>
            <span class="time">{{ x.lastAt }}</span>
          </div>
          <div class="r2">
            <span class="st" :class="listState(x).cls">{{ listState(x).text }}</span>
            <span class="avs">
              <span v-for="m in x.members" :key="m.memberId" class="av" :style="{ background: m.color }" />
              {{ g('groups.list.members', { n: x.members.length }) }}
            </span>
          </div>
          <div class="r3">{{ x.lastText }}</div>
        </button>
      </div>
    </aside>

    <!-- 空态：替换的是中间与右栏内容本身 -->
    <section v-if="!group" class="gv-empty">
      <span class="ic big" style="--ic: url(/icons/groups/group.svg)" />
      <h2>{{ g('groups.empty.title') }}</h2>
      <p>{{ g('groups.empty.body') }}</p>
      <button type="button" class="btn primary" @click="openCreate">{{ g('groups.empty.cta') }}</button>
    </section>

    <!-- 中：消息流 -->
    <section v-else class="gv-main">
      <header class="gv-head">
        <div class="hl">
          <div class="title">{{ group.name }}</div>
          <div class="sub">
            <span class="pill" :class="statePill.cls">{{ statePill.text }}</span>
            <span v-if="group.topic" class="topic">{{ g('groups.head.topic', { topic: group.topic.title }) }}</span>
          </div>
        </div>
        <div class="hr">
          <button type="button" class="btn icon" :title="g('groups.head.search')" @click="searchOpen = true">
            <span class="ic" style="--ic: url(/icons/groups/search.svg)" />
          </button>
          <template v-if="topicState === 'discussing' || topicState === 'paused'">
            <button type="button" class="btn" @click="togglePause">
              <span class="ic" :style="{ '--ic': topicState === 'paused' ? 'url(/icons/groups/play.svg)' : 'url(/icons/groups/pause.svg)' }" />
              {{ topicState === 'paused' ? g('groups.head.resume') : g('groups.head.pause') }}
            </button>
            <button type="button" class="btn" data-testid="group-end" @click="endOpen = true">
              <span class="ic" style="--ic: url(/icons/groups/flag.svg)" />{{ g('groups.head.end') }}
            </button>
          </template>
          <button v-else-if="topicState === 'ended'" type="button" class="btn" @click="minutesOpen = true">{{ g('groups.aside.minutes') }}</button>
          <button v-if="topicState === 'ended'" type="button" class="btn primary" @click="openTopic">{{ g('groups.head.newTopic') }}</button>
        </div>
      </header>

      <div ref="flow" class="gv-flow">
        <template v-for="r in rows" :key="r.key">
          <div v-if="r.kind === 'skips'" class="sysline">{{ r.names.length > 1 ? g('groups.msg.skippedMany', { names: r.names.join('、') }) : g('groups.msg.skipped', { name: r.names[0] }) }}</div>
          <div v-else-if="r.m.kind === 'system'" class="sysline">{{ sysText(r.m) }}</div>
          <div v-else class="msg" :class="{ mine: r.m.from === 'owner' }">
            <span class="av big" :style="{ background: r.m.from === 'owner' ? 'var(--azure)' : memberOf(r.m.from)?.color }" />
            <div class="bd">
              <div class="mh">
                <span class="who">{{ who(r.m.from) }}</span>
                <span v-if="memberOf(r.m.from)" class="where">{{ memberOf(r.m.from)?.machine }} · {{ memberOf(r.m.from)?.agent }}</span>
                <span v-if="r.m.toAll" class="tag">{{ g('groups.msg.toAll') }}</span>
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

      <div class="gv-compose" :class="{ off: closed }">
        <div v-if="atOpen" class="atpop">
          <button v-for="m in group.members" :key="m.memberId" type="button" @click="insertAt(m)">
            <span class="av" :style="{ background: m.color }" />{{ m.name }}<span class="where">{{ m.machine }}</span>
          </button>
        </div>
        <textarea
          v-model="draft"
          rows="2"
          :placeholder="placeholder"
          :disabled="closed"
          @input="onDraftInput"
          @keydown.enter.exact.prevent="send"
        />
        <div class="cbar">
          <button type="button" class="btn icon" :disabled="closed" @click="atOpen = !atOpen">
            <span class="ic" style="--ic: url(/icons/groups/at.svg)" />
          </button>
          <span class="chint" :class="{ warn: overLimit }">{{ overLimit ? g('groups.composer.limit', { n: draft.length, max: group.maxChars }) : composerHint }}</span>
          <button type="button" class="btn primary" :disabled="!draft.trim() || closed" @click="send">{{ g('groups.composer.send') }}</button>
        </div>
      </div>
    </section>

    <!-- 右：成员 / 本话题 / 群文件 -->
    <aside v-if="group" class="gv-aside">
      <section>
        <div class="sh">
          <span>{{ g('groups.aside.members') }}</span>
          <button type="button" class="lnk" @click="openPick">+ {{ g('groups.aside.addMember') }}</button>
        </div>
        <div class="mem owner">
          <span class="av" style="background: var(--azure)" />
          <span class="mn">{{ g('groups.msg.you') }}</span>
          <span class="ms host">{{ g('groups.member.host') }}</span>
        </div>
        <div v-for="m in group.members" :key="m.memberId" class="mem" :title="m.offline ? g('groups.member.offline') : ''">
          <span class="av" :style="{ background: m.color }" />
          <span class="mcol">
            <span class="mn">{{ m.name }}</span>
            <span class="where" :class="{ off: m.offline && !closed }">{{ m.machine }} · {{ m.offline && !closed ? g('groups.member.offline') : m.agent }}</span>
          </span>
          <span v-if="moderator === m.memberId" class="ms host">{{ g('groups.member.moderator') }}</span>
          <span v-if="memberPill(m)" class="ms" :class="memberPill(m)?.cls">{{ memberPill(m)?.text }}</span>
          <button type="button" class="more" @click="menuFor = menuFor === m.memberId ? '' : m.memberId">⋯</button>
          <div v-if="menuFor === m.memberId" class="mmenu">
            <button type="button" :disabled="topicState !== 'discussing'" @click="nominate(m)">{{ g('groups.member.nominate') }}</button>
            <button type="button" @click="makeModerator(m)">{{ g('groups.member.makeModerator') }}</button>
            <button type="button" @click="router.push('/actions')">{{ g('groups.member.openConversation') }}</button>
            <button type="button" class="danger" @click="menuFor = ''">{{ g('groups.member.remove') }}</button>
          </div>
        </div>
      </section>

      <section v-if="group.topic">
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

      <section class="files">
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
        <button v-for="p in group.pastTopics" :key="p.title" type="button" class="file" @click="minutesOpen = true">
          <span class="fn">{{ p.title }}</span><span class="fv">{{ p.endedAt }}</span>
        </button>
      </section>
    </aside>

    <!-- 预览状态切换（只在预览里有；固定在角落，不占布局） -->
    <div class="pv">
      <span>{{ g('groups.preview.label') }}</span>
      <button v-for="s in PREVIEW_STATES" :key="s" type="button" :class="{ on: pv === s }" @click="pv = s">{{ s }}</button>
    </div>

    <!-- 建群 -->
    <GroupModal :open="createOpen" :title="g('groups.create.title')" wide @close="createOpen = false">
      <label class="f"><span>{{ g('groups.create.name') }}</span><input v-model="form.name" :placeholder="g('groups.create.namePh')" /></label>
      <label class="f"><span>{{ g('groups.create.topic') }}</span><input v-model="form.topic" :placeholder="g('groups.create.topicPh')" /></label>
      <div class="f grow">
        <span>{{ g('groups.create.members') }}</span>
        <small>{{ g('groups.create.membersHint') }}</small>
        <input v-model="pickFilter" :placeholder="g('groups.pick.search')" />
        <div class="picks">
          <label v-for="c in pickList" :key="c.sessionId" class="pick" :class="{ dis: c.offline }">
            <input type="checkbox" :checked="form.picked.includes(c.sessionId)" @change="togglePick(c.sessionId)" />
            <span class="mcol"><span class="mn">{{ c.title }}</span><span class="where">{{ c.machine }} · {{ c.agent }}</span></span>
            <span v-if="c.offline" class="note">{{ g('groups.pick.offline') }}</span>
            <span v-else-if="c.busy" class="note">{{ g('groups.pick.busy') }}</span>
          </label>
        </div>
      </div>
      <div class="f">
        <span>{{ g('groups.create.rules') }}</span>
        <div class="rules">
          <label>{{ g('groups.create.maxChars') }} <input v-model.number="form.maxChars" type="number" min="50" max="1000" /> {{ g('groups.create.maxCharsUnit') }}</label>
          <label>{{ g('groups.create.maxRounds') }} <input v-model.number="form.maxRounds" type="number" min="1" max="50" /> {{ g('groups.create.maxRoundsUnit') }}</label>
          <label>{{ g('groups.create.budget') }} $ <input v-model.number="form.budget" type="number" min="0" step="0.5" /></label>
        </div>
        <small>{{ g('groups.create.budgetHint') }}</small>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="createOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="form.picked.length < 2" @click="submitCreate">{{ g('groups.create.submit') }}</button>
      </template>
    </GroupModal>

    <!-- 开新话题 -->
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

    <!-- 拉人 -->
    <GroupModal :open="pickOpen" :title="g('groups.pick.title')" @close="pickOpen = false">
      <input v-model="pickFilter" class="full" :placeholder="g('groups.pick.search')" />
      <div class="picks">
        <label v-for="c in pickList" :key="c.sessionId" class="pick" :class="{ dis: inGroup(c.sessionId) }">
          <input type="checkbox" :disabled="inGroup(c.sessionId)" :checked="inGroup(c.sessionId) || form.picked.includes(c.sessionId)" @change="togglePick(c.sessionId)" />
          <span class="mcol"><span class="mn">{{ c.title }}</span><span class="where">{{ c.machine }} · {{ c.agent }}</span></span>
          <span v-if="inGroup(c.sessionId)" class="note">{{ g('groups.pick.inGroup') }}</span>
          <span v-else-if="c.offline" class="note">{{ g('groups.pick.offline') }}</span>
          <span v-else-if="c.busy" class="note">{{ g('groups.pick.busy') }}</span>
        </label>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="pickOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!form.picked.length" @click="submitPick">{{ g('groups.pick.submit', { n: form.picked.length }) }}</button>
      </template>
    </GroupModal>

    <!-- 结束话题 -->
    <GroupModal :open="endOpen" :title="g('groups.end.title', { topic: group?.topic?.title ?? '' })" @close="endOpen = false">
      <p class="p">{{ g('groups.end.body') }}</p>
      <label class="f">
        <span>{{ g('groups.end.writer') }}</span>
        <select v-model="writer">
          <option v-for="m in group?.members ?? []" :key="m.memberId" :value="m.memberId">{{ m.name }} · {{ m.machine }}</option>
        </select>
      </label>
      <template #actions>
        <button type="button" class="btn" @click="endOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" @click="confirmEnd">{{ g('groups.end.confirm') }}</button>
      </template>
    </GroupModal>

    <!-- 纪要 -->
    <GroupModal :open="minutesOpen" :title="g('groups.minutes.title', { topic: group?.topic?.title ?? '' })" wide @close="minutesOpen = false">
      <div class="mins">
        <h4>{{ g('groups.minutes.conclusion') }}</h4>
        <ul><li v-for="x in minutesSample.conclusion" :key="x">{{ x }}</li></ul>
        <h4>{{ g('groups.minutes.disagreement') }}</h4>
        <ul><li v-for="x in minutesSample.disagreement" :key="x">{{ x }}</li></ul>
        <h4>{{ g('groups.minutes.open') }}</h4>
        <ul><li v-for="x in minutesSample.open" :key="x">{{ x }}</li></ul>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="minutesOpen = false">{{ g('groups.minutes.close') }}</button>
        <button type="button" class="btn" @click="planOpen = true">{{ g('groups.minutes.toPlan') }}</button>
        <button type="button" class="btn primary" @click="toDraft">{{ g('groups.minutes.toDraft') }}</button>
      </template>
    </GroupModal>

    <!-- 转项目预案 -->
    <GroupModal :open="planOpen" :title="g('groups.plan.title')" @close="planOpen = false">
      <label class="f">
        <span>{{ g('groups.plan.project') }}</span>
        <select v-model="planProject"><option v-for="p in candidateProjects" :key="p" :value="p">{{ p }}</option></select>
      </label>
      <label class="f"><span>{{ g('groups.plan.docName') }}</span><input :value="`预案：${group?.topic?.title ?? ''}`" /></label>
      <template #actions>
        <button type="button" class="btn" @click="planOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" @click="submitPlan">{{ g('groups.plan.submit') }}</button>
      </template>
    </GroupModal>

    <!-- 规则 -->
    <GroupModal :open="rulesOpen" :title="g('groups.rules.title')" @close="rulesOpen = false">
      <div class="rules col">
        <label>{{ g('groups.create.maxChars') }} <input type="number" :value="group?.maxChars" /> {{ g('groups.create.maxCharsUnit') }}</label>
        <label>{{ g('groups.create.maxRounds') }} <input type="number" :value="group?.topic?.maxRounds" /> {{ g('groups.create.maxRoundsUnit') }}</label>
        <label>{{ g('groups.create.budget') }} $ <input type="number" :value="group?.topic?.budgetUsd" /></label>
      </div>
      <template #actions>
        <button type="button" class="btn" @click="rulesOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" @click="saveRules">{{ g('groups.rules.submit') }}</button>
      </template>
    </GroupModal>

    <!-- 搜索记录 -->
    <GroupModal :open="searchOpen" :title="g('groups.search.title')" wide @close="searchOpen = false">
      <div class="srow">
        <input v-model="searchQ" :placeholder="g('groups.search.ph')" />
        <select v-model="searchMember">
          <option value="">{{ g('groups.search.member') }}</option>
          <option value="owner">{{ g('groups.msg.you') }}</option>
          <option v-for="m in group?.members ?? []" :key="m.memberId" :value="m.memberId">{{ m.name }}</option>
        </select>
      </div>
      <div class="hits">
        <div v-for="m in searchHits" :key="m.seq" class="hit"><b>{{ who(m.from) }}</b> <span class="where">{{ m.at }}</span><div>{{ m.text }}</div></div>
        <div v-if="!searchHits.length" class="where">{{ g('groups.search.empty') }}</div>
      </div>
    </GroupModal>

    <!-- 群文件 -->
    <GroupModal :open="filesOpen" :title="g('groups.files.title')" wide @close="filesOpen = false">
      <div class="hits">
        <div v-for="f in group?.files ?? []" :key="f.path" class="file wide">
          <span class="ic" style="--ic: url(/icons/groups/file.svg)" />
          <span class="fn">{{ f.path }}</span>
          <span class="fv">{{ g('groups.files.version', { n: f.version }) }}</span>
          <span class="where">{{ g('groups.files.by', { name: f.by, time: f.at }) }}</span>
        </div>
      </div>
    </GroupModal>
  </div>
</template>

<style scoped>
.gv { display: grid; grid-template-columns: 240px minmax(0, 1fr) 300px; gap: 12px; height: calc(100vh - var(--kite-topbar-h, 52px) - 24px); padding: 12px 24px; box-sizing: border-box; color: var(--ink); }
.gv-list, .gv-main, .gv-aside, .gv-empty { background: var(--paper-2); border: 1px solid var(--line); border-radius: 12px; min-height: 0; }
.gv-list { display: flex; flex-direction: column; padding: 10px; gap: 8px; }
.gv-new { display: flex; align-items: center; justify-content: center; gap: 6px; height: 34px; border-radius: 8px; border: 1px solid var(--azure); color: var(--azure); background: var(--azure-wash); font-weight: 600; cursor: pointer; }
.gv-filter, .f input, .f select, .srow input, .srow select, input.full { height: 32px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper); color: var(--ink); padding: 0 10px; box-sizing: border-box; }
.gv-rows { overflow: auto; min-height: 0; display: flex; flex-direction: column; gap: 4px; }
.gv-row { text-align: left; border: 1px solid transparent; border-radius: 10px; padding: 8px; background: none; color: inherit; cursor: pointer; display: flex; flex-direction: column; gap: 3px; }
.gv-row:hover { background: var(--paper-3); }
.gv-row.on { border-color: var(--line-2); background: var(--paper-3); }
.r1, .r2 { display: flex; align-items: center; gap: 6px; }
.r1 .name { font-weight: 600; flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.time, .where { color: var(--ink-faint); font-size: 12px; }
.r2 { justify-content: space-between; font-size: 12px; }
.r3 { font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dot { width: 8px; height: 8px; border-radius: 50%; background: var(--ink-faint); flex: none; }
.dot.live { background: var(--teal); } .dot.paused { background: var(--gold); } .dot.ending { background: var(--azure); }
.st.ending { color: var(--azure-ink); }
.st.live { color: var(--teal-ink); } .st.paused { color: var(--gold-ink); } .st.ended, .st.idle { color: var(--ink-faint); }
.avs { display: inline-flex; align-items: center; gap: 2px; color: var(--ink-faint); }
.av { display: inline-block; width: 10px; height: 10px; border-radius: 50%; flex: none; }
.av.big { width: 28px; height: 28px; border-radius: 8px; }

.gv-empty { grid-column: 2 / 4; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 10px; text-align: center; padding: 24px; }
.gv-empty p { max-width: 30em; color: var(--ink-2); line-height: 1.7; text-wrap: balance; word-break: keep-all; }

.gv-main { display: flex; flex-direction: column; }
.gv-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 12px 16px; border-bottom: 1px solid var(--line); }
.hl { min-width: 0; }
.title { font-size: 16px; font-weight: 600; }
.sub { display: flex; align-items: center; gap: 8px; margin-top: 4px; font-size: 13px; color: var(--ink-2); min-width: 0; }
.topic { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pill { padding: 1px 8px; border-radius: 999px; font-size: 12px; border: 1px solid var(--line); white-space: nowrap; }
.pill.live { color: var(--teal-ink); background: var(--teal-wash); border-color: transparent; }
.pill.paused { color: var(--gold-ink); background: var(--gold-wash); border-color: var(--gold-line); }
.pill.ending { color: var(--azure-ink); background: var(--azure-wash); border-color: transparent; }
.pill.ended, .pill.idle { color: var(--ink-faint); }
.hr { display: flex; gap: 6px; flex: none; }
.btn { display: inline-flex; align-items: center; gap: 6px; height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); cursor: pointer; font-size: 13px; }
.btn.primary { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.btn.icon { width: 30px; padding: 0; justify-content: center; }
.btn:disabled { opacity: .45; cursor: default; }
.ic { display: inline-block; width: 15px; height: 15px; background: currentColor; -webkit-mask: var(--ic) center / contain no-repeat; mask: var(--ic) center / contain no-repeat; flex: none; }
.ic.big { width: 40px; height: 40px; color: var(--azure); }

.gv-flow { flex: 1; min-height: 0; overflow: auto; padding: 16px; display: flex; flex-direction: column; gap: 12px; }
.sysline { align-self: center; font-size: 12px; color: var(--ink-faint); padding: 2px 10px; border-radius: 999px; background: var(--paper-3); }
.msg { display: flex; gap: 10px; }
.bd { min-width: 0; flex: 1; }
.mh { display: flex; align-items: baseline; gap: 6px; font-size: 13px; }
.who { font-weight: 600; }
.tag { font-size: 11px; color: var(--azure-ink); background: var(--azure-wash); padding: 0 6px; border-radius: 6px; }
.mh .at { margin-left: auto; color: var(--ink-faint); font-size: 12px; }
.tx { margin-top: 3px; line-height: 1.65; color: var(--ink); text-wrap: pretty; }
.msg.mine .tx { background: var(--azure-wash); border-radius: 10px; padding: 6px 10px; display: inline-block; }
.fileref { margin-top: 6px; display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--azure); background: none; border: 1px dashed var(--line-2); border-radius: 8px; padding: 3px 8px; cursor: pointer; }

.gv-compose { position: relative; margin: 0 12px 12px; border: 1px solid var(--line-2); border-radius: 12px; background: var(--paper); }
.gv-compose textarea { width: 100%; border: 0; background: none; color: var(--ink); resize: none; padding: 10px 12px; box-sizing: border-box; font: inherit; outline: none; }
.cbar { display: flex; align-items: center; gap: 8px; padding: 0 8px 8px; }
.chint { flex: 1; font-size: 12px; color: var(--ink-faint); min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.chint.warn { color: var(--gold-ink); }
.atpop { position: absolute; left: 8px; bottom: calc(100% + 6px); z-index: 5; background: var(--paper); border: 1px solid var(--line-2); border-radius: 10px; padding: 4px; display: flex; flex-direction: column; min-width: 220px; box-shadow: 0 8px 24px rgba(var(--shadow-rgb), .3); }
.atpop button { display: flex; align-items: center; gap: 8px; padding: 6px 8px; border: 0; background: none; color: var(--ink); border-radius: 6px; cursor: pointer; text-align: left; }
.atpop button:hover { background: var(--paper-3); }
.atpop .where { margin-left: auto; }

.gv-aside { overflow: auto; padding: 12px 14px; display: flex; flex-direction: column; gap: 16px; }
.sh { display: flex; justify-content: space-between; align-items: center; font-size: 13px; font-weight: 600; margin-bottom: 6px; }
.lnk { background: none; border: 0; color: var(--azure); cursor: pointer; font-size: 12px; }
.mem { position: relative; display: flex; align-items: center; gap: 8px; padding: 5px 0; }
.mcol { display: flex; flex-direction: column; min-width: 0; flex: 1; }
.mcol .where { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mn { font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mem.owner .mn { flex: 1; }
.ms { font-size: 12px; padding: 0 8px; border-radius: 999px; white-space: nowrap; border: 1px solid var(--line); color: var(--ink-2); }
.ms.thinking { color: var(--azure-ink); background: var(--azure-wash); border-color: transparent; }
.ms.queued { color: var(--gold-ink); background: var(--gold-wash); border-color: var(--gold-line); }
.ms.read { color: var(--teal-ink); }
.ms.skipped, .ms.paused { color: var(--ink-faint); }
.ms.host { color: var(--azure-ink); }
.more { background: none; border: 0; color: var(--ink-faint); cursor: pointer; width: 20px; }
.mmenu { position: absolute; right: 0; top: 100%; z-index: 5; display: flex; flex-direction: column; background: var(--paper); border: 1px solid var(--line-2); border-radius: 10px; padding: 4px; min-width: 140px; box-shadow: 0 8px 24px rgba(var(--shadow-rgb), .3); }
.mmenu button { text-align: left; padding: 6px 10px; border: 0; background: none; color: var(--ink); border-radius: 6px; cursor: pointer; font-size: 13px; }
.mmenu button:hover { background: var(--paper-3); }
.mmenu button:disabled { opacity: .45; }
.mmenu .danger { color: var(--vermilion); }
.kv { display: flex; justify-content: space-between; gap: 8px; font-size: 13px; padding: 3px 0; color: var(--ink-2); }
.kv span:last-child { color: var(--ink); text-align: right; }
.meter { height: 6px; border-radius: 3px; background: var(--paper-3); overflow: hidden; margin: 2px 0 6px; }
.meter span { display: block; height: 100%; background: var(--teal); }
.meter span.full { background: var(--gold); }
.file { display: flex; align-items: center; gap: 6px; width: 100%; padding: 5px 6px; border: 0; border-radius: 6px; background: none; color: var(--ink); cursor: pointer; font-size: 13px; text-align: left; }
.file:hover { background: var(--paper-3); }
.file .fn { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.file .fv { color: var(--ink-faint); font-size: 12px; }
.file.wide { cursor: default; }

.pv { position: fixed; left: 16px; bottom: 12px; z-index: 50; display: flex; gap: 4px; align-items: center; padding: 4px 6px; border-radius: 10px; background: var(--paper); border: 1px dashed var(--gold-line); font-size: 12px; color: var(--ink-faint); }
.pv button { border: 1px solid var(--line); background: none; color: var(--ink-2); border-radius: 6px; padding: 1px 6px; cursor: pointer; font-size: 12px; }
.pv button.on { color: var(--gold-ink); border-color: var(--gold-line); background: var(--gold-wash); }

.f { display: flex; flex-direction: column; gap: 6px; margin-bottom: 14px; font-size: 13px; }
.f > span { font-weight: 600; }
.f > input, .f > select, .f > small, .f > span { flex: none; }
.f small, .p { color: var(--ink-faint); font-size: 12px; line-height: 1.6; }
.f.grow { flex: 1 1 auto; min-height: 0; margin-bottom: 10px; }
.picks { flex: 1 1 auto; min-height: 120px; overflow: auto; border: 1px solid var(--line); border-radius: 8px; margin-top: 4px; }
.pick { display: flex; align-items: center; gap: 10px; padding: 7px 10px; border-bottom: 1px solid var(--line); cursor: pointer; }
.pick:last-child { border-bottom: 0; }
.pick.dis { opacity: .55; }
.pick .note { font-size: 12px; color: var(--ink-faint); white-space: nowrap; }
.rules { display: flex; flex-wrap: wrap; gap: 10px 16px; font-size: 13px; color: var(--ink-2); }
.rules.col { flex-direction: column; }
.rules input { width: 72px; height: 28px; margin: 0 4px; }
.mins h4 { margin: 10px 0 4px; font-size: 13px; }
.mins ul { margin: 0; padding-left: 18px; line-height: 1.7; }
.srow { display: flex; gap: 8px; margin-bottom: 10px; }
.srow input { flex: 1; }
.hits { display: flex; flex-direction: column; gap: 8px; flex: 1 1 auto; min-height: 0; max-height: 360px; overflow: auto; }
.where.off { color: var(--gold-ink); }
.hit { font-size: 13px; line-height: 1.6; padding: 6px 8px; border-radius: 8px; background: var(--paper-2); }
input.full { width: 100%; margin-bottom: 4px; }

@media (max-width: 1100px) {
  .gv { grid-template-columns: 220px minmax(0, 1fr); }
  .gv-aside { display: none; }
}
@media (max-width: 720px) {
  .gv { grid-template-columns: 1fr; padding: 8px; }
  .gv-list { display: none; }
}
</style>
