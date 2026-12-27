<script setup lang="ts">
// 调试：与其它模块同一套左右布局。左栏 = 等你看 / 已打开 / 已结束；
// 主区 = 选中那一条，三种状态是同一张页面卡（卡头小标签区分），不再各画各的。
// 三组数据都来自云鸢：等你看的申请、仍有效的调试页、已经结束的请求。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useViewport } from '../composables/useViewport'
import { handsOffToApp } from '../util/mobileHandoff'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { useNarrowDetail } from '../composables/useNarrowDetail'
import {
  closeDebugTunnel, isDebugConnectionError, listDebugTunnels, reenterDebugTunnel, renewDebugTunnel,
  type DebugAsk, type DebugTunnel, type EndedDebugAsk,
} from '../api/debugTunnels'
import { listEndedViews } from '../api/decisions'
import { useDecisionsStore } from '../stores/decisions'
import ViewAskCard from '../components/agentloop/ViewAskCard.vue'
import DebugPageCard from '../components/agentloop/DebugPageCard.vue'
import BackToList from '../components/common/BackToList.vue'
import { locale, t } from '../i18n'
import { humanAgo } from '../util/format'
import { toastError, toastSuccess } from '../composables/useToast'

type Phase = 'pending' | 'open' | 'ended'
interface Item {
  key: string
  phase: Phase
  title: string
  note?: string
  reviewFocus?: DebugAsk['reviewFocus']
  machine: string
  agent?: string
  port: number
  path?: string
  at?: string
  expiresAt?: string
  outcome?: EndedDebugAsk['outcome']
  ask?: DebugAsk
  tunnel?: DebugTunnel
}

// 等你看的页面与「等你决定」牌堆同一个 store、同一张卡（不另写一套）。
const decisions = useDecisionsStore()
const pending = computed(() => decisions.views)
// 卡上点了打开 / 不用看了：已打开、已结束两组跟着回源。
const stopActions = decisions.$onAction(({ name, after, args }) => {
  if (name === 'openView' || name === 'skipView') after((ok) => { if (ok) void load(true) })
  if (name === 'applyUpdate' && args[0]?.kind === 'view') after(() => void load(true))
})
const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
// 手机上单独打开这一页时上下排：选中的页面在前，列表在后。
const { narrow } = useViewport()
const phone = computed(() => narrow.value && handsOffToApp())
const tunnels = ref<DebugTunnel[]>([])
const ended = ref<EndedDebugAsk[]>([])
const enabled = ref(true)
const loading = ref(true)
const err = ref('')
const busy = ref<Record<string, boolean>>({})
const copied = ref('')
const connecting = ref<Record<string, boolean>>({})
const showEarlier = ref(false)
const slowLoading = ref(false)
const now = ref(Date.now())
const selKey = ref('')
let timer: ReturnType<typeof setInterval> | null = null
const slowTimer = setTimeout(() => { slowLoading.value = loading.value }, 1000)
let loadPromise: Promise<void> | null = null
let loadRevision = 0
let reloadRequested = false

async function load(reconcile = false) {
  if (reconcile) loadRevision++
  if (loadPromise) {
    if (reconcile) reloadRequested = true
    return loadPromise
  }
  loadPromise = (async () => {
    do {
      reloadRequested = false
      await loadData(loadRevision)
    } while (reloadRequested)
  })().finally(() => { loadPromise = null })
  return loadPromise
}
async function loadData(revision: number) {
  const selectedBefore = sel.value
  try {
    const [list, endedList] = await Promise.all([
      listDebugTunnels(),
      // 已结束只是回看用的，读不到不该让另外两组也看不了。
      listEndedViews().catch(() => [] as EndedDebugAsk[]),
      decisions.load(),
    ])
    // A broadcast received during this request makes its snapshot stale.
    if (revision !== loadRevision) return
    tunnels.value = list.tunnels
    enabled.value = list.enabled
    ended.value = endedList
    if (selectedBefore?.tunnel && (selKey.value === selectedBefore.key || !selKey.value) && !list.tunnels.some(x => x.id === selectedBefore.tunnel!.id)) {
      const closed = endedList.find(x => x.machineId === selectedBefore.tunnel!.machineId && x.port === selectedBefore.port)
      if (closed) selKey.value = `ended:${closed.id}`
    }
    err.value = ''
  } catch (e) {
    // Existing content survives a failed refresh; a later poll recovers quietly.
    if (revision === loadRevision && loading.value && !tunnels.value.length) err.value = t('dbg.loadFailed')
  } finally {
    if (revision === loadRevision) loading.value = false
  }
}

const askTitle = (a: DebugAsk) => a.title || a.note || t('debug.port', { port: a.port })
const items = computed<Item[]>(() => {
  const waiting = pending.value.map<Item>((a) => ({
    key: `ask:${a.id}`, phase: 'pending', title: askTitle(a), note: a.note, machine: a.machineLabel, agent: a.agent,
    port: a.port, path: a.path, at: a.createdAt, ask: a,
  }))
  const opened = [...tunnels.value]
    .filter(x => Date.parse(x.expiresAt) > now.value)
    .sort((a, b) => (a.createdAt < b.createdAt ? 1 : -1))
    .map<Item>((x) => ({
      key: `tunnel:${x.id}`, phase: 'open', title: x.title || x.label || t('debug.port', { port: x.port }),
      machine: x.machineLabel || x.machineId, agent: x.agent, port: x.port, path: x.path, at: x.createdAt, expiresAt: x.expiresAt, reviewFocus: x.reviewFocus ?? undefined, tunnel: x,
    }))
  const live = new Set(opened.map(x => `${x.tunnel!.machineId}:${x.port}`))
  const done = ended.value.filter(a => !live.has(`${a.machineId}:${a.port}`)).map<Item>((a) => ({
    key: `ended:${a.id}`, phase: 'ended', title: askTitle(a), note: a.note, reviewFocus: a.reviewFocus, machine: a.machineLabel, agent: a.agent,
    port: a.port, path: a.path, at: a.handledAt, outcome: a.outcome,
  }))
  return [...waiting, ...opened, ...done]
})
const groups = computed(() => [
  { key: 'pending' as const, label: t('dbg.group.pending'), items: items.value.filter((i) => i.phase === 'pending') },
  { key: 'open' as const, label: t('dbg.group.open'), items: items.value.filter((i) => i.phase === 'open') },
  { key: 'ended' as const, label: t('dbg.group.ended'), items: items.value.filter((i) => i.phase === 'ended') },
].map(g => ({ ...g, total: g.items.length, items: g.key === 'ended' && !showEarlier.value ? g.items.slice(0, 5) : g.items })))
// /debug?ask=<id> 选中对应卡片，已处理的请求落在已结束列表。
const askQuery = useRoute()?.query?.ask
const wantAsk = typeof askQuery === 'string' ? askQuery : ''
if (wantAsk) selKey.value = `ask:${wantAsk}`
const { detail, showDetail, backToList } = useNarrowDetail(shellEl, !!wantAsk)
function pick(key: string) {
  selKey.value = key
  showDetail()
  if (phone.value) window.scrollTo({ top: 0 })
}
watch(items, (list) => {
  if (wantAsk && selKey.value === `ask:${wantAsk}` && !list.some((i) => i.key === selKey.value) && list.some((i) => i.key === `ended:${wantAsk}`)) selKey.value = `ended:${wantAsk}`
})
// 选中的那一条消失（被别处处理 / 到期）时落到第一条，不让主区空着。
const sel = computed<Item | undefined>(() => items.value.find((i) => i.key === selKey.value) ?? items.value[0])
const waitingN = computed(() => pending.value.length)

// 剩余时长：「1 小时 47 分」「35 分钟」。
function leftText(iso?: string): string {
  if (!iso) return ''
  const ms = Date.parse(iso) - now.value
  if (Number.isNaN(ms)) return ''
  if (ms <= 0) return t('debug.expired')
  const mins = Math.max(Math.floor(ms / 60000), 1)
  const h = Math.floor(mins / 60)
  const m = mins % 60
  if (h === 0) return t('dbg.dur.m', { m })
  return m === 0 ? t('dbg.dur.h', { h }) : t('dbg.dur.hm', { h, m })
}
function itemMeta(i: Item): string {
  if (i.phase === 'open') return `${i.machine} · ${t('dbg.leftShort', { duration: leftText(i.expiresAt) })}`
  return i.at ? `${i.machine} · ${humanAgo(i.at)}` : i.machine
}
const dot = (i: Item) => (i.phase === 'pending' ? 'look' : i.phase === 'open' ? 'running' : 'off')
async function guard(id: string, fn: () => Promise<void>) {
  if (busy.value[id]) return
  busy.value = { ...busy.value, [id]: true }
  try {
    await fn()
  } catch (e) {
    const msg = e instanceof TypeError ? t('dbg.loadFailed') : (e as Error).message
    // 服务端说它不在了：列表也别再挂着。
    if (msg === t('debug.err.notFound')) {
      tunnels.value = tunnels.value.filter((it) => it.id !== id)
      await load(true)
    } else toastError(msg)
  } finally {
    const next = { ...busy.value }
    delete next[id]
    busy.value = next
  }
}
// 点击这一刻同步开一个空窗，等领到票再导过去；请求之后才 window.open 会被浏览器当成弹窗拦掉。
function openTunnel(x: DebugTunnel) {
  if (busy.value[x.id]) return
  const win = window.open('', '_blank')
  return guard(x.id, async () => {
    connecting.value = { ...connecting.value, [x.id]: true }
    try {
      const fresh = await reenterDebugTunnel(x.id)
      connecting.value = { ...connecting.value, [x.id]: false }
      if (fresh.enterUrl && win && !win.closed) {
        win.opener = null
        win.location.href = fresh.enterUrl
      } else if (fresh.enterUrl) {
        window.open(fresh.enterUrl, '_blank', 'noopener')
      } else {
        win?.close()
      }
    } catch (e) {
      win?.close()
      if (isDebugConnectionError(e)) return
      connecting.value = { ...connecting.value, [x.id]: false }
      throw e
    }
  })
}
const renew = (x: DebugTunnel) => guard(x.id, async () => {
  const fresh = await renewDebugTunnel(x.id)
  tunnels.value = tunnels.value.map((it) => (it.id === x.id ? { ...it, expiresAt: fresh.expiresAt } : it))
  toastSuccess(t('debug.renewed', { time: new Date(fresh.expiresAt).toLocaleTimeString(locale.value === 'zh' ? 'zh-CN' : 'en-GB', { hour: '2-digit', minute: '2-digit', hour12: false }) }))
})
const closeTunnel = (x: DebugTunnel) => guard(x.id, async () => {
  await closeDebugTunnel(x.id)
  tunnels.value = tunnels.value.filter((it) => it.id !== x.id)
  toastSuccess(t('debug.closed'))
  await load(true)
})
async function copyLink(x: DebugTunnel) {
  try {
    await navigator.clipboard.writeText(x.openUrl || x.url)
    copied.value = x.id
    setTimeout(() => { if (copied.value === x.id) copied.value = '' }, 1500)
  } catch {
    toastError(t('common.copyFailed'))
  }
}
onMounted(() => {
  void load()
  // 半分钟一拍：剩余时间往前走，列表也回源一次（agent 对同一页面再请求时会更新到已开着的那一条上）。
  timer = setInterval(() => {
    now.value = Date.now()
    if (!document.hidden) void load()
  }, 30000)
})
onBeforeUnmount(() => { loadRevision++; reloadRequested = false; if (timer) clearInterval(timer); clearTimeout(slowTimer); stopActions() })
</script>

<template>
  <div ref="shellEl" class="wb-shell" :class="phone ? 'wb-phone' : ['wb-drill', { 'in-detail': detail || !items.length }]" data-testid="debug-hub">
    <aside class="wb-list">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ t('topbar.tab.debug') }}</b><span>{{ t('dbg.rail.sub') }}</span></div>
        <template v-for="g in groups" :key="g.key">
          <p class="wb-group">{{ g.label }}<span class="cnt">{{ g.total }}</span></p>
          <button
            v-for="i in g.items" :key="i.key" type="button" class="wb-item" :class="{ on: sel?.key === i.key, off: i.phase === 'ended' }"
            :data-testid="`dbg-item-${i.phase}`" @click="pick(i.key)"
          >
            <span class="wb-item-name"><span class="wb-dot" :data-state="dot(i)"></span><b>{{ i.title }}</b></span>
            <span class="wb-item-meta"><span>{{ itemMeta(i) }}</span></span>
          </button>
          <p v-if="g.key === 'pending' && decisions.viewsUnsupported" class="db-none" data-testid="views-unsupported">{{ t('inbox.views.unsupported') }}</p>
          <p v-else-if="!g.items.length" class="db-none">{{ t('dbg.none') }}</p>
          <button v-if="g.key === 'ended' && g.total > 5" type="button" class="db-more" data-testid="dbg-earlier" :aria-expanded="showEarlier" @click="showEarlier = !showEarlier">{{ showEarlier ? t('dbg.showLess') : t('dbg.showMore', { n: g.total - 5 }) }}</button>
        </template>
      </div>
    </aside>

    <section class="wb-main">
      <header class="wb-main-head">
        <BackToList v-if="items.length" @click="backToList" />
        <h2 data-testid="dbg-title">{{ sel ? sel.title : t('topbar.tab.debug') }}</h2>
        <span v-if="!sel && waitingN" class="wb-tag az">{{ waitingN }}</span>
      </header>
      <p v-if="err" class="db-err" role="alert" data-testid="debug-error">{{ err }} <button class="db-more" @click="load()">{{ t('dbg.retry') }}</button></p>
      <p v-else-if="!enabled && sel" class="db-err" data-testid="debug-unconfigured">{{ t('debug.err.unconfigured') }}</p>
      <div v-if="sel" :key="sel.key" class="wb-main-body db-body">
        <!-- 三种状态是同一张卡：等你看 / 已打开 / 已结束只差卡头的小标签和底部。 -->
        <div class="db-card">
          <ViewAskCard v-if="sel.phase === 'pending' && sel.ask" :ask="sel.ask" :tag="t('dbg.state.pending')" />
          <DebugPageCard
            v-else
            :phase="sel.phase === 'open' ? 'open' : 'ended'"
            :title="sel.title"
            :note="sel.note"
            :focus="sel.reviewFocus"
            :machine="sel.machine"
            :agent="sel.agent"
            :port="sel.port"
            :path="sel.path"
            :at="sel.at"
            :left="leftText(sel.expiresAt)"
            :outcome="sel.outcome"
            :busy="!!(sel.tunnel && busy[sel.tunnel.id])"
            :connecting="!!(sel.tunnel && connecting[sel.tunnel.id])"
            :copied="!!(sel.tunnel && copied === sel.tunnel.id)"
            @open="sel.tunnel && openTunnel(sel.tunnel)"
            @copy="sel.tunnel && copyLink(sel.tunnel)"
            @renew="sel.tunnel && renew(sel.tunnel)"
            @close="sel.tunnel && closeTunnel(sel.tunnel)"
          />
        </div>
      </div>
      <div v-else-if="loading" class="wb-main-body db-loading" data-testid="dbg-loading" aria-busy="true">
        <div class="db-skeleton"></div><div class="db-skeleton short"></div>
        <p v-if="slowLoading" role="status">{{ t('dbg.loadingSlow') }}</p>
      </div>
      <div v-else class="wb-main-body db-empty" data-testid="dbg-empty">
        <img src="/favicon.svg" alt="" class="db-kite" />
        <!-- 没开通时只说这一件事：电脑没有问题，不再引去看电脑。 -->
        <p v-if="!enabled && !err" class="db-off" data-testid="debug-unconfigured">{{ t('debug.err.unconfigured') }}</p>
        <template v-else>
          <p>{{ t('dbg.empty') }}</p>
          <RouterLink to="/devices" class="wb-btn">{{ t('dbg.emptyAction') }}</RouterLink>
        </template>
      </div>
    </section>
  </div>
</template>

<style scoped>
/* 详情卡随内容区放宽（上限 880px），预览框固定 16:9；卡高跟着预览走，不再定死 480px 靠左留白。
   矮窗口里卡宽再按可用高度收一收（预览比例不变），免得主区出现滚动条；最窄不小于 520px。 */
.db-card { width: min(880px, 100%, max(520px, calc((100dvh - 373px) * 16 / 9 + 38px))); margin-inline: auto; }
.db-card :deep(.vc) { height: auto; }
.db-card :deep(.vc-frame) { flex: none; aspect-ratio: 16 / 9; min-height: 0; }
.db-none { margin: 0 0 4px 30px; font-size: 12px; color: var(--ink-faint); line-break: strict; text-wrap: pretty; }
.db-more { margin: 7px 0 12px 24px; padding: 4px 6px; border: 0; border-radius: 6px; background: none; font: inherit; font-size: 12px; color: var(--ink-2); cursor: pointer; transition: background .2s; }
.db-more:hover { background: var(--paper-3); }
.db-more:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.db-loading { padding: 28px; color: var(--ink-faint); }
.db-skeleton { height: 220px; border-radius: 12px; background: var(--paper-3); animation: db-pulse 1.4s ease-in-out infinite; }
.db-skeleton.short { height: 24px; width: 55%; margin-top: 16px; }
@keyframes db-pulse { 50% { opacity: .45; } }
.db-card { animation: wb-rise .2s ease-out; }
.db-err { margin: 12px 16px 0; padding: 10px 12px; border-radius: 8px; background: var(--verm-wash); color: var(--verm-ink); font-size: 13px; }
.db-body { display: flex; flex-direction: column; gap: 14px; }
.wb-dot[data-state="look"] { background: var(--azure); }
.wb-dot[data-state="look"]::after { content: ""; position: absolute; inset: -3px; border: 1px solid var(--azure); border-radius: 50%; animation: wb-ring 2.6s ease-out infinite; }
@media (prefers-reduced-motion: reduce) { .wb-dot[data-state="look"]::after { animation: none; } }
.db-kite { width: 44px; height: 44px; opacity: .85; animation: db-float 4s ease-in-out infinite; }
@keyframes db-float { 0%, 100% { transform: translateY(0) rotate(-8deg); } 50% { transform: translateY(-6px) rotate(4deg); } }
.db-empty { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-faint); font-size: 13px; }
.db-off { max-width: 26em; margin: 0; color: var(--ink-2); line-height: 1.7; text-align: center; line-break: strict; text-wrap: pretty; }
@media (max-width: 680px) { .db-card :deep(.vc-actions) { flex-wrap: wrap; justify-content: flex-end; } .db-card :deep(.vc-left) { flex: 1 1 auto; } }
@media (prefers-reduced-motion: reduce) { .db-kite { animation: none; } }
@media (prefers-reduced-motion: reduce) { .db-card, .db-skeleton { animation: none; } .db-more { transition: none; } }
</style>
