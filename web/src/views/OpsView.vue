<script setup lang="ts">
// 运维页：左栏是已连接的服务，右侧是选中那家的费用 / 资源 / 操作记录；「全部」看各家合计与全部操作记录。
// 区块按连接器目录声明的 provides 出现。整页高度固定，只有表格体滚动（往下滚到底再取下一页）；
// 提示一律浮层，不往文档流里插条幅。
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { pluginsLink } from '../components/plugins/pluginsLink'
import { locale, t, type MessageKey } from '../i18n'
import { toast, toastError } from '../composables/useToast'
import { newKey } from '../util/idempotencyKey'
import { config } from '../api/config'
import { useWebCapsStore } from '../stores/webCaps'
import { OpsApiError, opsApi, opsErrorText } from '../api/ops'
import type { OpsCredentialRef } from '../api/mcpServices'
import { useDecisionsStore } from '../stores/decisions'
import { HEALTH_KEY, RISK_KEY, lt, opsConnectionIssue, opsList, opsMoney, opsNeedsYouReason, opsTime, vaultParams } from '../util/opsFormat'
import type { OpsBilling, OpsCallView, OpsCatalogEntry, OpsConnection, OpsKindCount, OpsProvide, OpsResources, OpsResource, OpsResourceAction } from '../wire/events'
import { OPS_NAV_KEY } from '../components/ops/opsEntry'
import type { ScopeOption } from '../components/mcp/McpServiceDialog.vue'
import AddConnectionDialog from '../components/ops/AddConnectionDialog.vue'
import PluginCards from '../components/plugins/PluginCards.vue'
import { pluginsApi, type PluginView } from '../api/plugins'
import OpsPolicyDialog from '../components/ops/OpsPolicyDialog.vue'
import ServerReleaseDialog from '../components/ops/ServerReleaseDialog.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import KSelect, { type KOption } from '../components/ui/KSelect.vue'
import LoadFailed from '../components/ui/LoadFailed.vue'

import { sessionCountText, useTerminalDockStore, type DockTarget } from '../stores/terminalDock'
import AnchoredPopover from '../components/AnchoredPopover.vue'
import ServerEditDialog from '../components/devices/ServerEditDialog.vue'
import ServerCredentialDialog from '../components/devices/ServerCredentialDialog.vue'
import type { SSHServerView } from '../wire/sshServers'

const props = defineProps<{ scopeOptions?: ScopeOption[] }>()

const router = useRouter()
const route = useRoute()
const decisions = useDecisionsStore()
const dock = useTerminalDockStore()

const conns = ref<OpsConnection[]>([])
const catalog = ref<OpsCatalogEntry[]>([])
const phase = ref<'loading' | 'ready' | 'failed'>('loading')
async function load(refresh = false, connectedCatalog?: string) {
  try {
    const [c, cat] = await Promise.all([opsApi.overview({ refresh }), catalog.value.length ? Promise.resolve(catalog.value) : opsApi.catalog()])
    conns.value = c
    catalog.value = cat
    phase.value = 'ready'
    if (connectedCatalog && c.some((item) => item.catalogId === connectedCatalog &&
      (item.resources?.status === 'unreachable' || item.resources?.status === 'permission_denied'))) {
      toast(t('ops.line.boundResourcesUnavailable'))
    }
  } catch {
    if (phase.value !== 'ready') phase.value = 'failed'
  }
}
onMounted(() => void load())

// 这一家服务装的插件带的「连接卡片」（ops_connection）：插件视图按服务号对上，读不到就不显示卡片，不影响本页其它内容。
const plugins = ref<PluginView[]>([])
async function loadPlugins() { plugins.value = await pluginsApi.list().catch(() => []) }
onMounted(() => void loadPlugins())
const curPlugin = computed(() => (cur.value ? plugins.value.find((x) => x.serviceId === cur.value!.serviceId && x.cards.some((k) => k.position === 'ops_connection')) : undefined))

const entryOf = (c: OpsConnection) => catalog.value.find((e) => e.id === c.catalogId)
const provides = (c: OpsConnection, k: OpsProvide) => !!entryOf(c)?.provides.includes(k)
// 左栏只列提供了标准信息（费用 / 资源 / 操作记录）的服务；没有这些信息的服务只在设置 · MCP 服务里。
const shown = computed(() => conns.value.filter((c) => (['billing', 'resources', 'activity'] as OpsProvide[]).some((k) => provides(c, k))))
const notConnected = computed(() => catalog.value.filter((e) => !conns.value.some((c) => c.catalogId === e.id)))

const sel = ref<string>('all')
const cur = computed(() => shown.value.find((c) => c.serviceId === sel.value))
const attention = computed(() => shown.value.filter((c) => c.health !== 'ok'))
const unbilled = computed(() => shown.value.filter((c) => provides(c, 'billing') && c.billing?.status !== 'ok').map((c) => c.name))
const totalsByCurrency = computed(() => {
  const m = new Map<string, number>()
  for (const c of shown.value) if (c.billing?.status === 'ok' && c.billing.monthToDate) m.set(c.billing.monthToDate.currency, (m.get(c.billing.monthToDate.currency) ?? 0) + c.billing.monthToDate.amountMinor)
  return [...m].map(([currency, amountMinor]) => opsMoney({ currency, amountMinor }))
})
const healthName = (c: OpsConnection) => t(HEALTH_KEY[c.health])
const attentionText = computed(() => opsList(attention.value.map((c) => t('ops.sum.item', { name: c.name, health: locale.value === 'en' ? healthName(c).toLowerCase() : healthName(c) }))))

// ── 右侧下半：资源 / 操作记录 ──
const tab = ref<'resources' | 'activity'>('resources')
const kindFilter = ref('')
const memberFilter = ref('')
const resRows = ref<OpsResource[]>([])
const resNext = ref('')
const resTotal = ref(0)
const resKinds = ref<OpsKindCount[]>([])
const resStatus = ref<OpsResources['status']>()
const kindsSeen = ref<string[]>([])
const calls = ref<OpsCallView[]>([])
const callsNext = ref('')
const loadingMore = ref(false)
const tableFailed = ref(false)
const isTeam = computed(() => shown.value.some((c) => c.scope !== 'user'))
const members = computed(() => [...new Set(calls.value.filter((a) => a.who.kind === 'member').map((a) => a.who.name))])
const kindLabel = (k: string) => (['server', 'disk', 'snapshot', 'ip', 'security_group', 'domain', 'dns_record', 'mail_domain', 'runner'].includes(k) ? t(`ops.kind.${k}` as MessageKey) : k)

const resourceTotal = (resources: OpsResources | undefined) => resources?.kinds?.some((kind) => kind.status === 'unreachable') ? '—' : resources?.total ?? 0
const resourceCounts = computed(() => resKinds.value.map((item) => {
  if (item.status === 'not_activated') return t('ops.res.snapshotNotActivated')
  const kind = kindLabel(item.kind)
  return item.status === 'unreachable' ? t('ops.res.kindUnavailable', { kind }) : t('ops.res.kindCount', { kind, n: item.count ?? 0 })
}).join(' · '))

function seedResources(c: OpsConnection | undefined) {
  resRows.value = c?.resources?.rows ?? []
  resNext.value = c?.resources?.next ?? ''
  resTotal.value = c?.resources?.total ?? 0
  resKinds.value = c?.resources?.kinds ?? []
  resStatus.value = c?.resources?.status
  kindsSeen.value = [...new Set([...resRows.value.map((r) => r.kind), ...resKinds.value.filter((k) => (k.count ?? 0) > 0).map((k) => k.kind)])]
}
async function loadCalls(reset: boolean) {
  const q = { serviceId: sel.value === 'all' ? undefined : sel.value, member: memberFilter.value || undefined, cursor: reset ? undefined : callsNext.value || undefined }
  const page = await opsApi.calls(q)
  calls.value = reset ? page.calls : [...calls.value, ...page.calls]
  callsNext.value = page.next ?? ''
}
async function loadResources(reset: boolean) {
  const c = cur.value
  if (!c) return
  const page = await opsApi.resources(c.serviceId, { kind: kindFilter.value || undefined, cursor: reset ? undefined : resNext.value || undefined })
  resRows.value = reset ? page.rows : [...resRows.value, ...page.rows]
  resNext.value = page.next ?? ''
  resTotal.value = page.total
  if (reset) resKinds.value = page.kinds ?? []
  resStatus.value = page.status
}
async function refreshTable(reset = true) {
  tableFailed.value = false
  try {
    if (tab.value === 'resources' && cur.value) await loadResources(reset)
    else await loadCalls(reset)
  } catch {
    tableFailed.value = true
  }
}
function choose(id: string) {
  sel.value = id
  kindFilter.value = ''
  memberFilter.value = ''
  const c = shown.value.find((x) => x.serviceId === id)
  tab.value = c && provides(c, 'resources') ? 'resources' : 'activity'
  seedResources(c)
  if (tab.value === 'activity') void refreshTable()
}
function pickTab(next: 'resources' | 'activity') {
  tab.value = next
  if (next === 'activity') void refreshTable()
}
function pickKind(k: string) {
  kindFilter.value = k
  void refreshTable()
}
watch(memberFilter, () => void refreshTable())
watch(shown, (list) => {
  if (sel.value !== 'all' && !list.some((c) => c.serviceId === sel.value)) sel.value = 'all'
})
// 「全部」一进来就是操作记录。
watch(phase, (p) => { if (p === 'ready' && sel.value === 'all') void refreshTable() })
const hasMore = computed(() => (tab.value === 'resources' && cur.value ? !!resNext.value : !!callsNext.value))
async function onScroll(e: Event) {
  const el = e.target as HTMLElement
  if (loadingMore.value || !hasMore.value || el.scrollTop + el.clientHeight < el.scrollHeight - 80) return
  loadingMore.value = true
  await refreshTable(false)
  loadingMore.value = false
}
const showResources = computed(() => tab.value === 'resources' && sel.value !== 'all' && !!cur.value)
const rowCount = computed(() => (showResources.value ? resTotal.value || resRows.value.length : calls.value.length))

const resultKey = (s: string): MessageKey => {
  if (s === 'succeeded') return 'ops.result.done'
  if (s === 'rejected') return 'ops.result.rejected'
  if (s === 'expired') return 'ops.result.expired'
  if (s === 'awaiting_confirmation') return 'ops.result.pending'
  if (s === 'unknown') return 'ops.result.unknown'
  if (s === 'stale') return 'ops.result.stale'
  if (s === 'confirmed' || s === 'running') return 'ops.result.running'
  return 'ops.result.failed'
}
const actorName = (a: OpsCallView) => (a.who.kind === 'me' ? t('ops.who.me') : a.who.name)
const whereText = (a: OpsCallView) => a.who.actionName || (a.who.kind === 'me' ? t('ops.where.web') : '—')

const stateLabel = (s: string) => (['running', 'stopped', 'pending', 'active', 'warning', 'unknown'].includes(s) ? t(`ops.state.${s}` as MessageKey) : s)
const actionKey = (a: OpsResourceAction): MessageKey => `ops.act.${a}` as MessageKey
const rowActions = (r: OpsResource) => r.actions.filter((a) => a !== 'edit' && (a !== 'release' || !!r.deviceId))
const billingCode = (b: OpsBilling | undefined): MessageKey => (b?.status === 'permission_denied' ? 'ops.bill.denied' : b?.status === 'unsupported' ? 'ops.bill.unsupported' : 'ops.bill.unreachable')
const updated = (iso: string) => {
  const m = Math.round((Date.now() - Date.parse(iso)) / 60000)
  return m < 1 ? t('ops.bill.updatedNow') : t('ops.bill.updated', { n: m })
}
const days = (iso?: string) => (iso ? Math.max(0, Math.ceil((Date.parse(iso) - Date.now()) / 86400000)) : 0)

// ── 设置 / 去处理：都落到插件（选中那一项；focus=egress 直接打开它的「从哪里访问」）或保管应用 ──
const here = () => ({ path: route.path, query: { ...route.query } })
function openSettings(serviceId?: string, focus?: 'egress') {
  void router.push(pluginsLink({ ...(serviceId ? { plugin: serviceId } : {}), ...(focus ? { focus } : {}) }, here()))
}
// 页头「添加服务」：打开插件的添加，筛到「运维」。按某一家「连接」/ 换凭据仍走本页的连接弹框（只有选凭据这一步，一层）。
function openPluginsAdd() {
  void router.push(pluginsLink({ add: 'find', category: 'ops' }, here()))
}
const needsYouLine: Record<string, MessageKey> = {
  sync: 'ops.line.needsYou.sync',
  escrow: 'ops.line.needsYou.escrow',
  approval: 'ops.line.needsYou.approval',
  aiAccess: 'ops.line.needsYou.aiAccess',
  connect: 'ops.line.needsYou.connect',
  '': 'ops.line.needsYou',
}
const healthLine = computed(() => {
  const c = cur.value
  if (!c || c.health === 'ok') return null
  if (c.health === 'partial' && (c.resources?.status === 'unreachable' || c.resources?.status === 'permission_denied')) {
    return {
      msg: t(c.resources.status === 'permission_denied' ? 'ops.line.resourcePermission' : 'ops.line.resourcesUnavailable'),
      action: t('ops.line.retry'),
      run: () => void retryResources(c),
    }
  }
  const name = c.name
  const dayN = days(c.expiresAt)
  const text: Record<string, [string, string, () => void]> = {
    partial: [t('ops.line.partial'), t('ops.line.changeCredential'), () => openSettings(c.serviceId)],
    credential_expiring: [t('ops.line.expiring', { n: dayN }), t('ops.line.updateCredential'), () => openSettings(c.serviceId)],
    balance_low: [t('ops.line.lowBalance', { amount: opsMoney(c.billing?.balance) }), '', () => {}],
    auth_failed: [t('ops.line.authFailed'), t('ops.line.changeCredential'), () => changeCredential(c)],
    needs_binding: [t('ops.line.needsBinding', { name }), t('ops.line.chooseCredential'), () => openAdd(c.catalogId)],
    credentialUnusable: [t('ops.line.credentialUnusable', { name, ...vaultParams() }), t('ops.add.changeCredential'), () => changeCredential(c)],
    needsYou: [t(needsYouLine[opsNeedsYouReason(c.healthCode)], vaultParams()), t('ops.action.reconfirm'), () => changeCredential(c)],
    disabled: [t('ops.line.disabled'), t('ops.line.enable'), () => openSettings(c.serviceId)],
    egressOffline: [t('ops.line.egressOffline', { name, machine: c.egress?.machineName ?? '' }), t('ops.line.useAnother'), () => openSettings(c.serviceId, 'egress')],
    vaultUnreachable: [t('ops.line.vaultUnreachable', { name, ...vaultParams() }), t('ops.line.retry'), () => void load(true)],
    noResponse: [t('ops.line.noResponse', { name }), t('ops.line.retry'), () => void load(true)],
  }
  const [msg, action, run] = text[opsConnectionIssue(c.health, c.healthCode)] ?? ['', '', () => {}]
  return { msg, action, run }
})
let retryingResources = false
async function retryResources(c: OpsConnection) {
  if (retryingResources) return
  retryingResources = true
  try {
    const page = await opsApi.resources(c.serviceId)
    if (cur.value !== c) return
    if (page.status !== 'ok') {
      toastError(t(page.status === 'permission_denied' ? 'ops.line.resourcePermission' : 'ops.line.resourcesUnavailable'))
      return
    }
    const billingDenied = c.billing?.status === 'permission_denied'
    const updated: OpsConnection = {
      ...c, resources: page, health: billingDenied ? 'partial' : 'ok', healthCode: billingDenied ? 'ops_permission_denied' : undefined,
    }
    conns.value = conns.value.map((item) => item.serviceId === c.serviceId ? updated : item)
    if (!kindFilter.value) seedResources(updated)
  } catch (e) {
    toastError(opsErrorText(e))
  } finally {
    retryingResources = false
  }
}
const accountLine = (c: OpsConnection) => [c.account, c.scope === 'user' ? t('ops.scope.user') : t('ops.scope.team'), c.egress ? t('ops.via', { name: c.egress.machineName }) : t('ops.viaKite')].filter(Boolean).join(' · ')

// ── 添加服务 ──
const addOpen = ref(false)
const addPreset = ref('')
const addCredential = ref<OpsCredentialRef | undefined>()
const addReplacement = ref<OpsConnection>()
function openAdd(id = '', credential?: OpsCredentialRef, replacement?: OpsConnection) {
  addPreset.value = id
  addCredential.value = credential
  addReplacement.value = replacement
  addOpen.value = true
}
function changeCredential(c: OpsConnection) {
  if (c.scope === 'user') openAdd(c.catalogId, undefined, c)
  else openSettings(c.serviceId)
}
// 从「等你决定」里的「去连接」卡过来（?connect=<目录号>&card=<卡号>）：等连接列表读回来后再分流——
// 这家还没有连接 → 打开已选好这家的添加服务弹框（卡上带了智能体建议的凭据就一并预选）；
// 已有连接但没连好 → 打开这条连接的换凭据弹框（不新建第二条）；已经连好 → 只弹一句提示并试连一次，由服务端结清卡。
// 地址里只有卡号，凭据从卡的内容里取（store 里没有这张卡时不预选）。
const fromCard = ref('')
const pendingConnect = ref<{ id: string; card: string } | null>(null)
function routeConnect(id: string, card: string) {
  fromCard.value = card
  const credential = decisions.items.find((d) => d.id === card)?.opsCall?.credential
  const mine = conns.value.find((c) => c.catalogId === id && c.scope === 'user')
  if (!mine) openAdd(id, credential)
  else if (mine.health !== 'ok') openAdd(id, credential, mine)
  else {
    fromCard.value = ''
    toast(t('ops.toast.alreadyConnected', { name: mine.name }))
    void opsApi.test(mine.serviceId).catch(() => {})
  }
}
// 从设置 · 插件的「去运维页」来：?service=<服务号> 选中那一家，读一次就从地址栏抹掉。
watch([() => route.query.service, phase], ([id, ph]) => {
  if (typeof id !== 'string' || !id || ph !== 'ready') return
  if (shown.value.some((c) => c.serviceId === id)) choose(id)
  const q = { ...route.query }
  delete q.service
  void router.replace({ path: route.path, query: q })
}, { immediate: true })
watch(() => route.query.connect, (id) => {
  if (typeof id !== 'string' || !id) return
  pendingConnect.value = { id, card: typeof route.query.card === 'string' ? route.query.card : '' }
  const q = { ...route.query }
  delete q.connect
  delete q.card
  void router.replace({ path: route.path, query: q })
}, { immediate: true })
watch([pendingConnect, phase], ([p, ph]) => {
  if (!p || ph !== 'ready') return
  pendingConnect.value = null
  routeConnect(p.id, p.card)
}, { immediate: true })
function onConnected(catalogId: string) {
  void load(true, catalogId)
  if (!catalogId || !fromCard.value) return
  toast(t('ops.add.toast.askerTold'))
  fromCard.value = ''
}
function closeAdd() {
  addOpen.value = false
  fromCard.value = ''
}

function terminalTarget(row: OpsResource): DockTarget | undefined {
  const terminal = row.terminal
  if (!terminal?.serverId) return
  return { kind: terminal.kind ?? 'ssh', serverId: terminal.serverId, name: terminal.name || row.name }
}
const terminalCount = (row: OpsResource) => {
  const target = terminalTarget(row)
  return target ? dock.countFor(target) : 0
}
const joinRow = ref<OpsResource>()
const joinCredentials = ref<SSHServerView>()
const joinEditing = ref<SSHServerView>()
function joined(server: SSHServerView) {
  joinEditing.value = undefined
  joinRow.value = undefined
  if (!server.credential) joinCredentials.value = server
  else void load(true)
}
function openTerminal(row: OpsResource) {
  const target = terminalTarget(row)
  if (row.terminal?.state === 'ready' && target) dock.openFor(target)
  else if (row.terminal?.state === 'not_joined' && row.terminal.joinable) joinRow.value = row
}
const terminalAnchors = new Map<string, HTMLElement>()
function setTerminalAnchor(id: string, el: unknown) {
  if (el instanceof HTMLElement) terminalAnchors.set(id, el)
  else terminalAnchors.delete(id)
}
const linkTip = ref<{ row: OpsResource; message: string }>()
let linkTipTimer: ReturnType<typeof setTimeout> | undefined
function linkUnavailable(row: OpsResource | undefined) {
  if (!row || !terminalAnchors.has(row.id)) { toast(t('terminal.linkFailed')); return }
  const terminal = row.terminal
  const reasons: Record<string, MessageKey> = {
    not_joined: terminal?.joinable ? 'terminal.notJoined.joinable' : 'terminal.notJoined',
    joining: 'terminal.joining',
    needs_fix: terminal?.kind === 'host' ? 'terminal.noHostAccess' : 'terminal.needsFix',
    stopped: 'terminal.stopped',
  }
  linkTip.value = { row, message: t(reasons[terminal?.state ?? ''] ?? 'terminal.linkFailed') }
  clearTimeout(linkTipTimer)
  linkTipTimer = setTimeout(() => { linkTip.value = undefined }, 4000)
}
onBeforeUnmount(() => clearTimeout(linkTipTimer))
let handledLink = ''
watch(
  () => [route.query.terminal, route.query.server, phase.value] as const,
  async ([intent, serverId, readiness]) => {
    if (intent !== 'open') { handledLink = ''; return }
    if (readiness === 'loading' || typeof serverId !== 'string' || serverId === handledLink) return
    handledLink = serverId
    let row = resRows.value.find((item) => item.terminal?.serverId === serverId)
    if (!row) {
      const connection = shown.value.find((item) => item.resources?.rows?.some((resource) => resource.terminal?.serverId === serverId))
      if (connection) {
        choose(connection.serviceId)
        await nextTick()
        row = resRows.value.find((item) => item.terminal?.serverId === serverId)
          ?? connection.resources?.rows?.find((resource) => resource.terminal?.serverId === serverId)
      }
    }
    if (route.query.server !== serverId || route.query.terminal !== 'open') return
    if (row?.terminal?.state === 'ready' && terminalTarget(row)) openTerminal(row)
    else linkUnavailable(row)
    void router.replace({ query: { ...route.query, terminal: undefined, server: undefined } })
  },
  { immediate: true, flush: 'post' },
)

// ── 行上的动作 ──
const releaseRow = ref<OpsResource | null>(null)
const pending = ref<{ call: OpsCallView; busy: boolean } | null>(null)
// 目录里的写入工具按「动作_类型」命名：开 / 关机是 start_server / stop_server，删除是 delete_<类型>。
const toolFor = (a: OpsResourceAction, kind: string) => (a === 'start' || a === 'stop' ? `${a}_server` : `delete_${kind}`)
function reportOutcome(call: OpsCallView | undefined, success: string) {
  if (call?.status === 'succeeded') {
    toast(success)
    void load(true)
    if (tab.value === 'resources' && cur.value?.serviceId === call.serviceId && call.tool === 'delete_domain') void refreshTable()
  } else if (call?.status === 'running' || call?.status === 'confirmed' || call?.status === 'rejected' && !call.code) {
    toast(t(resultKey(call.status)))
  } else {
    toastError(opsErrorText(new OpsApiError(call?.code ?? (call ? 'ops_call_settled' : 'ops_outcome_unknown'))))
  }
}
async function act(r: OpsResource, a: OpsResourceAction) {
  const c = cur.value
  if (!c) return
  if (a === 'open_device') {
    void router.push({ path: '/devices', query: { machine: r.deviceId ?? '' } })
    return
  }
  if (a === 'release') {
    releaseRow.value = r
    return
  }
  const postmarkDelete = c.catalogId === 'postmark' && r.kind === 'mail_domain' && a === 'delete'
  const domainId = Number(r.id)
  if (postmarkDelete && (!/^\d+$/.test(r.id) || !Number.isSafeInteger(domainId) || domainId <= 0 || !r.name.trim())) {
    toastError(t('ops.act.invalidDomain'))
    return
  }
  try {
    const args = postmarkDelete ? { domainId } : c.catalogId === 'volcengine' ? { instanceId: r.id, region: r.region } : { id: r.id, kind: r.kind }
    const got = await opsApi.callTool({ serviceId: c.serviceId, tool: postmarkDelete ? 'delete_domain' : toolFor(a, r.kind), arguments: args, idempotencyKey: newKey() })
    if (got?.status === 'needs_confirmation' && got.call?.status === 'awaiting_confirmation') pending.value = { call: got.call, busy: false }
    else reportOutcome(got?.call, t('ops.act.sent', { act: t(actionKey(a)), name: r.name }))
  } catch (e) {
    toastError(opsErrorText(e))
  }
}
// 开机这类花钱的确认前也先给报价：预览里带了报价就排在最前一行。
const pendingLines = computed(() => {
  const pv = pending.value?.call.preview
  const q = pv?.quote
  const price = q ? [`${opsMoney(q.unit)}${t(`ops.per.${q.per}` as MessageKey)}${q.monthlyEstimate ? ` · ${t('decision.ops.monthly', { amount: opsMoney(q.monthlyEstimate) })}` : ''}`, ...(q.bandwidth && q.bandwidthPer === 'GB' ? [t('ops.quote.traffic', { price: opsMoney(q.bandwidth) })] : [])] : []
  const deletes = (pv?.deletes ?? []).map((item) => {
    if (item.kind === 'mail_domain') return t('ops.act.deleteDomain', { name: item.name })
    if (item.kind === 'dns_record') return t('ops.act.deleteDNSRecord', { name: item.name, detail: lt(item.detail) })
    return [item.name, lt(item.detail)].filter(Boolean).join(' · ')
  })
  return [...price, ...(pv?.lines ?? []).map(lt), ...deletes]
})
async function confirmPending(yes: boolean) {
  const p = pending.value
  if (!p || p.busy) return
  if (!yes) {
    pending.value = null
    void opsApi.reject(p.call.callId).catch((e) => toastError(opsErrorText(e)))
    return
  }
  p.busy = true
  try {
    const reply = await opsApi.confirm(p.call.callId, p.call.preview?.previewHash ?? '')
    reportOutcome(reply?.call, t('ops.act.confirmed'))
    pending.value = null
  } catch (e) {
    p.busy = false
    pending.value = null
    toastError(e instanceof OpsApiError && e.code === 'ops_preview_stale' ? t('ops.err.previewStale') : opsErrorText(e))
  }
}
// ── 权限：连好之后改「允许智能体做什么」 ──
const policyOpen = ref(false)
const caps = useWebCapsStore()

// 开发环境的示例页（地址带 opsDemo=1）：按小面板的选择定「凭据保管 / 直接填写」，并显示小面板。
const DemoBar = import.meta.env.DEV ? defineAsyncComponent(() => import('../components/ops/OpsDemoBar.vue')) : undefined
const demoOn = ref(false)
if (import.meta.env.DEV && config.mock) {
  void import('../api/opsMock').then((m) => {
    if (!m.opsDemoOn()) return
    const personal = m.demoMode() === 'personal'
    caps.ops = true
    caps.mcpCredentialVault = !personal
    caps.mcpMachineEgress = personal
    demoOn.value = true
  })
}

const memberOptions = computed<KOption[]>(() => [{ value: '', label: t('ops.filter.all') }, ...members.value.map((m) => ({ value: m, label: m }))])
const title = computed(() => t(OPS_NAV_KEY))
</script>

<template>
  <div class="ops" data-testid="ops-page">
    <header class="ops-head">
      <div class="ops-h1">
        <h1>{{ title }}</h1>
        <p v-if="shown.length" class="ops-sum" data-testid="ops-summary">
          <span>{{ t('ops.sum.spent') }} <b>{{ totalsByCurrency.join(' + ') || '—' }}</b><template v-if="unbilled.length">{{ t('ops.sum.unbilled', { names: opsList(unbilled) }) }}</template></span>
          <span v-if="attention.length" class="ops-att">· {{ t('ops.sum.attention', { n: attention.length }) }}{{ attentionText }}</span>
          <span v-else class="ops-ok">· {{ t('ops.sum.allOk') }}</span>
        </p>
      </div>
      <button type="button" class="ops-btn ops-add" data-testid="ops-add" @click="openPluginsAdd()">{{ t('ops.add') }}</button>
    </header>

    <LoadFailed v-if="phase === 'failed'" :message="t('ops.loadFailed')" :retry-label="t('ops.retry')" @retry="load()" />
    <div v-else-if="phase === 'loading'" class="ops-loading" role="status">{{ t('ops.loading') }}</div>

    <!-- 空态：一个都没连 -->
    <section v-else-if="!shown.length" class="ops-empty" data-testid="ops-empty">
      <h2>{{ t('ops.empty.title') }}</h2>
      <p>{{ t('ops.empty.body') }}</p>
      <div class="ops-empty-grid">
        <button v-for="e in catalog" :key="e.id" type="button" class="ops-cat" data-testid="ops-cat" @click="openAdd(e.id)">
          <b>{{ lt(e.name) }}</b><span>{{ lt(e.blurb) }}</span>
        </button>
      </div>
    </section>

    <div v-else class="ops-body">
      <nav class="ops-rail" :aria-label="t('ops.rail.label')">
        <button type="button" class="ops-ri" :class="{ on: sel === 'all' }" data-testid="ops-rail-all" @click="choose('all')">
          <span class="ops-rn">{{ t('ops.rail.all') }}</span><span class="ops-rm">{{ totalsByCurrency.join(' + ') }}</span>
        </button>
        <button v-for="c in shown" :key="c.serviceId" type="button" class="ops-ri" :class="{ on: sel === c.serviceId }" data-testid="ops-rail-item" :data-service="c.serviceId" @click="choose(c.serviceId)">
          <span class="ops-rn">{{ c.name }}</span>
          <span class="ops-cap" :data-h="c.health">{{ healthName(c) }}</span>
          <span class="ops-rm">{{ c.billing?.monthToDate ? t('ops.rail.monthly', { amount: opsMoney(c.billing.monthToDate) }) : c.account }}</span>
        </button>
        <div class="ops-rail-sep"></div>
        <div v-for="e in notConnected" :key="e.id" class="ops-ri off">
          <span class="ops-rn">{{ lt(e.name) }}</span>
          <button type="button" class="ops-link" @click="openAdd(e.id)">{{ t('ops.rail.connect') }}</button>
        </div>
        <p class="ops-rail-foot">{{ t('ops.rail.foot') }}<button type="button" class="ops-link" @click="openSettings()">{{ t('ops.rail.settings') }}</button>{{ t('ops.rail.footEnd') }}</p>
      </nav>

      <main class="ops-main">
        <!-- 全部 -->
        <template v-if="sel === 'all'">
          <div class="ops-tiles" data-testid="ops-all-tiles">
            <div v-for="c in shown" :key="c.serviceId" class="ops-tile" role="button" tabindex="0" data-testid="ops-tile" @click="choose(c.serviceId)" @keydown.enter="choose(c.serviceId)">
              <div class="ops-tile-h"><b>{{ c.name }}</b><span class="ops-cap" :data-h="c.health">{{ healthName(c) }}</span></div>
              <div v-if="c.billing?.status === 'ok'" class="ops-tile-v">{{ t('ops.rail.monthly', { amount: opsMoney(c.billing.monthToDate) }) }}<small>{{ t('ops.tile.balance', { amount: opsMoney(c.billing.balance) }) }}</small></div>
              <div v-else-if="provides(c, 'billing')" class="ops-tile-v dim">{{ c.billing?.status === 'permission_denied' ? t('ops.tile.costDenied') : t('ops.tile.costDown') }}<small v-if="provides(c, 'resources')">{{ t('ops.tile.resources', { n: resourceTotal(c.resources) }) }}</small></div>
              <div v-else-if="provides(c, 'resources')" class="ops-tile-v dim">{{ t('ops.tile.resources', { n: resourceTotal(c.resources) }) }}</div>
              <div v-else class="ops-tile-v dim">{{ c.account }}</div>
              <p class="ops-tile-note">{{ c.health === 'partial' ? t('ops.tile.partialNote') : '' }}</p>
            </div>
          </div>
          <div class="ops-tabs"><span class="ops-tab on">{{ t('ops.tab.activity') }}</span>
            <label v-if="isTeam" class="ops-filter">{{ t('ops.filter.member') }} <KSelect v-model="memberFilter" :options="memberOptions" variant="pill" :label="t('ops.filter.member')" testid="ops-member-filter" /></label>
          </div>
        </template>

        <!-- 单家 -->
        <template v-else-if="cur">
          <div class="ops-ch">
            <div class="ops-ch-t"><h2>{{ cur.name }}</h2>
              <!-- 健康说明只占这一行原位（不在下面插提示条）：正常时是账号信息，有问题时换成问题与处理入口。 -->
              <span v-if="!healthLine" class="ops-acct" data-testid="ops-account-line">{{ accountLine(cur) }}</span>
              <span v-else class="ops-acct ops-health" :data-h="cur.health" data-testid="ops-health-line">{{ healthLine.msg }} <button v-if="healthLine.action" type="button" class="ops-link" @click="healthLine.run()">{{ healthLine.action }}</button></span>
            </div>
            <span class="ops-cap big" :data-h="cur.health" data-testid="ops-health-cap">{{ healthName(cur) }}</span>
            <button v-if="entryOf(cur)" type="button" class="ops-btn sm" data-testid="ops-policy-open" @click="policyOpen = true">{{ t('ops.policy.open') }}</button>
            <button type="button" class="ops-btn sm" data-testid="ops-settings" @click="openSettings(cur.serviceId)">{{ t('ops.settings') }}</button>
          </div>

          <div v-if="provides(cur, 'billing')" class="ops-bill" data-testid="ops-billing">
            <template v-if="cur.billing?.status === 'ok'">
              <div class="ops-kv"><span>{{ t('ops.bill.balance') }}</span><b>{{ opsMoney(cur.billing.balance) }}</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.month') }}</span><b>{{ opsMoney(cur.billing.monthToDate) }}</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.forecast') }}</span><b>{{ opsMoney(cur.billing.forecast) }}</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.last') }}</span><b>{{ opsMoney(cur.billing.lastMonth) }}</b></div>
              <div class="ops-bill-items" :title="cur.billing.items?.map((i) => `${i.label} ${opsMoney(i.amount)}`).join('\n')">
                <span v-for="i in (cur.billing.items ?? []).slice(0, 4)" :key="i.label">{{ i.label }} {{ opsMoney(i.amount) }}</span>
                <span v-if="(cur.billing.items?.length ?? 0) > 4" class="dim">{{ t('ops.bill.more', { n: cur.billing.items!.length }) }}</span>
              </div>
              <span class="ops-fresh">{{ updated(cur.billing.fetchedAt) }}</span>
            </template>
            <template v-else>
              <!-- 读不到：四格原位显示「—」（连不上时显示上次读到的数），原因占明细那一行，区块高度不变。 -->
              <div class="ops-kv"><span>{{ t('ops.bill.balance') }}</span><b class="dim">{{ opsMoney(cur.billing?.balance) }}</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.month') }}</span><b class="dim">{{ opsMoney(cur.billing?.monthToDate) }}</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.forecast') }}</span><b class="dim">—</b></div>
              <div class="ops-kv"><span>{{ t('ops.bill.last') }}</span><b class="dim">—</b></div>
              <div class="ops-bill-items ops-bill-miss" data-testid="ops-billing-unavailable">{{ t(billingCode(cur.billing)) }}</div>
              <span class="ops-fresh">{{ cur.billing?.status === 'unreachable' && cur.billing.fetchedAt ? updated(cur.billing.fetchedAt) : '' }}</span>
            </template>
          </div>

          <PluginCards v-if="curPlugin" :key="curPlugin.installId" :plugin="curPlugin" position="ops_connection" class="ops-pcards" />

          <div class="ops-tabs">
            <button v-if="provides(cur, 'resources')" type="button" class="ops-tab" :class="{ on: tab === 'resources' }" data-testid="ops-tab-resources" @click="pickTab('resources')">{{ t('ops.tab.resources') }} <small>{{ resourceTotal(cur.resources) }}</small></button>
            <button type="button" class="ops-tab" :class="{ on: tab === 'activity' }" data-testid="ops-tab-activity" @click="pickTab('activity')">{{ t('ops.tab.activity') }}</button>
            <span v-if="tab === 'resources' && kindsSeen.length > 1" class="ops-kinds">
              <button type="button" :class="{ on: !kindFilter }" @click="pickKind('')">{{ t('ops.filter.all') }}</button>
              <button v-for="k in kindsSeen" :key="k" type="button" :class="{ on: kindFilter === k }" @click="pickKind(k)">{{ kindLabel(k) }}</button>
            </span>
            <label v-if="isTeam && tab === 'activity'" class="ops-filter">{{ t('ops.filter.member') }} <KSelect v-model="memberFilter" :options="memberOptions" variant="pill" :label="t('ops.filter.member')" /></label>
          </div>
        </template>

        <!-- 表格：只在表体内滚动，滚到底再取下一页 -->
        <div class="ops-table" data-testid="ops-table">
          <LoadFailed v-if="tableFailed" :message="t('ops.table.failed')" :retry-label="t('ops.retry')" @retry="refreshTable()" />
          <template v-else-if="showResources && cur">
            <div v-if="!resKinds.length && resStatus && resStatus !== 'ok' && resStatus !== 'empty'" class="ops-tstate" data-testid="ops-res-unavailable">{{ t('ops.res.unavailable') }} <button type="button" class="ops-link" @click="load(true)">{{ t('ops.res.reload') }}</button></div>
            <div v-else-if="!resRows.length" class="ops-tstate" data-testid="ops-res-empty">
              <div>{{ t(resStatus === 'unreachable' ? 'ops.res.unavailable' : 'ops.res.empty') }} <button v-if="resStatus === 'unreachable'" type="button" class="ops-link" @click="refreshTable()">{{ t('ops.res.reload') }}</button></div>
              <div v-if="resourceCounts">{{ resourceCounts }}</div>
            </div>
            <div v-else class="ops-scroll" data-testid="ops-scroll" @scroll.passive="onScroll"><table>
              <thead><tr><th>{{ t('ops.col.name') }}</th><th>{{ t('ops.col.type') }}</th><th>{{ t('ops.col.status') }}</th><th>{{ t('ops.col.region') }}</th><th>{{ t('ops.col.detail') }}</th><th class="r">{{ t('ops.col.actions') }}</th></tr></thead>
              <tbody>
                <tr v-for="r in resRows" :key="`${r.kind}/${r.region ?? ''}/${r.id}`" data-testid="ops-res-row">
                  <td class="nm">{{ r.name }}</td><td>{{ kindLabel(r.kind) }}</td>
                  <td><span class="ops-dot" :data-s="r.state"></span>{{ stateLabel(r.state) }}</td>
                  <td>{{ r.region ?? '—' }}</td><td class="dim">{{ r.detail }}</td>
                  <td class="r ops-resource-actions" :ref="(el) => setTerminalAnchor(r.id, el)">
                    <button v-if="(r.terminal?.state === 'ready' && r.terminal.serverId) || (r.terminal?.state === 'not_joined' && r.terminal.joinable)"
                      type="button" class="ops-act ops-terminal" data-testid="ops-terminal" @click="openTerminal(r)">
                      <i v-if="terminalCount(r)" class="ops-terminal-dot" aria-hidden="true"></i>
                      <i v-else-if="r.terminal.state === 'ready'" class="wb-ico ops-terminal-icon" style="--src: url(/icons/wb/terminal.svg)" aria-hidden="true"></i>
                      {{ r.terminal.state === 'ready' ? (terminalCount(r) ? sessionCountText(terminalCount(r)) : t('terminal.label')) : t('terminal.join') }}
                    </button>
                    <button v-for="a in rowActions(r)" :key="a" type="button" class="ops-act" :class="{ danger: a === 'release' || a === 'delete' }" :data-act="a" @click="act(r, a)">{{ t(actionKey(a)) }}</button></td>
                </tr>
              </tbody>
            </table></div>
          </template>
          <template v-else>
            <div v-if="!calls.length" class="ops-tstate" data-testid="ops-act-empty">{{ t('ops.act.empty') }}</div>
            <div v-else class="ops-scroll" data-testid="ops-scroll" @scroll.passive="onScroll"><table data-testid="ops-activity">
              <thead><tr><th>{{ t('ops.col.time') }}</th><th>{{ t('ops.col.who') }}</th><th>{{ t('ops.col.where') }}</th><th>{{ t('ops.col.what') }}</th><th>{{ t('ops.col.level') }}</th><th>{{ t('ops.col.result') }}</th></tr></thead>
              <tbody>
                <tr v-for="a in calls" :key="a.callId" data-testid="ops-act-row">
                  <td class="dim nowrap">{{ opsTime(a.createdAt) }}</td><td class="nowrap">{{ actorName(a) }}</td><td class="dim">{{ whereText(a) }}</td>
                  <td>{{ a.toolLabel }}</td><td><span class="risk-pill" :data-r="a.risk">{{ t(RISK_KEY[a.risk]) }}</span></td>
                  <td :class="{ dim: a.status === 'succeeded' }">{{ t(resultKey(a.status)) }}</td>
                </tr>
              </tbody>
            </table></div>
          </template>
          <footer class="ops-pager"><span>{{ t('ops.table.count', { n: rowCount }) }}</span></footer>
        </div>
      </main>
    </div>

    <component :is="DemoBar" v-if="demoOn && DemoBar" />
    <AnchoredPopover :open="!!linkTip" :anchor="linkTip ? terminalAnchors.get(linkTip.row.id) ?? null : null"
      placement="bottom-end" role="tooltip" :width="270" :restore-focus="false" initial-focus="none" :label="t('terminal.label')"
      testid="ops-terminal-tip" @close="linkTip = undefined">
      <p class="ops-terminal-tip">{{ linkTip?.message }}</p>
    </AnchoredPopover>
    <ServerEditDialog v-if="joinRow || joinEditing" :server="joinEditing"
      :prefill="joinRow ? { name: joinRow.name, host: joinRow.terminal?.address ?? '' } : undefined"
      @saved="joined" @close="joinRow = undefined; joinEditing = undefined" />
    <ServerCredentialDialog v-if="joinCredentials" :server="joinCredentials" @close="joinCredentials = undefined"
      @saved="joinCredentials = undefined; void load(true)" @edit="joinEditing = joinCredentials; joinCredentials = undefined" />
    <AddConnectionDialog v-if="addOpen" :preset="addPreset" :preset-credential="addCredential" :replacement="addReplacement" :catalog="catalog" :scope-options="props.scopeOptions" @close="closeAdd" @connected="onConnected" @refresh="load(true)" @settings="openSettings" />
    <OpsPolicyDialog
      v-if="policyOpen && cur && entryOf(cur)"
      :service-id="cur.serviceId" :name="cur.name" :tools="entryOf(cur)?.tools ?? []" :policy="cur.policy" :editable="cur.policyEditable !== false"
      @saved="load(true)" @close="policyOpen = false"
    />
    <ServerReleaseDialog v-if="releaseRow?.deviceId" :server-id="releaseRow.deviceId" :name="releaseRow.name" @close="releaseRow = null" @released="load(true)" />
    <ConfirmDialog
      :open="!!pending"
      :title="pending ? lt(pending.call.preview?.summary) || pending.call.toolLabel : ''"
      :lines="pendingLines"
      :confirm-label="t(pending?.busy ? 'ops.act.confirming' : 'ops.act.confirmBtn')"
      :busy="pending?.busy"
      :danger="pending?.call.risk === 'delete'"
      @confirm="confirmPending(true)"
      @cancel="confirmPending(false)"
    />
  </div>
</template>

<style scoped>
.ops { display: flex; flex-direction: column; height: var(--kite-fit-h, calc(100dvh - 56px)); padding: 18px 24px 16px; box-sizing: border-box; gap: 14px; overflow: hidden; }
.ops-head { display: flex; align-items: flex-start; gap: 12px; }
.ops-h1 { flex: 1; min-width: 0; }
.ops-h1 h1 { margin: 0; font-size: 20px; font-weight: 650; }
.ops-sum { margin: 4px 0 0; font-size: 13px; color: var(--ink-2); display: flex; flex-wrap: wrap; gap: 4px; }
.ops-att { color: var(--gold-ink); }
.ops-ok { color: var(--ink-faint); }
.ops-loading { padding: 24px; color: var(--ink-faint); font-size: 13px; }
.ops-btn { font: inherit; font-size: 13px; min-height: 32px; padding: 4px 14px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink); cursor: pointer; }
.ops-btn.sm { min-height: 30px; padding: 4px 12px; font-weight: 500; }
.ops-add { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.ops-body { flex: 1; min-height: 0; display: grid; grid-template-columns: 240px 1fr; gap: 16px; }
.ops-rail { display: flex; flex-direction: column; gap: 4px; overflow-y: auto; min-height: 0; }
.ops-ri { display: grid; grid-template-columns: 1fr auto; gap: 2px 8px; text-align: left; padding: 9px 12px; border-radius: 10px; border: 1px solid transparent; background: none; color: var(--ink); font: inherit; cursor: pointer; }
.ops-ri:hover { background: var(--paper-3); }
.ops-ri.on { background: var(--azure-wash); border-color: var(--azure-soft); }
.ops-ri.off { cursor: default; color: var(--ink-faint); align-items: center; }
.ops-rn { font-weight: 600; font-size: 14px; display: flex; gap: 6px; align-items: center; }
.ops-rm { grid-column: 1 / -1; font-size: 12px; color: var(--ink-faint); }
.ops-rail-sep { height: 1px; background: var(--line); margin: 6px 4px; }
.ops-rail-foot { margin: 8px 12px 0; font-size: 12px; color: var(--ink-faint); line-height: 1.6; }
.ops-link { border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 13px; cursor: pointer; padding: 0 2px; }
.ops-rail-foot .ops-link { font-size: 12px; }
.ops-cap { justify-self: end; align-self: center; font-size: 11px; padding: 1px 7px; border-radius: 9px; background: var(--teal-wash); color: var(--teal-ink); white-space: nowrap; }
.ops-cap[data-h='credential_expiring'], .ops-cap[data-h='balance_low'], .ops-cap[data-h='partial'], .ops-cap[data-h='needs_you'] { background: var(--gold-wash); color: var(--gold-ink); }
.ops-cap[data-h='unreachable'], .ops-cap[data-h='auth_failed'] { background: var(--verm-wash); color: var(--verm-ink); }
.ops-cap[data-h='disabled'] { background: var(--paper-3); color: var(--ink-2); }
.ops-cap.big { font-size: 12px; padding: 2px 10px; }
.ops-main { display: flex; flex-direction: column; min-height: 0; min-width: 0; gap: 12px; }
.ops-ch { display: flex; align-items: center; gap: 10px; }
.ops-ch > div { flex: 1; min-width: 0; }
.ops-ch h2 { margin: 0; font-size: 17px; }
.ops-acct { font-size: 12px; color: var(--ink-faint); }
.ops-ch-t .ops-acct { display: block; height: 18px; line-height: 18px; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; }
.ops-health { color: var(--gold-ink); }
.ops-health[data-h='unreachable'], .ops-health[data-h='auth_failed'] { color: var(--verm-ink); }
.ops-bill { position: relative; display: flex; flex-wrap: wrap; gap: 10px 28px; padding: 12px 16px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); min-height: 86px; box-sizing: border-box; }
.ops-kv { display: flex; flex-direction: column; gap: 2px; }
.ops-kv span { font-size: 12px; color: var(--ink-faint); }
.ops-kv b { font-size: 20px; font-weight: 650; font-variant-numeric: tabular-nums; }
/* 明细行与「读不到」说明共用同一行：固定一行高、独占整行，明细为空也占位，两态区块同高。 */
.ops-bill-items { flex-basis: 100%; display: flex; flex-wrap: nowrap; gap: 14px; height: 18px; line-height: 18px; overflow: hidden; white-space: nowrap; font-size: 12px; color: var(--ink-2); }
.ops-bill-miss { display: block; text-overflow: ellipsis; }
.ops-fresh { position: absolute; top: 10px; right: 14px; font-size: 11px; color: var(--ink-faint); }
.ops-tiles { display: grid; grid-template-columns: repeat(auto-fill, minmax(200px, 1fr)); gap: 10px; }
.ops-tile { padding: 12px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); cursor: pointer; }
.ops-tile:hover { border-color: var(--azure-soft); }
.ops-tile-h { display: flex; justify-content: space-between; align-items: center; }
.ops-tile-v { margin-top: 8px; font-size: 16px; font-weight: 600; display: flex; flex-direction: column; }
.ops-tile-v small { font-size: 12px; font-weight: 400; color: var(--ink-faint); }
.ops-tile-note { min-height: 16px; margin: 4px 0 0; font-size: 12px; color: var(--gold-ink); }
.ops-tabs { display: flex; align-items: center; gap: 4px; border-bottom: 1px solid var(--line); }
.ops-tab { border: 0; background: none; font: inherit; font-size: 14px; padding: 8px 12px; color: var(--ink-2); cursor: pointer; border-bottom: 2px solid transparent; margin-bottom: -1px; }
.ops-tab.on { color: var(--ink); font-weight: 600; border-bottom-color: var(--azure); }
.ops-tab small { color: var(--ink-faint); font-weight: 400; }
.ops-kinds { margin-left: auto; display: flex; gap: 4px; }
.ops-kinds button { border: 1px solid var(--line); background: var(--paper); border-radius: 12px; font: inherit; font-size: 12px; padding: 2px 10px; cursor: pointer; color: var(--ink-2); }
.ops-kinds button.on { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
.ops-filter { margin-left: auto; font-size: 12px; color: var(--ink-2); display: flex; gap: 6px; align-items: center; }
.ops-table { flex: 1; min-height: 0; display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 12px; overflow: hidden; background: var(--paper); }
.ops-scroll { flex: 1; min-height: 0; overflow-y: auto; }
.ops-table table { width: 100%; border-collapse: collapse; font-size: 13px; }
.ops-table th { position: sticky; top: 0; z-index: 1; background: var(--paper-2); text-align: left; font-weight: 500; color: var(--ink-faint); font-size: 12px; padding: 8px 12px; border-bottom: 1px solid var(--line); }
.ops-table td { padding: 8px 12px; border-bottom: 1px solid var(--line); vertical-align: middle; }
.ops-table .r { text-align: right; white-space: nowrap; }
.ops-table .nm { font-weight: 550; }
.dim { color: var(--ink-faint); }
.nowrap { white-space: nowrap; }
.ops-tstate { flex: 0 0 auto; display: grid; place-items: center; align-content: start; gap: 6px; padding: 28px 12px; color: var(--ink-faint); font-size: 13px; }
.ops-dot { display: inline-block; width: 7px; height: 7px; border-radius: 50%; margin-right: 6px; background: var(--teal); vertical-align: 1px; }
.ops-dot[data-s='stopped'], .ops-dot[data-s='unknown'] { background: var(--line-2); }
.ops-dot[data-s='pending'], .ops-dot[data-s='warning'] { background: var(--gold); }
.ops-act { border: 1px solid var(--line); background: var(--paper-2); border-radius: 6px; font: inherit; font-size: 12px; padding: 2px 9px; margin-left: 4px; cursor: pointer; color: var(--ink-2); }
.ops-terminal { display: inline-flex; align-items: center; justify-content: center; gap: 5px; box-sizing: border-box; width: 96px; height: 25px; padding: 0 4px; vertical-align: middle; white-space: nowrap; }
.ops-resource-actions .ops-act { vertical-align: middle; }
.ops-terminal-icon { width: 12px; height: 12px; }
.ops-terminal-dot { width: 6px; height: 6px; background: var(--teal-ink); border-radius: 50%; flex: none; }
.ops-terminal-tip { margin: 0; padding: 10px; color: var(--ink-2); font-size: 12px; }
.ops-act:hover { border-color: var(--azure-soft); color: var(--azure-ink); }
.ops-act.danger:hover { border-color: var(--vermilion); color: var(--vermilion); }
.ops-pager { display: flex; align-items: center; padding: 6px 12px; border-top: 1px solid var(--line); font-size: 12px; color: var(--ink-faint); background: var(--paper-2); }
.ops-empty { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; text-align: center; gap: 8px; }
.ops-empty h2 { margin: 0; font-size: 18px; }
.ops-empty p { margin: 0; max-width: 520px; color: var(--ink-2); font-size: 14px; line-height: 1.7; }
.ops-empty-grid { margin-top: 12px; display: grid; grid-template-columns: repeat(auto-fill, minmax(160px, 1fr)); gap: 10px; width: min(880px, 100%); }
.ops-cat { display: flex; flex-direction: column; gap: 4px; text-align: left; padding: 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); font: inherit; cursor: pointer; color: var(--ink); }
.ops-cat:hover { border-color: var(--azure-soft); background: var(--azure-wash); }
.ops-cat span { font-size: 12px; color: var(--ink-faint); }
@media (681px <= width <= 760px) {
  .ops-body { grid-template-columns: 156px minmax(0, 1fr); }
}
@media (max-width: 680px) {
  .ops { padding: 12px 16px; }
  .ops-body { grid-template-columns: 1fr; }
  .ops-rail { flex-direction: row; overflow-x: auto; overflow-y: hidden; }
  .ops-ri { min-width: 150px; }
  .ops-rail-sep, .ops-rail-foot, .ops-ri.off { display: none; }
  .ops-table td:nth-child(4), .ops-table th:nth-child(4), .ops-table td:nth-child(5), .ops-table th:nth-child(5) { display: none; }
}
.ops-pcards { flex: none; margin-top: 12px; }
</style>
