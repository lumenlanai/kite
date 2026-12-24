<script setup lang="ts">
// 关联对话：列出本人的对话与会话，已关联的勾上；勾上的对话可以再选它在做哪几条要求，也可以不选。
// 带 cover 打开时，勾的是「在做这一条」。要求的名字由应用给，只当纯文本显示。保存只发动过的增与删。
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { appsApi, AppApiError } from '../api/apps'
import { getTaskRecord, TaskApiError } from '../api/tasks'
import type { CursorPage } from '../api/cursorPage'
import GroupModal from '../components/groups/GroupModal.vue'
import PagerFooter from '../components/PagerFooter.vue'
import { useCursorPager } from '../composables/useCursorPager'
import { toast, toastError } from '../composables/useToast'
import { t, tn, type MessageKey } from '../i18n'
import { agentWorkLabel, agentWorkStatus, useAgentWorkStore } from '../stores/agentWork'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { APP_ERROR_CODES } from '../wire/apps'
import type { Session } from '../wire/view'
import { sessionIdentityLabel } from '../util/format'
import { linkChange, ownSession, picksOf, type LinkOption, type LinkPicks } from './appLinks'

const props = defineProps<{ installId: string; linkKey: string; options: LinkOption[]; cover: string }>()
const emit = defineEmits<{ saved: []; close: [] }>()
const fleet = useFleetStore()
const work = useAgentWorkStore()
const auth = useAuthStore()

interface Row { kind: 'session' | 'action'; id: string; title: string; sub: string; gone?: boolean }
const PAGE = 30
const MAX_SESSIONS = 40
const MAX_ACTIONS = 5

const was = shallowRef<LinkPicks>({ sessions: {}, actions: [] })
const now = ref<LinkPicks>({ sessions: {}, actions: [] })
const state = ref<'loading' | 'failed' | 'ready'>('loading')
const busy = ref(false)
const find = ref('')
const findReq = ref('')
const deep = ref<Row | null>(null)
let closed = false

// ── 列表：已关联的在最前，其余按开始时间从新到旧；排好后只往后接，状态变化或取到更早的都不挪动已显示的行 ──
const machineName = (id: string) => { const m = fleet.machines.find((x) => x.id === id); return m?.displayName || m?.hostname || '' }
// 只有本人发起的对话能关联，没记下是谁发起的也不列。
const mine = (s: Session) => ownSession(s, auth.user?.id ?? '') && (!auth.user || !!s.startedBy)
/** 没有名字、也没有目录可说的对话，用通用的说法，不显示编号。 */
const nameOf = (s: Session) => (s.goal?.trim() || s.title?.trim() || s.workspace?.trim() ? agentWorkLabel(s) : t('restart.unnamed'))
const sessionRow = (s: Session): Row => ({ kind: 'session', id: s.id, title: nameOf(s), sub: [sessionIdentityLabel(s.agent, s.vendor), machineName(s.machineId)].filter(Boolean).join(' · ') })
function candidates(): Row[] {
  const list: { at: string; row: Row }[] = []
  for (const s of fleet.sessions) {
    if ((s.kind && s.kind !== 'agent') || s.purpose || !mine(s)) continue
    list.push({ at: s.startedAt, row: sessionRow(s) })
  }
  for (const g of work.groups) {
    // 只有一个对话的不另列：它本身就在上面的对话里。
    if (g.kind !== 'task' || !g.taskId || g.recordStatus === 'draft' || !(g.codename || g.total > 1)) continue
    if (g.main && !mine(g.main)) continue
    list.push({ at: g.latest, row: { kind: 'action', id: g.taskId, title: g.name || t('fleet.restart.unnamedAction'), sub: tn('apps.pick.count', g.total, { n: g.total }) } })
  }
  return list.sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : 0)).map((x) => x.row)
}
const rows: Row[] = []
const known = new Set<string>()
const keyOf = (r: Pick<Row, 'kind' | 'id'>) => `${r.kind}:${r.id}`
function append(more: Row[]) {
  for (const r of more) if (!known.has(keyOf(r))) { known.add(keyOf(r)); rows.push(r) }
}
/** 已关联的排在前面；看不到的旧关联也列出来，标「不可查看」，可以取消。 */
async function linkedRows(picks: LinkPicks): Promise<Row[]> {
  const ids = Object.keys(picks.sessions)
  await fleet.ensureSessions(ids)
  const all = new Map(candidates().map((r) => [keyOf(r), r] as const))
  const gone = (kind: Row['kind'], id: string): Row => ({ kind, id, title: t('apps.pick.gone'), sub: t('apps.pick.goneHint'), gone: true })
  const actions = await Promise.all(picks.actions.map(async (id) => {
    const have = all.get(`action:${id}`)
    if (have) return have
    try {
      const rec = await getTaskRecord(id)
      return { kind: 'action' as const, id, title: rec.codename || rec.title || t('fleet.restart.unnamedAction'), sub: '' }
    } catch (e) {
      if (e instanceof TaskApiError && e.status === 404) return gone('action', id)
      throw e
    }
  }))
  const sessions = ids.map((id) => {
    const s = fleet.sessions.find((x) => x.id === id)
    return s && mine(s) ? sessionRow(s) : gone('session', id)
  })
  return [...sessions, ...actions]
}
const hasOlder = () => fleet.hasMoreEnded || work.hasMoreEnded
/** 别处正在取更早的：等它取完，不重复取，也不空转。 */
const idle = () => new Promise<void>((resolve) => {
  const settled = () => fleet.endedPaging !== 'loading' && work.endedPaging !== 'loading'
  if (settled()) { resolve(); return }
  const stop = watch(settled, (ok) => { if (ok) { stop(); resolve() } })
})
async function loadOlder() {
  await idle()
  await Promise.all([fleet.loadMoreEnded(), work.loadMoreEnded()])
  if (fleet.endedPaging === 'error' || work.endedPaging === 'error') throw new Error('older page failed')
}
const has = (text: string, q: string) => text.toLowerCase().includes(q.trim().toLowerCase())
const pager = useCursorPager<Row>(async (after): Promise<CursorPage<Row>> => {
  const from = Number(after ?? 0)
  const hits = () => rows.filter((r) => has(`${r.title} ${r.sub}`, find.value))
  append(candidates())
  if (hits().length < from + PAGE && hasOlder()) {
    try {
      await loadOlder()
    } catch (e) {
      // 手头还有没显示的就先显示；都显示完了才说没取到。
      if (hits().length <= from) throw e
    }
    append(candidates())
  }
  const list = hits()
  const items = list.slice(from, from + PAGE)
  const to = from + items.length
  return { items, next: to < list.length || hasOlder() ? String(to) : undefined }
})
const shown = pager.items

function synced(): Promise<void> {
  if (fleet.synced) return Promise.resolve()
  return new Promise((resolve) => {
    const stop = watch(() => fleet.synced, (ok) => { if (ok) { stop(); resolve() } })
  })
}
async function load() {
  state.value = 'loading'
  try {
    // 增删都空：只读回这个键现在的内容。
    const [links] = await Promise.all([appsApi.putLinks(props.installId, { key: props.linkKey, add: {}, remove: {} }), synced().then(() => work.refreshRecords())])
    const picks = picksOf(links)
    const linked = await linkedRows(picks)
    if (closed) return
    was.value = picks
    now.value = picksOf(links)
    append(linked)
    state.value = 'ready'
    await pager.reset()
  } catch {
    if (!closed) state.value = 'failed'
  }
}
onMounted(() => void load())
let findTimer: ReturnType<typeof setTimeout> | undefined
watch(find, () => {
  clearTimeout(findTimer)
  findTimer = setTimeout(() => { if (state.value === 'ready') void pager.reset() }, 200)
})
onBeforeUnmount(() => { closed = true; clearTimeout(findTimer) })

// ── 勾选 ──
const coversOf = (id: string) => now.value.sessions[id] ?? []
function isOn(r: Row): boolean {
  if (r.kind === 'action') return now.value.actions.includes(r.id)
  return props.cover ? coversOf(r.id).includes(props.cover) : r.id in now.value.sessions
}
const flip = (list: string[], x: string) => (list.includes(x) ? list.filter((y) => y !== x) : [...list, x])
function toggle(r: Row) {
  if (r.kind === 'action') { now.value.actions = flip(now.value.actions, r.id); return }
  if (props.cover) now.value.sessions[r.id] = flip(coversOf(r.id), props.cover)
  else if (r.id in now.value.sessions) delete now.value.sessions[r.id]
  else now.value.sessions[r.id] = [...(was.value.sessions[r.id] ?? [])]
  // 本来没关联、又取消了这一条：当作没选过。
  if (props.cover && !coversOf(r.id).length && !(r.id in was.value.sessions)) delete now.value.sessions[r.id]
}
const onCount = (id: string) => props.options.filter((o) => coversOf(id).includes(o.code)).length
const reqs = computed(() => props.options.filter((o) => has(o.text, findReq.value)))
const live = computed(() => new Map(fleet.sessions.map((s) => [s.id, s])))
function tagOf(r: Row): string {
  if (r.kind === 'action') return t('apps.pick.action')
  const s = live.value.get(r.id)
  return s && !r.gone ? t(`agentWork.status.${agentWorkStatus(s)}` as MessageKey) : ''
}
function openCovers(r: Row) { findReq.value = ''; deep.value = r }

function failText(e: unknown): string {
  const code = e instanceof AppApiError ? e.code : ''
  if (code === APP_ERROR_CODES.dataTooLarge) return t('apps.pick.full')
  if (code === 'not_found') return t('apps.pick.notMine')
  if (code === APP_ERROR_CODES.permissionRequired) return t('apps.pick.denied')
  return t('apps.pick.saveFailed')
}
async function save() {
  if (busy.value || state.value !== 'ready') return
  const change = linkChange(was.value, now.value)
  if (!change) { emit('close'); return }
  if (Object.keys(now.value.sessions).length > MAX_SESSIONS) { toastError(t('apps.pick.tooMany')); return }
  if (now.value.actions.length > MAX_ACTIONS) { toastError(t('apps.pick.full')); return }
  busy.value = true
  try {
    await appsApi.putLinks(props.installId, { key: props.linkKey, ...change })
    toast(t('apps.pick.saved'))
    emit('saved')
  } catch (e) {
    toastError(failText(e))
  } finally {
    busy.value = false
  }
}
function close() {
  if (busy.value) return
  if (deep.value) deep.value = null
  else emit('close')
}
</script>

<template>
  <GroupModal open wide tall :title="deep ? t('apps.pick.which', { name: deep.title }) : t('apps.pick.title')" @close="close">
    <label class="al-find">
      <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
      <input v-if="deep" key="req" v-model="findReq" type="text" :placeholder="t('apps.pick.findReq')" :aria-label="t('apps.pick.findReq')" />
      <input v-else key="all" v-model="find" type="text" :placeholder="t('apps.pick.find')" :aria-label="t('apps.pick.find')" data-testid="app-link-find" />
    </label>
    <div v-show="!deep" :ref="pager.setScroller" class="al-list" data-testid="app-link-list" @scroll.passive="pager.onScroll">
      <div v-if="state === 'failed'" class="al-none">
        <p>{{ t('apps.pick.failed') }}</p>
        <button type="button" class="wb-btn" data-testid="app-link-retry" @click="load">{{ t('pager.retry') }}</button>
      </div>
      <p v-else-if="state === 'loading'" class="al-none">{{ t('common.loading') }}</p>
      <template v-else>
        <div v-for="r in shown" :key="keyOf(r)" class="al-row" :data-testid="`app-link-row-${r.id}`">
          <label class="al-pick">
            <input type="checkbox" :checked="isOn(r)" :disabled="busy || (!!cover && r.kind === 'action')" @change="toggle(r)" />
            <span class="al-text"><b :title="r.title">{{ r.title }}</b><small>{{ r.sub }}</small></span>
          </label>
          <button
            v-if="r.kind === 'session' && !cover && options.length" type="button" class="al-covers" :disabled="busy || !isOn(r) || r.gone"
            :data-testid="`app-link-covers-${r.id}`" @click="openCovers(r)"
          >{{ onCount(r.id) ? t('apps.pick.on', { n: onCount(r.id) }) : t('apps.pick.covers') }}</button>
          <span class="al-tag">{{ tagOf(r) }}</span>
        </div>
        <p v-if="!shown.length && pager.done.value" class="al-none">{{ t('apps.pick.none') }}</p>
        <PagerFooter :loading="pager.loading.value" :failed="pager.failed.value" :done="pager.done.value" :count="shown.length" @retry="pager.retry" />
      </template>
    </div>
    <div v-if="deep" class="al-list" data-testid="app-link-reqs">
      <label v-for="o in reqs" :key="o.code" class="al-row al-pick">
        <input type="checkbox" :checked="coversOf(deep.id).includes(o.code)" @change="now.sessions[deep.id] = flip(coversOf(deep.id), o.code)" />
        <span class="al-req">{{ o.text }}</span>
      </label>
      <p v-if="!reqs.length" class="al-none">{{ t('apps.pick.none') }}</p>
    </div>
    <template #actions>
      <button v-if="deep" type="button" class="wb-btn primary" data-testid="app-link-back" @click="deep = null">{{ t('apps.pick.back') }}</button>
      <template v-else>
        <button type="button" class="wb-btn" :disabled="busy" @click="close">{{ t('common.cancel') }}</button>
        <button type="button" class="wb-btn primary" :disabled="busy || state !== 'ready'" data-testid="app-link-save" @click="save">{{ t('common.save') }}</button>
      </template>
    </template>
  </GroupModal>
</template>

<style scoped>
.al-find { flex: none; display: flex; align-items: center; gap: 8px; margin-bottom: 8px; padding: 7px 10px; border: 1px solid var(--line); border-radius: 8px; color: var(--ink-faint); }
.al-find:focus-within { border-color: var(--azure); }
.al-find input { flex: 1; min-width: 0; padding: 0; border: 0; outline: 0; background: transparent; color: var(--ink); font: inherit; font-size: 13px; }
.al-list { flex: 1 1 0; min-height: 0; margin-right: -12px; padding-right: 12px; overflow-y: auto; scrollbar-width: thin; scrollbar-color: transparent transparent; scrollbar-gutter: stable; }
.al-list:hover, .al-list:focus-within { scrollbar-color: var(--line) transparent; }
.al-row { display: flex; align-items: center; gap: 10px; min-height: 52px; border-bottom: 1px solid var(--line-2); }
.al-pick { flex: 1 1 auto; display: flex; align-items: center; gap: 10px; min-width: 0; cursor: pointer; }
.al-pick input { flex: none; width: 16px; height: 16px; margin: 0 0 0 2px; accent-color: var(--azure); }
.al-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.al-text b, .al-text small { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.al-text b { color: var(--ink); font-size: 13.5px; font-weight: 500; }
.al-text small { min-height: 16px; color: var(--ink-faint); font-size: 12px; }
.al-req { padding: 8px 0; color: var(--ink); font-size: 13.5px; line-height: 1.5; overflow-wrap: anywhere; }
.al-covers { flex: none; width: 150px; padding: 4px 0; text-align: right; border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.al-covers:disabled { color: var(--ink-faint); cursor: default; }
.al-tag { flex: none; width: 92px; overflow: hidden; color: var(--ink-2); font-size: 12px; text-align: right; text-overflow: ellipsis; white-space: nowrap; }
.al-none { margin: 0; padding: 48px 0; color: var(--ink-faint); font-size: 13px; text-align: center; }
.al-none p { margin: 0 0 12px; }
@media (max-width: 680px) {
  .al-row:not(.al-pick) { flex-wrap: wrap; gap: 0 10px; padding: 6px 0; }
  .al-row > .al-pick { flex-basis: 60%; }
  .al-covers { order: 3; margin-left: 28px; text-align: left; }
}
</style>
