<script setup lang="ts">
// /apps/{名字}/{子路径}?{参数}：应用页。顶栏是云鸢自己的，下面整块是应用的界面（不透明源的沙箱框架）。
// 凭一次性地址取界面，握手后换成专属端口通道（见 apps/appBridge.ts）；应用要做需要你同意的事时，确认卡由宿主画在应用区上方；
// 应用离开云鸢、没有响应、停用、取不到时，应用区换成一句说明与一个按钮（替换内容本身，不插进文档流）。
import { computed, nextTick, onBeforeUnmount, provide, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { locale, t, type MessageKey } from '../i18n'
import { toast } from '../composables/useToast'
import { isHostReservedQuery } from '../router/hostQuery'
import { appsApi, appViewSrc, AppApiError } from '../api/apps'
import { useAppsStore } from '../stores/apps'
import { useDecisionsStore } from '../stores/decisions'
import { useTerminalDockStore } from '../stores/terminalDock'
import { useThemeStore } from '../stores/theme'
import { appsLink, pluginsLink } from '../components/plugins/pluginsLink'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import AppConfirmLayer from '../apps/AppConfirmLayer.vue'
import AppHostDialogs from '../apps/AppHostDialogs.vue'
import AppFileView from '../components/preview/AppFileView.vue'
import AppNotReady from '../apps/AppNotReady.vue'
import PhoneOpsConnect from '../apps/PhoneOpsConnect.vue'
import { consoleOpensHere, isMobileKept } from '../util/mobileHandoff'
import AppPermissionDialog from '../components/plugins/AppPermissionDialog.vue'
import { neverAsked } from '../components/plugins/appPermissions'
import { createAppBridge, type AppBridge, type BridgeStatus, type ConfirmOutcome } from '../apps/appBridge'
import { limitFrames } from '../apps/frameLimit'
import { hostStyleVariables, readDocumentThemeVar } from '../apps/hostStyles'
import { useHostOpen } from '../apps/hostOpen'
import { appChanges } from '../apps/appEvents'
import { pageNeedsUpdate, tellsUnpricedStart, visibleAppPages } from '../apps/appPages'
import { appRuns, onAppEvent, onFlowRun } from '../apps/flowRuns'
import { APP_ERROR_CODES, type OpsNeedsConfirmation } from '../wire/apps'
import { APP_TELLS, lt } from '../util/opsFormat'
import { approvalAsk } from '../util/approvalCard'
import { pluginsApi } from '../api/plugins'
import { useWebCapsStore } from '../stores/webCaps'

type Block = 'notReady' | 'ask' | 'disabled' | 'missing' | 'broken' | 'offline' | 'oldMachine' | 'packageMissing' | 'noResponse' | 'left' | 'unlimited' | 'outdated' | 'catalogDown' | 'appsOff'

const route = useRoute()
const router = useRouter()
const apps = useAppsStore()
const theme = useThemeStore()
const decisions = useDecisionsStore()
const dock = useTerminalDockStore()
const caps = useWebCapsStore()

const name = computed(() => String(route.params.name ?? ''))
const rest = computed(() => {
  const r = route.params.rest
  return (Array.isArray(r) ? r.join('/') : String(r ?? '')).replace(/^\/+/, '')
})
const app = computed(() => apps.byName(name.value))
// 手机上带着「去连接」卡过来：办的是云鸢自己的连接弹框，不装应用界面。进页面时定一次（参数随后抹掉）。
const phoneConnect = name.value === 'ops' && !consoleOpensHere() && isMobileKept(route)
const block = ref<Block | null>(null)
const opened = ref(false)
/** 第一次打开时问权限的弹框开着。 */
const asking = ref(false)
const src = ref('')
const frameKey = ref(0)
const localFile = ref<{ view: string; name: string; bytes: Uint8Array; maxBytes: number; mimeType?: string } | null>(null)
const localFileError = ref('')
const localFilePermanent = ref(false)
const localRetry = ref(0)
const frameEl = ref<HTMLIFrameElement | null>(null)
const stageEl = ref<HTMLElement | null>(null)
const ready = ref(false)
const openedVersion = ref('')
/** 正开着的这份界面是哪一版；应用升级后旧界面还开着时不跟着变。 */
let frameVersion = ''
let bridge: AppBridge | null = null
const runs = appRuns()
const changes = appChanges()
let retriedTicket = false
let openSeq = 0

// ── 确认卡（状态先声明：打开流程里会清掉它）──
// answered：用户已答（同意 / 不同意），卡先收起、等请求结果；请求没成功，决定会回到「等你决定」，卡随之重新出现。
interface Card { decision: OpsNeedsConfirmation; resolve: (o: ConfirmOutcome) => void; answered: boolean }
const card = shallowRef<Card | null>(null)
let cardSeen = false
let cardPoll: ReturnType<typeof setInterval> | undefined
let answeredPoll: ReturnType<typeof setInterval> | undefined
const stopCardPolls = () => { clearInterval(cardPoll); clearInterval(answeredPoll) }

const machine = computed(() => app.value?.needsMachine ?? '')
const third = computed(() => app.value?.source === 'third_party')

function here() {
  const q: Record<string, string> = {}
  for (const [k, v] of Object.entries(route.query)) if (typeof v === 'string') q[k] = v
  return { path: route.path, query: q }
}
const hostOpen = useHostOpen({
  push: (to) => void router.push(to),
  here,
  app: () => app.value && { installId: app.value.installId, name: app.value.plugin.name, title: app.value.title, canOpen: app.value.plugin.app?.canOpen ?? [] },
})

function localFailureText(code: string): string {
  if (code === 'host_outdated') return t('preview.err.hostOutdated')
  if (code === 'timeout') return t('preview.err.timeout')
  if (code === 'ooxml_encrypted' || code === 'encrypted' || code === 'encrypted_file') return t('preview.err.encrypted')
  if (code === 'ooxml_unsafe_archive' || code === 'ooxml_external_link_or_macro' || code === 'unsafe_archive' || code === 'external_link_or_macro') return t('preview.err.unsafeArchive')
  return t('preview.state.failed')
}
function onLocalFailed(code: string) {
  localFileError.value = localFailureText(code)
  localFilePermanent.value = ['ooxml_encrypted', 'encrypted', 'encrypted_file', 'ooxml_unsafe_archive', 'ooxml_external_link_or_macro', 'unsafe_archive', 'external_link_or_macro', 'corrupt_file'].includes(code)
}
function retryLocal() {
  localFileError.value = ''
  localFilePermanent.value = false
  localRetry.value++
}
function closeLocal() {
  localFile.value = null
  localFileError.value = ''
  localFilePermanent.value = false
}

function teardown() {
  bridge?.dispose()
  bridge = null
  ready.value = false
  src.value = ''
  localFile.value = null
  localFileError.value = ''
  localFilePermanent.value = false
  card.value = null
  stopCardPolls()
  runs.clear()
  changes.clear()
}

/** 装着的这一版还没有地址里这一页。 */
const outdated = computed(() => !!app.value && pageNeedsUpdate(app.value.name, `/${rest.value}`, app.value.plugin.version ?? ''))
/** 应用目录读不读得到；没有设置目录不算读不到。refresh：先重新读一次目录。 */
const catalogReadable = (refresh = false) => pluginsApi.catalog({ kind: 'app', q: name.value, ...(refresh ? { refresh } : {}) }).then(() => true, () => false)

async function open() {
  const mine = ++openSeq
  teardown()
  block.value = null
  opened.value = false
  await apps.load()
  if (mine !== openSeq) return
  const a = app.value
  if (!a) {
    if (caps.answered && !caps.ops) { block.value = 'appsOff'; return }
    const found = await catalogReadable()
    if (mine === openSeq && !app.value) block.value = found ? 'missing' : 'catalogDown'
    return
  }
  if (a.state === 'disabled' || a.state === 'revoked') { block.value = 'disabled'; return }
  if (outdated.value) { block.value = 'outdated'; return }
  if (a.plugin.appState === 'blocked') { block.value = 'notReady'; return }
  // 权限一项都没选过：先由云鸢来问，选完才加载应用的内容
  if (neverAsked(a.plugin)) { block.value = 'ask'; asking.value = true; return }
  const entry = a.plugin.app?.entry
  // 框架能打开的地址还没限制住，就不打开应用
  const limited = await limitFrames()
  if (mine !== openSeq) return
  if (!limited) { block.value = 'unlimited'; return }
  try {
    const ticket = await appsApi.openView(a.installId, entry ?? '')
    if (mine !== openSeq) return
    openedVersion.value = frameVersion = ticket.version
    src.value = appViewSrc(ticket)
    frameKey.value++
    opened.value = true
  } catch (e) {
    if (mine !== openSeq) return
    const code = e instanceof AppApiError ? e.code : ''
    block.value = code === APP_ERROR_CODES.disabled ? 'disabled'
      : code === APP_ERROR_CODES.notFound ? 'missing'
      : code === APP_ERROR_CODES.machineOffline ? 'offline'
      : code === APP_ERROR_CODES.machineUpdateRequired ? 'oldMachine'
      : code === APP_ERROR_CODES.packageMissing ? 'packageMissing'
      : 'broken'
  }
}
watch(name, () => { retriedTicket = false; hostOpen.close(); if (!phoneConnect) void open() }, { immediate: true })
// 要用到的插件还没准备好：隔几秒看一次（页面在前台时），准备好了自己打开应用。
const look = () => { if (!document.hidden) void apps.load(true) }
let lookTimer: ReturnType<typeof setInterval> | undefined
watch(() => block.value === 'notReady', (on) => {
  clearInterval(lookTimer)
  if (on) { look(); lookTimer = setInterval(look, 4000) }
})
watch(() => block.value === 'notReady' && app.value?.plugin.appState !== 'blocked', (ok) => { if (ok) reopen() })
// 没装的装上了：打开应用。地址走到旧版没有的那一页先请用户更新，更新好或走开了再打开。
watch(() => (block.value === 'missing' || block.value === 'catalogDown') && !!app.value, (ok) => { if (ok) reopen() })
// 站点有没有开应用问到得晚：问到了再改说法。
watch(() => (block.value === 'missing' || block.value === 'catalogDown') && caps.answered && !caps.ops, (off) => { if (off) block.value = 'appsOff' })
watch(outdated, (on) => {
  if (on && opened.value) { openSeq++; teardown(); opened.value = false; block.value = 'outdated' }
  else if (!on && block.value === 'outdated') reopen()
})
// 在弹框里选好了，或在别处（插件详情、「等你决定」）选过了：打开应用。
watch(() => block.value === 'ask' && !!app.value && !neverAsked(app.value.plugin), (ok) => { if (ok) reopen() })
onBeforeUnmount(() => clearInterval(lookTimer))

// ── 通道 ──
const ERR_KEYS: Record<string, MessageKey> = {
  invalid_params: 'apps.err.invalid_params',
  method_not_found: 'apps.err.method_not_found',
  ops_call_rejected: 'apps.err.ops_call_rejected',
  decision_deferred: 'apps.err.decision_deferred',
  app_tool_undeclared: 'apps.err.app_tool_undeclared',
  app_not_allowed: 'apps.err.app_not_allowed',
  app_permission_required: 'apps.err.app_permission_required',
  ops_not_allowed: 'apps.err.ops_not_allowed',
  app_unavailable: 'apps.err.app_unavailable',
  app_not_found: 'apps.err.app_unavailable',
  app_disabled: 'apps.err.app_unavailable',
  app_busy: 'apps.err.app_busy',
  ops_call_expired: 'apps.err.ops_call_expired',
  app_call_in_progress: 'apps.err.app_call_in_progress',
  app_call_unknown: 'apps.err.app_call_unknown',
  app_rate_limited: 'apps.err.app_rate_limited',
  app_state_too_large: 'apps.err.app_state_too_large',
  app_state_rate_limited: 'apps.err.app_state_rate_limited',
  app_data_conflict: 'apps.err.app_data_conflict',
  app_data_too_large: 'apps.err.app_state_too_large',
  app_data_reserved: 'apps.err.app_not_allowed',
  secret_like_content: 'apps.err.secret_like_content',
}
const errorText = (code: string) => t(ERR_KEYS[code] ?? 'apps.err.generic')

// 能看运维服务的应用要在「终端」按钮上写会话数：宿主把每台服务器开着的终端数随上下文给它。
const seesOps = () => app.value?.plugin.permissions.app?.some((p) => p.id === 'ops_view' && p.state === 'allowed') ?? false
function terminalCounts() {
  const out: Record<string, number> = {}
  for (const tab of dock.openTabs) if (tab.target.kind !== 'device') out[tab.target.serverId] = (out[tab.target.serverId] ?? 0) + 1
  return out
}

// 运行有更新：服务端给出哪些应用看得到，这里只转给名单里的当前应用。
onBeforeUnmount(onFlowRun((e) => { if (runs.take(e, app.value?.installId)) pushSoon() }))
onBeforeUnmount(onAppEvent((e) => { if (changes.take(e, app.value?.installId)) pushSoon() }))

function context() {
  const query: Record<string, string> = {}
  // 宿主自己用来开界面的参数（设置、等你决定、插件深链等）不下发给应用。
  for (const [k, v] of Object.entries(route.query)) if (typeof v === 'string' && !isHostReservedQuery(k)) query[k] = v
  const f = frameEl.value
  return {
    theme: theme.resolved,
    locale: locale.value === 'en' ? ('en-US' as const) : ('zh-CN' as const),
    variables: hostStyleVariables(readDocumentThemeVar),
    route: { path: `/${rest.value}`, query },
    size: { width: f?.clientWidth ?? 0, height: f?.clientHeight ?? 0 },
    ...(seesOps() ? { terminals: terminalCounts() } : {}),
    ...runs.context(),
    ...changes.context(),
    ...visibleAppPages(app.value?.name ?? ''),
  }
}

// 应用在自己里面走了几步，记在那一条历史上：浏览器后退、前进、刷新之后仍然对得上。
// 从别处进来、宿主自己换的地址都没有这个数，按没有上一处算，所以不会退出应用。
const steps = () => Number(router.options.history.state.appSteps) || 0
/** 正在退：退完之前再点一次不算，免得多退一步退出应用。 */
let goingBack: (() => void) | undefined
onBeforeUnmount(() => goingBack?.())

function onStatus(status: BridgeStatus) {
  // 握手还没完时变过的，这时补发。
  if (status === 'ready') { ready.value = true; if (changes.pending()) pushSoon(); return }
  card.value = null
  stopCardPolls()
  // 取到的界面没握手（多半是票刚好失效）：自动重换一次票；再失败才说没有响应。
  if (status === 'no_response' && !retriedTicket) { retriedTicket = true; void open(); return }
  block.value = status === 'left' ? 'left' : 'noResponse'
}

function attach(el: HTMLIFrameElement | null) {
  bridge?.dispose()
  bridge = null
  const a = app.value
  if (!el || !a) return
  bridge = createAppBridge({
    frame: el,
    installId: a.installId,
    view: a.plugin.app?.entry ?? '',
    api: appsApi,
    hostVersion: __APP_VERSION__,
    context,
    tools: () => (a.plugin.permissions.tools ?? []).map((tool) => ({ name: tool.name, description: lt(tool.label) })),
    confirm,
    navigate: (path, query, replace) => {
      const to = { path: `/apps/${a.name}${path === '/' ? '' : path}`, query }
      void (replace ? router.replace({ ...to, state: { appSteps: steps() } }) : router.push({ ...to, state: { appSteps: steps() + 1 } }))
    },
    back: (path, query) => {
      if (goingBack) return
      if (!steps()) { void router.replace({ path: `/apps/${a.name}${path === '/' ? '' : path}`, query }); return }
      goingBack = router.afterEach(() => { goingBack?.(); goingBack = undefined })
      router.back()
    },
    hostOpen: (target, params) => hostOpen.open(target, params),
    openLink,
    policyOff: hostOpen.policyOff,
    errorText,
    onStatus,
    fileHandlers: a.plugin.app?.fileHandlers ?? [],
    onOpenLocal: (file) => {
      const dot = file.name.lastIndexOf('.')
      const ext = dot > 0 ? file.name.slice(dot).toLowerCase() : ''
      const handler = (a.plugin.app?.fileHandlers ?? []).find((item) => item.view === file.view && ext !== '' && item.extensions.some((e) => e.toLowerCase() === ext))
      if (!handler) return
      localFileError.value = ''
      localFilePermanent.value = false
      localRetry.value = 0
      localFile.value = {
        view: file.view, name: file.name, bytes: new Uint8Array(file.buffer),
        maxBytes: Math.min(handler.maxBytes, 50 << 20),
        ...(file.mimeType ? { mimeType: file.mimeType } : {}),
      }
    },
  })
}
watch(frameEl, (el) => attach(el), { flush: 'post' })

// 主题、语言、路由、尺寸变化：重发 hostContext。
let pushTimer: ReturnType<typeof setTimeout> | undefined
function pushSoon() {
  clearTimeout(pushTimer)
  pushTimer = setTimeout(() => bridge?.pushContext(), 60)
}
watch([() => theme.resolved, locale, () => route.fullPath, () => JSON.stringify(terminalCounts())], () => void nextTick(pushSoon))
let resize: ResizeObserver | undefined
watch(stageEl, (el) => {
  resize?.disconnect()
  if (el && typeof ResizeObserver !== 'undefined') { resize = new ResizeObserver(pushSoon); resize.observe(el) }
})
onBeforeUnmount(() => { clearTimeout(pushTimer); resize?.disconnect(); teardown(); openSeq++ })

// 安装版本变了（升级、重新读取）：旧界面继续可用，浮层提示后由用户点「重新打开」。
watch(() => app.value?.plugin.version, (v) => {
  const a = app.value
  if (!opened.value || !a || !v || !openedVersion.value || v === openedVersion.value) return
  openedVersion.value = v
  toast(t('apps.updated', { app: a.title }), 8000, 'info', { label: t('apps.reopen'), run: () => reopen() })
})

const cardView = computed(() => {
  const id = card.value?.decision.decisionIds[0]
  return id ? decisions.items.find((d) => d.id === id) ?? null : null
})
/** 结果已交给应用的那次调用。点了「稍后」、离开了应用页的不算：应用不会再说，由确认卡说。 */
let settledCall = ''
provide(APP_TELLS, (callId) => !!bridge && !!app.value && tellsUnpricedStart(app.value.name, app.value.source, frameVersion) && (card.value?.decision.callId ?? settledCall) === callId)
function settleCard(outcome: ConfirmOutcome) {
  const c = card.value
  if (!c) return
  card.value = null
  if (outcome === 'settled') settledCall = c.decision.callId
  stopCardPolls()
  c.resolve(outcome)
}
function confirm(decision: OpsNeedsConfirmation): Promise<ConfirmOutcome> {
  return new Promise((resolve) => {
    cardSeen = false
    card.value = { decision, resolve, answered: false }
    void decisions.load()
    // 卡在别处（手机、「等你决定」）被处理：调用落定后收起卡，由通道取结果。
    stopCardPolls()
    cardPoll = setInterval(async () => {
      const a = app.value
      const cur = card.value
      if (!a || !cur) return
      const got = await appsApi.getCall(a.installId, decision.callId).catch(() => null)
      // 读回来时这张卡已被收掉或换成了下一张，就不再动它
      if (got && got.status !== 'needs_confirmation' && card.value === cur) settleCard('settled')
    }, 2000)
  })
}
// 在这里点了同意 / 不同意：卡先收起，等调用落定再由通道取结果；决定又回到「等你决定」就是没提交成，卡重新出现（提示由决定列表自己弹，这里不再弹第二条）。
function cardAnswered() {
  const c = card.value
  if (!c || c.answered) return
  card.value = { ...c, answered: true }
  clearInterval(cardPoll)
  clearInterval(answeredPoll)
  answeredPoll = setInterval(async () => {
    const a = app.value
    const cur = card.value
    if (!a || !cur) return
    const got = await appsApi.getCall(a.installId, cur.decision.callId).catch(() => null)
    if (got && got.status !== 'needs_confirmation' && card.value === cur) settleCard('settled')
  }, 500)
}
function cardRestored() {
  const c = card.value
  if (!c?.answered) return
  clearInterval(answeredPoll)
  card.value = { ...c, answered: false }
}
watch(cardView, (v) => {
  if (v) {
    cardSeen = true
    cardRestored()
  } else if (cardSeen && card.value) cardAnswered()
})
// 标题与来源按卡的种类写：同意才执行的卡，问法本身就是一整句；运维卡写「谁想要做什么、由哪个插件执行」；决定还没取到就不写标题。
const cardTexts = computed(() => {
  const d = cardView.value
  const name = app.value?.title ?? ''
  if (!d?.approval && d?.opsCall) {
    const action = lt(d.opsCall.preview?.summary) || d.opsCall.toolLabel || ''
    return { title: t('apps.confirm.title', { app: name, action }), from: t('apps.confirm.from', { app: name, plugin: d.opsCall.serviceName ?? '' }), irreversible: d.opsCall.risk === 'delete' }
  }
  return { title: d ? (d.approval && approvalAsk(d.approval)) || d.question : '', from: t('apps.confirm.fromApp', { app: name }), irreversible: d?.approval?.irreversible === true }
})
onBeforeUnmount(stopCardPolls)

// ── 外链：宿主自己的浮层确认，点了「打开」才开新窗口 ──
const link = ref<{ host: string; resolve: (ok: boolean) => void } | null>(null)
function openLink(url: URL): Promise<boolean> {
  return new Promise((resolve) => { link.value = { host: url.host, resolve } })
}
function answerLink(ok: boolean) {
  link.value?.resolve(ok)
  link.value = null
}

// ── 替换内容 ──
function reopen() {
  retriedTicket = false
  void open()
}
const retrying = ref(false)
/** 真的重新读一次目录，再看应用装上没有；还是读不到就留在原地。 */
async function retryCatalog() {
  if (retrying.value) return
  retrying.value = true
  const mine = openSeq
  const found = await catalogReadable(true)
  if (found) await apps.load(true)
  retrying.value = false
  if (mine !== openSeq || app.value) return
  block.value = found ? 'missing' : 'catalogDown'
}
const notice = computed<{ text: string; go?: string; run?: () => void } | null>(() => {
  const a = app.value
  const id = a?.installId ?? ''
  const plugin = () => void router.push(pluginsLink({ plugin: id }, here()))
  switch (block.value) {
    case 'disabled': return { text: t('apps.state.disabled'), go: t('apps.state.disabled.go'), run: plugin }
    case 'ask': return { text: t('apps.state.ask', { app: a?.title ?? '' }), go: t('apps.state.ask.go'), run: () => { asking.value = true } }
    case 'missing': return { text: t('apps.state.missing'), go: t('apps.state.missing.go'), run: () => void router.push(appsLink({ add: 'install', plugin: name.value }, here())) }
    case 'outdated': return { text: t('apps.state.outdated'), go: t('apps.state.outdated.go'), run: () => void router.push(pluginsLink({ plugin: id, open: 'upgrade' }, here())) }
    case 'catalogDown': return { text: t('apps.state.catalogDown'), go: t('apps.state.catalogDown.go'), run: () => void retryCatalog() }
    case 'appsOff': return { text: t('apps.state.appsOff') }
    case 'broken': return { text: t('apps.state.broken'), go: t('apps.state.broken.go'), run: plugin }
    case 'offline': return { text: t('apps.state.offline', { machine: machine.value }), go: t('apps.reopen'), run: reopen }
    case 'oldMachine': return { text: t('apps.state.oldMachine', { machine: machine.value }), go: t('apps.state.oldMachine.go'), run: () => void router.push('/devices') }
    case 'packageMissing': return { text: t('apps.state.packageMissing', { machine: machine.value }), go: t('apps.state.packageMissing.go'), run: () => void router.push(pluginsLink({ plugin: id, open: 'upgrade' }, here())) }
    case 'noResponse': return { text: t('apps.state.noResponse'), go: t('apps.reopen'), run: reopen }
    case 'left': return { text: t('apps.state.left'), go: t('apps.reopen'), run: reopen }
    case 'unlimited': return { text: t('apps.state.unlimited'), go: t('apps.state.unlimited.go'), run: () => location.reload() }
    default: return null
  }
})
</script>

<template>
  <PhoneOpsConnect v-if="phoneConnect" />
  <div v-else class="ah" data-testid="app-host">
    <AppNotReady v-if="block === 'notReady' && app" :app="app.title" :plugin="app.plugin" :here="here" @look="look" />
    <div v-else-if="notice" class="ah-empty" data-testid="app-notice" :data-block="block">
      <p>{{ notice.text }}</p>
      <button v-if="notice.go" type="button" class="wb-btn" :disabled="retrying" data-testid="app-notice-go" @click="notice.run?.()">{{ notice.go }}</button>
    </div>
    <template v-else>
      <!-- 第三方应用：宿主画的一道常驻细条（随应用一起出现，不是临时提示） -->
      <div v-if="third" class="ah-third" data-testid="app-third-strip">
        <span class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span>{{ t('apps.third.strip') }}
      </div>
      <div ref="stageEl" class="ah-stage" :data-layout="app?.plugin.app?.layout === 'workspace' ? 'workspace' : undefined">
        <!-- sandbox 只给 allow-scripts：不透明源，读不到云鸢的登录与页面数据；不许导航顶层、不许弹窗、不许表单 -->
        <iframe
          v-if="opened && src" :key="frameKey" ref="frameEl" class="ah-frame" :src="src" :title="app?.title ?? ''"
          sandbox="allow-scripts" referrerpolicy="no-referrer" :inert="card && !card.answered ? true : undefined" data-testid="app-frame"
        ></iframe>
        <div v-if="!ready" class="ah-loading" role="status">{{ t('apps.loading') }}</div>
        <div v-if="localFile" class="ah-local" data-testid="app-local-file">
          <div class="ah-local-head">
            <b>{{ localFile.name }}</b>
            <button type="button" class="wb-btn" data-testid="app-local-close" @click="closeLocal">{{ t('preview.close') }}</button>
          </div>
          <template v-if="localFileError">
            <div class="ah-local-fallback" role="alert" data-testid="app-local-error">
              <p>{{ localFileError }}</p>
              <button v-if="!localFilePermanent" type="button" class="wb-btn" data-testid="app-local-retry" @click="retryLocal">{{ t('preview.retry') }}</button>
            </div>
          </template>
          <AppFileView
            v-else
            :key="`${localFile.view}:${localFile.name}:${localRetry}`"
            :install-id="app?.installId ?? ''"
            :view="localFile.view"
            :name="localFile.name"
            :bytes="localFile.bytes"
            :max-bytes="localFile.maxBytes"
            :mime-type="localFile.mimeType"
            :file-handlers="app?.plugin.app?.fileHandlers ?? []"
            @failed="onLocalFailed"
          />
        </div>
        <AppConfirmLayer v-if="card && !card.answered" :key="card.decision.callId" :decision="cardView" :title="cardTexts.title" :from="cardTexts.from" :irreversible="cardTexts.irreversible" @later="settleCard('deferred')" />
      </div>
    </template>
    <AppPermissionDialog v-if="block === 'ask' && asking && app" :install-id="app.installId" first @close="asking = false" />
    <AppHostDialogs :dialog="hostOpen.dialog.value" />
    <ConfirmDialog
      :open="!!link" :title="t('apps.link.title', { host: link?.host ?? '' })" :confirm-label="t('apps.link.go')"
      @confirm="answerLink(true)" @cancel="answerLink(false)"
    />
  </div>
</template>

<style scoped>
.ah { position: relative; display: flex; flex-direction: column; height: var(--kite-fit-h, calc(100dvh - 56px)); min-height: 0; }
.ah-third { flex: none; display: flex; align-items: center; gap: 6px; box-sizing: border-box; height: 28px; padding: 0 16px; border-bottom: 1px solid var(--line-2); background: var(--paper-3); color: var(--ink-2); font-size: 12px; }
.ah-third .wb-ico { width: 12px; height: 12px; }
.ah-stage { position: relative; flex: 1 1 auto; min-height: 0; }
.ah-stage[data-layout='workspace'] { padding: 0; }
.ah-local { position: absolute; inset: 0; z-index: 5; display: flex; flex-direction: column; min-height: 0; background: var(--paper); }
.ah-local-head { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 8px 14px; border-bottom: 1px solid var(--line-2); font-size: 13px; }
.ah-local > :last-child { flex: 1 1 auto; min-height: 0; }
.ah-local-fallback { flex: 1 1 auto; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; padding: 24px; color: var(--ink-2); font-size: 13px; text-align: center; }
.ah-frame { display: block; width: 100%; height: 100%; border: 0; background: var(--paper); }
.ah-loading { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; color: var(--ink-faint); font-size: 13px; background: var(--paper); pointer-events: none; }
.ah-empty { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; height: 100%; color: var(--ink-2); text-align: center; }
.ah-empty p { margin: 0; color: var(--ink); font-size: 15px; }
</style>
