// 运维应用的状态与动作：数据只经 kiteApp 读（概况 / 资源 / 操作记录 / 插件），
// 要打开宿主界面的动作一律 hostOpen；行上的动作发资源自带的 actionCalls，确认卡由宿主画，这里只等结果。
import { computed, inject, reactive, ref, watch, type InjectionKey } from 'vue'
import { KiteAppError, toast, type HostTarget, type KiteApp, type ToolResult } from '../../packages/kite-app-ui/src'
import { HEALTH_KEY, lt, opsConnectionIssue, opsList, opsMoney, opsNeedsYouReason, vaultParams } from './format'
import { locale, setLocale, t, type MessageKey } from './i18n'
import { isBad, isPartial, toSegment, useRegions } from './regions'
import type { OpsCallView, OpsCallsPage, OpsConnection, OpsProvide, OpsResource, OpsResourceActionCall, OpsResources } from '../../src/wire/events'
import type { OpsCatalogEntry, OpsOverview } from '../../src/wire/apps'
import type { PluginView } from '../../src/wire/plugins'

export type Tab = 'resources' | 'activity'
type Query = Record<string, string>

const ERROR_KEYS: Record<string, MessageKey> = {
  ops_call_rejected: 'ops.err.rejected',
  decision_deferred: 'ops.err.deferred',
  ops_call_expired: 'ops.err.callExpired',
  ops_not_allowed: 'ops.err.notAllowed',
  app_busy: 'ops.err.busy',
  app_call_in_progress: 'ops.err.inProgress',
  app_rate_limited: 'ops.err.rateLimited',
  app_unavailable: 'ops.err.unavailable',
  ops_pending_limit: 'ops.err.pendingLimit',
  ops_permission_denied: 'ops.err.permissionDenied',
  ops_upstream_rejected: 'ops.err.upstreamRejected',
  ops_outcome_unknown: 'ops.err.outcomeUnknown',
  ops_needs_presence: 'ops.err.needsPresence',
  ops_needs_you: 'ops.err.needsPresence',
  mcp_vault_unreachable: 'ops.err.vaultUnreachable',
  mcp_credential_gone: 'ops.err.credentialGone',
  server_quote_expired: 'ops.err.quoteExpired',
  server_insufficient_balance: 'ops.err.insufficientBalance',
  server_sold_out: 'ops.err.soldOut',
  server_quota_exceeded: 'ops.err.quotaExceeded',
}
/** 给人看的错误：宿主与工具只回错误码，话由这里按码查，认不得的码说一句通用的。 */
export function errorText(error: unknown, service = '', tool = ''): string {
  if (!(error instanceof KiteAppError)) return t('ops.err.generic', vaultParams())
  const code = (error.data as { toolCode?: string } | undefined)?.toolCode ?? error.code
  // 询价、创建等也会回这个码，只有开机才说「没有发起开机」。
  if (code === 'server_billing_unknown' && /(?:^|_)(?<!preview_)start_server$/.test(tool)) return t('ops.err.startBillingUnknown')
  const { source, message } = error.detail ?? {}
  // 只知道「没收」时，对方说了为什么就照它的原话，并写明是谁说的。
  if (message && (!ERROR_KEYS[code] || code === 'ops_upstream_rejected')) return t('ops.err.said', { who: source === 'plugin' ? service || t('ops.err.service') : t('ops.err.kite'), message })
  return t(ERROR_KEYS[code] ?? 'ops.err.generic', vaultParams())
}
/** 工具自己报了错（isError）：按结果里的码抛成与宿主错误一样的形状。 */
export function failure(result: ToolResult): KiteAppError {
  const text = result.content?.find((part) => part.type === 'text')?.text
  let code = 'mcp_tool_failed'
  const data = result.structuredContent ?? (() => { try { return text ? JSON.parse(text) : undefined } catch { return undefined } })()
  const found = (data as { code?: unknown } | undefined)?.code
  if (typeof found === 'string') code = found
  return new KiteAppError(text ?? 'tool failed', code, -32008, data)
}

const codeOf = (error: unknown) => (error instanceof KiteAppError ? ((error.data as { toolCode?: string } | undefined)?.toolCode ?? error.code) : '')
/** 用户没有允许这个应用这样做（或这个应用的清单还没声明它要用到这项权限）。 */
const unpermitted = (error: unknown) => {
  const code = codeOf(error)
  return code === 'app_permission_required' || code === 'app_not_allowed'
}
type OpsPermission = 'ops_view' | 'ops_act'
const TARGET_PERMISSION: Record<string, OpsPermission> = {
  'ops.connect': 'ops_act', 'ops.policy': 'ops_act', 'server.join': 'ops_act', 'server.release': 'ops_act',
  plugin: 'ops_view', 'plugin.add': 'ops_view', device: 'ops_view', 'server.terminal': 'ops_view',
}
const CORE_TOOL_LABELS: Record<string, MessageKey> = {
  'kite.set_policy': 'ops.act.policy', 'kite.install_plugin': 'ops.act.installPlugin', 'kite.upgrade_plugin': 'ops.act.upgradePlugin',
  'kite.set_plugin_state': 'ops.act.setPluginState', 'kite.uninstall_plugin': 'ops.act.uninstallPlugin',
  'kite.disconnect_plugin': 'ops.act.disconnectPlugin', 'kite.default_plugin': 'ops.act.defaultPlugin',
}
function missingPermission(error: unknown, fallback: OpsPermission): OpsPermission {
  const permission = error instanceof KiteAppError ? (error.data as { permission?: unknown } | undefined)?.permission : undefined
  return permission === 'ops_act' || permission === 'ops_view' ? permission : fallback
}

/** 发给宿主的参数必须是纯数据：界面状态是响应式代理，直接 postMessage 会克隆失败。 */
export const plain = <T>(value: T): T => (value === undefined ? value : (JSON.parse(JSON.stringify(value)) as T))
const clean = <T extends Record<string, unknown>>(o: T): T => Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined && v !== '')) as T

export function useOps(app: KiteApp) {
  const conns = ref<OpsConnection[]>([])
  /** 已连接各家自己的条目（来自装好的插件），不是可连接的目录。 */
  const entries = ref<OpsCatalogEntry[]>([])
  const phase = ref<'loading' | 'ready' | 'failed' | 'denied'>('loading')
  const plugins = ref<PluginView[]>([])
  const busy = ref('')

  const call = <T>(name: string, args: Record<string, unknown> = {}) => app.callJSON<T>(name, clean(args))
  const entryOf = (c: OpsConnection) => entries.value.find((e) => e.id === c.catalogId)
  const provides = (c: OpsConnection, k: OpsProvide) => !!entryOf(c)?.provides.includes(k)
  // 左栏只列提供了标准信息（费用 / 资源 / 操作记录）的服务。
  const shown = computed(() => conns.value.filter((c) => (['billing', 'resources', 'activity'] as OpsProvide[]).some((k) => provides(c, k))))

  const sel = ref('all')
  const cur = computed(() => shown.value.find((c) => c.serviceId === sel.value))
  const reading = computed(() => shown.value.some((c) => c.pending))
  const attention = computed(() => shown.value.filter((c) => !c.pending && c.health !== 'ok'))
  const unbilled = computed(() => shown.value.filter((c) => !c.pending && provides(c, 'billing') && c.billing?.status !== 'ok').map((c) => c.name))
  const totals = computed(() => {
    const m = new Map<string, number>()
    for (const c of shown.value) if (c.billing?.status === 'ok' && c.billing.monthToDate) m.set(c.billing.monthToDate.currency, (m.get(c.billing.monthToDate.currency) ?? 0) + c.billing.monthToDate.amountMinor)
    return [...m].map(([currency, amountMinor]) => opsMoney({ currency, amountMinor }))
  })
  const healthName = (c: OpsConnection) => (c.pending ? t('ops.loading') : t(HEALTH_KEY[c.health]))
  const attentionText = computed(() => opsList(attention.value.map((c) => t('ops.sum.item', { name: c.name, health: locale.value === 'en' ? healthName(c).toLowerCase() : healthName(c) }))))

  // ── 插件：这一家的来源与「连接卡片」 ──
  const pluginOf = (c: OpsConnection) => plugins.value.find((p) => p.serviceId === c.serviceId)
  const curPlugin = computed(() => {
    const p = cur.value && pluginOf(cur.value)
    return p && p.cards.some((k) => k.position === 'ops_connection') ? p : undefined
  })
  /** 第三方 / 本机 / 自建来源的插件：资源行没有操作按钮，只说明由谁提供。读不到来源时按「没有可发的操作」处理。 */
  const thirdParty = (c: OpsConnection | undefined, row: OpsResource) => {
    const source = c && pluginOf(c)?.source
    return !row.actionCalls?.length && source !== 'official' && source !== 'builtin'
  }
  async function loadPlugins() {
    try { plugins.value = (await call<{ plugins?: PluginView[] }>('kite_list_plugins')).plugins ?? [] } catch { plugins.value = [] }
  }
  // 操作记录里的动作与位置：优先用插件目录 / 已装插件自带的中英名，认不出才退回后端标签或通用说法；不显示内部工具名与编号。
  const rawId = /^(?:mcp_|ad_|svc_|prj[-_]|run[-_]|tk_|[0-9a-f]{8}-[0-9a-f]{4}-)/i
  const safeName = (value: string | undefined, a: OpsCallView) => {
    const text = (value ?? '').trim()
    return text && text !== a.serviceId && text !== a.catalogId && !rawId.test(text) ? text : ''
  }
  function callWhat(a: OpsCallView): string {
    const core = CORE_TOOL_LABELS[a.tool]
    if (core) return t(core)
    const plugin = plugins.value.find((p) => p.serviceId === a.serviceId)
    const entry = entries.value.find((e) => e.id === (a.catalogId || plugin?.name))
    const fromEntry = entry?.tools?.find((x) => x.name === a.tool)
    if (fromEntry?.label && (fromEntry.label.zh || fromEntry.label.en)) return lt(fromEntry.label)
    const fromPlugin = plugin?.permissions?.tools?.find((x) => x.name === a.tool || (!!plugin.toolPrefix && x.name === `${plugin.toolPrefix}_${a.tool}`))
    if (fromPlugin?.label && (fromPlugin.label.zh || fromPlugin.label.en)) return lt(fromPlugin.label)
    const backend = (a.toolLabel ?? '').trim()
    if (backend && backend !== '运维操作' && backend !== 'Ops action') return backend
    return t('ops.act.generic')
  }
  function callWhere(a: OpsCallView): string {
    const plugin = plugins.value.find((p) => p.serviceId === a.serviceId)
    const entry = entries.value.find((e) => e.id === (a.catalogId || plugin?.name))
    const service = safeName(lt(plugin?.displayName) || lt(entry?.name) || a.serviceName, a)
    const action = (a.who.actionName ?? '').trim()
    if (action && service) return `${action} · ${service}`
    if (action) return action
    if (service) return service
    return a.who.kind === 'me' ? t('ops.where.web') : t('ops.where.unknown')
  }

  // ── 下半：资源 / 操作记录 ──
  const tab = ref<Tab>('resources')
  const kindFilter = ref('')
  const memberFilter = ref('')
  const calls = ref<OpsCallView[]>([])
  const callsNext = ref('')
  const callsMore = ref(false)
  const callsFailed = ref(false)
  const isTeam = computed(() => shown.value.some((c) => c.scope !== 'user'))
  const members = computed(() => [...new Set(calls.value.filter((a) => a.who.kind === 'member').map((a) => a.who.name))])
  const kindLabel = (k: string) => (['server', 'disk', 'snapshot', 'ip', 'security_group', 'vpc', 'domain', 'dns_record', 'mail_domain', 'runner'].includes(k) ? t(`ops.kind.${k}` as MessageKey) : k)
  /** 从没拿到过、或有一种没读到时是「—」，读到 0 条才是 0。 */
  const resourceTotal = (r: OpsResources | undefined) => (!r || r.kinds?.some((kind) => kind.status === 'unreachable') ? '—' : r.total)
  const region = useRegions({ call, kindFilter, kindLabel, serviceId: () => cur.value?.serviceId ?? '', shut: (e) => shut(e), onDefault: (page) => readDefault(page) })
  const resRows = region.rows
  const resKinds = computed(() => region.segments.value[0]?.kinds ?? [])
  const resStatus = computed(() => region.segments.value[0]?.status)
  /** 从没拿到过资源结果（如还没选凭据）：不能说成「没有资源」或 0 条。 */
  const resUnread = computed(() => !!cur.value && !cur.value.pending && !cur.value.resources && !region.segments.value.length)
  const resourceCounts = computed(() => resKinds.value.map((item) => {
    if (item.status === 'not_activated') return t('ops.res.snapshotNotActivated')
    const kind = kindLabel(item.kind)
    return item.status === 'unreachable' ? t('ops.res.kindUnavailable', { kind }) : t('ops.res.kindCount', { kind, n: item.count ?? 0 })
  }).join(' · '))
  const tileResources = (c: OpsConnection) => region.tile(c.serviceId, c.resources) ?? t('ops.tile.resources', { n: resourceTotal(c.resources) })
  const showResources = computed(() => tab.value === 'resources' && sel.value !== 'all' && !!cur.value)
  const hasMore = computed(() => (showResources.value ? region.hasMore.value : !!callsNext.value))
  const loadingMore = computed(() => (showResources.value ? !!region.working.value : callsMore.value))
  const tableFailed = computed(() => (showResources.value ? region.failed.value : callsFailed.value))
  const rowCount = computed(() => (showResources.value ? region.total.value : calls.value.length))

  let callsSeq = 0
  async function readCalls(reset = true) {
    const mine = ++callsSeq
    callsFailed.value = false
    try {
      const page = await call<OpsCallsPage>('kite_list_ops_calls', { serviceId: sel.value === 'all' ? '' : sel.value, member: memberFilter.value, cursor: reset ? '' : callsNext.value })
      if (mine !== callsSeq) return
      calls.value = reset ? page.calls : [...calls.value, ...page.calls]
      callsNext.value = page.next ?? ''
    } catch (e) {
      if (mine === callsSeq && !shut(e)) callsFailed.value = true
    }
  }
  const refreshTable = () => (showResources.value ? region.readFirst() : readCalls())
  async function more() {
    if (showResources.value) return region.more()
    if (callsMore.value || !hasMore.value) return
    callsMore.value = true
    await readCalls(false)
    callsMore.value = false
  }
  function choose(id: string, remember = true) {
    sel.value = id
    kindFilter.value = ''
    memberFilter.value = ''
    const c = shown.value.find((x) => x.serviceId === id)
    tab.value = c && provides(c, 'resources') ? 'resources' : 'activity'
    region.seed(c?.resources)
    callsFailed.value = false
    if (tab.value === 'activity') void refreshTable()
    if (remember) void app.saveState({ service: id }).catch(() => {})
  }
  function pickTab(next: Tab) {
    tab.value = next
    if (next === 'activity') void refreshTable()
  }
  function pickKind(k: string) {
    kindFilter.value = k
    void refreshTable()
  }
  watch(memberFilter, () => void refreshTable())
  watch(shown, (list) => {
    if (sel.value !== 'all' && !list.some((c) => c.serviceId === sel.value)) { sel.value = 'all'; region.seed(undefined) }
  })

  // ── 概况 ──
  // 先列出名称，各家各读各的：谁先回谁先显示，一家慢或读不到只影响它自己那一行。
  let loadSeq = 0
  /** 查看没有被允许（或刚被收回）：已读到的内容收起来，换成去允许的入口。 */
  function shut(e: unknown): boolean {
    if (!unpermitted(e)) return false
    loadSeq++
    conns.value = []
    phase.value = 'denied'
    return true
  }
  async function readOne(serviceId: string, refresh: boolean, mine: number) {
    let next: OpsConnection | undefined
    const token = region.mark()
    try {
      next = (await call<OpsOverview>('kite_get_ops_overview', { serviceId, refresh: refresh || undefined })).connections?.find((c) => c.serviceId === serviceId)
    } catch { /* 下面按这一家读不到处理 */ }
    if (mine !== loadSeq) return
    conns.value = conns.value.map((c) => (c.serviceId === serviceId ? next ?? { ...c, pending: false, health: 'unreachable' as const, healthCode: undefined } : c))
    if (sel.value === serviceId && !kindFilter.value) region.backfill(cur.value?.resources, token)
  }
  /** own：只等这一家读完（改权限、资源操作）；listedNow：名称一列出来就调。 */
  async function load(refresh = false, connectedCatalog?: string, own?: string, listedNow?: () => void) {
    const mine = ++loadSeq
    // 已经读出来的各段不收回：只有还没有内容，或这次列出时就带着结果，才换默认地域那一段。
    const settle = (listed: OpsConnection[] = []) => {
      if (!showResources.value) void refreshTable()
      if (cur.value && !kindFilter.value && (!region.segments.value.length || listed.some((c) => c.serviceId === sel.value && !c.pending))) region.backfill(cur.value?.resources)
    }
    try {
      const view = await call<OpsOverview>('kite_get_ops_overview', { probe: false, refresh: refresh || undefined })
      if (mine !== loadSeq) return
      const listed = view.connections ?? []
      // 重读时先留着上次读到的状态、费用、资源；名称与权限以这次列出的为准。
      conns.value = listed.map((c) => {
        const old = c.pending ? conns.value.find((x) => x.serviceId === c.serviceId && !x.pending) : undefined
        return old ? { ...old, name: c.name, policy: c.policy, writeMode: c.writeMode, policyEditable: c.policyEditable } : c
      })
      entries.value = view.entries ?? []
      phase.value = 'ready'
      settle(listed)
      const reads = new Map(listed.filter((c) => c.pending).map((c) => [c.serviceId, readOne(c.serviceId, refresh, mine)]))
      listedNow?.()
      await (own ? reads.get(own) : Promise.all(reads.values()))
    } catch (e) {
      if (mine !== loadSeq || shut(e)) return
      // 上一轮在路上的结果会被丢掉，还没读到的行按没读到算。
      conns.value = conns.value.map((c) => (c.pending ? { ...c, pending: false, health: 'unreachable' as const, healthCode: undefined } : c))
      if (phase.value !== 'ready') phase.value = 'failed'
      else settle()
    }
    if (connectedCatalog && conns.value.some((c) => c.catalogId === connectedCatalog && (c.resources?.status === 'unreachable' || c.resources?.status === 'permission_denied'))) {
      toast(t('ops.line.boundResourcesUnavailable'))
    }
  }

  // ── 宿主界面 ──
  function showMissingPermission(permission: OpsPermission) {
    toast(t(permission === 'ops_act' ? 'ops.err.missingOpsAct' : 'ops.err.missingOpsView'), {
      tone: 'bad', duration: 8000, action: { label: t('ops.err.changePermission'), run: () => void allow() },
    })
  }
  async function hostOpen(target: HostTarget, params?: Record<string, unknown>): Promise<boolean> {
    try {
      return (await app.hostOpen(target, params ? clean(params) : undefined)).changed
    } catch (e) {
      if (target === 'app.permissions') toast(errorText(e), { tone: 'bad' })
      else await refused(e, undefined, false, TARGET_PERMISSION[target] ?? 'ops_view')
      return false
    }
  }
  /** 打开这个应用的权限；改了就从头读。 */
  async function allow() {
    if (!(await hostOpen('app.permissions'))) return
    void loadPlugins()
    await load(false, undefined, undefined, () => void take())
  }
  /** 没做成：应用还没被允许时说清缺哪项权限并给直达「改权限」的入口，其余说原因。acted：被这家的权限挡住时，云鸢已经提示并给了「改权限」，不再说一遍。 */
  async function refused(e: unknown, service?: string, acted = false, fallback: OpsPermission = 'ops_view', tool = '') {
    if (unpermitted(e)) showMissingPermission(missingPermission(e, fallback))
    else if (!acted || codeOf(e) !== 'ops_not_allowed') toast(errorText(e, service, tool), { tone: 'bad' })
  }
  /** 凭据可能换过：旧凭据读到的内容全部收起，回到默认地域等新结果。没指明是哪一家时（弹框里能改成换别家的凭据），各家都算。 */
  function forget({ catalogId, replaceServiceId }: { catalogId?: string; replaceServiceId?: string }) {
    const hit = (c: OpsConnection) => (replaceServiceId ? c.serviceId === replaceServiceId : !catalogId || c.catalogId === catalogId)
    if (cur.value && hit(cur.value)) { kindFilter.value = ''; region.seed(undefined) }
    conns.value = conns.value.map((c) => (hit(c) ? { ...c, pending: true, billing: undefined, resources: undefined } : c))
  }
  /** 添加服务 / 连接 / 换凭据：宿主弹框走完后有改动就重读。 */
  async function connect(params: { catalogId?: string; replaceServiceId?: string; card?: string } = {}) {
    if (!(await hostOpen('ops.connect', params))) return
    forget(params)
    await load(true, params.catalogId ?? conns.value.find((c) => c.serviceId === params.replaceServiceId)?.catalogId)
    if (params.card) toast(t('ops.add.toast.askerTold'))
  }
  /** 去插件设置；focus=egress 时直接打开它的「从哪里访问」。 */
  async function settings(c: OpsConnection, focus?: 'egress') {
    const plugin = pluginOf(c)
    if (!plugin) { toast(t('ops.err.noPlugin'), { tone: 'bad' }); return }
    await hostOpen('plugin', { installId: plugin.installId, ...(focus ? { focus } : {}) })
  }
  const changeCredential = (c: OpsConnection) => (c.scope === 'user' ? connect({ replaceServiceId: c.serviceId }) : settings(c))

  async function testConnection(c: OpsConnection, quiet = false) {
    const token = region.mark()
    try {
      const view = await call<OpsConnection>('kite_test_ops_connection', { serviceId: c.serviceId })
      conns.value = conns.value.map((x) => (x.serviceId === c.serviceId ? { ...x, ...view, healthCode: view.healthCode, expiresAt: view.expiresAt, egress: view.egress } : x))
      // 没带资源（如还是取不到凭据）就不动表格。
      if (view.resources && sel.value === c.serviceId && !kindFilter.value) region.backfill(view.resources, token)
      if (!quiet) toast(view.health === 'ok' ? t('ops.test.ok', { name: c.name }) : t('ops.test.still', { name: c.name }))
    } catch (e) {
      if (!quiet) await refused(e, c.name, false, 'ops_act')
    }
  }
  const resourcesDown = (c: OpsConnection) => c.health === 'partial' && (c.resources?.status === 'unreachable' || c.resources?.status === 'permission_denied')
  /** 默认地域重读全了：概况里的资源换成新的；提示是资源没读到引起的才消失，账单也读不到时改按账单说。 */
  function readDefault(page: OpsResources) {
    const c = cur.value
    if (!c) return
    const denied = c.billing?.status === 'permission_denied'
    const health = resourcesDown(c) ? { health: denied || c.billing?.status === 'unreachable' ? 'partial' as const : 'ok' as const, healthCode: denied ? 'ops_permission_denied' : undefined } : {}
    // 单读一个地域的返回不带「还有哪些地域」，沿用概况里的，换走再回来入口还在。
    const { otherRegions, regionsLeft, kindOptions } = c.resources ?? {}
    conns.value = conns.value.map((x) => (x.serviceId === c.serviceId ? { ...x, resources: { otherRegions, regionsLeft, kindOptions, ...page }, ...health } : x))
  }
  async function retryResources(c: OpsConnection) {
    if (busy.value) return
    busy.value = 'retry'
    const mine = loadSeq
    const unread = (why: unknown) => {
      if (typeof why !== 'string') void refused(why, c.name)
      else toast(t(why === 'permission_denied' ? 'ops.line.resourcePermission' : 'ops.line.resourcesUnavailable'), { tone: 'bad' })
    }
    try {
      const id = region.segments.value[0]?.id
      if (!kindFilter.value) return await region.rebuild([id ?? ''], unread)
      const page = await call<OpsResources>('kite_list_ops_resources', { serviceId: c.serviceId, region: id })
      // 期间整体重读过（如换了凭据）：那一次的结果更新，这一份不用。
      if (cur.value?.serviceId !== c.serviceId || mine !== loadSeq) return
      const got = toSegment(page)
      if (isBad(got)) unread(got.status)
      else readDefault(page)
    } catch (e) {
      unread(e)
    } finally {
      busy.value = ''
    }
  }

  // 健康说明占「账号信息」那一行原位：正常时是账号信息，有问题时换成问题与处理入口。
  const days = (iso?: string) => (iso ? Math.max(0, Math.ceil((Date.parse(iso) - Date.now()) / 86400000)) : 0)
  const needsYouLine: Record<string, MessageKey> = {
    sync: 'ops.line.needsYou.sync', escrow: 'ops.line.needsYou.escrow', approval: 'ops.line.needsYou.approval',
    aiAccess: 'ops.line.needsYou.aiAccess', connect: 'ops.line.needsYou.connect', '': 'ops.line.needsYou',
  }
  const healthLine = computed(() => {
    const c = cur.value
    if (!c || c.pending || c.health === 'ok') return null
    if (c.resources && resourcesDown(c)) {
      return { msg: t(isPartial(toSegment(c.resources)) ? 'ops.line.resourcesPartial' : c.resources.status === 'permission_denied' ? 'ops.line.resourcePermission' : 'ops.line.resourcesUnavailable'), action: t('ops.line.retry'), run: () => void retryResources(c) }
    }
    if (c.health === 'partial' && c.billing?.status === 'unreachable') return { msg: t('ops.tile.costDown'), action: t('ops.line.retry'), run: () => void load(true, undefined, c.serviceId) }
    const name = c.name
    const text: Record<string, [string, string, () => void]> = {
      partial: [t('ops.line.partial'), t('ops.line.changeCredential'), () => void settings(c)],
      credential_expiring: [t('ops.line.expiring', { n: days(c.expiresAt) }), t('ops.line.updateCredential'), () => void settings(c)],
      balance_low: [t('ops.line.lowBalance', { amount: opsMoney(c.billing?.balance) }), '', () => {}],
      auth_failed: [t('ops.line.authFailed'), t('ops.line.changeCredential'), () => void changeCredential(c)],
      needs_binding: [t('ops.line.needsBinding', { name }), t('ops.line.chooseCredential'), () => void connect({ catalogId: c.catalogId })],
      credentialUnusable: [t('ops.line.credentialUnusable', { name, ...vaultParams() }), t('ops.add.changeCredential'), () => void changeCredential(c)],
      needsYou: [t(needsYouLine[opsNeedsYouReason(c.healthCode)], vaultParams()), t('ops.action.reconfirm'), () => void changeCredential(c)],
      disabled: [t('ops.line.disabled'), t('ops.line.enable'), () => void settings(c)],
      egressOffline: [t('ops.line.egressOffline', { name, machine: c.egress?.machineName ?? '' }), t('ops.line.useAnother'), () => void settings(c, 'egress')],
      vaultUnreachable: [t('ops.line.vaultUnreachable', { name, ...vaultParams() }), t('ops.line.retry'), () => void testConnection(c)],
      noResponse: [t('ops.line.noResponse', { name }), t('ops.line.retry'), () => void testConnection(c)],
    }
    const [msg, action, run] = text[opsConnectionIssue(c.health, c.healthCode)] ?? ['', '', () => {}]
    return { msg, action, run }
  })
  const accountLine = (c: OpsConnection) => c.pending ? t('ops.loading') : [c.account, c.scope === 'user' ? t('ops.scope.user') : t('ops.scope.team'), c.egress ? t('ops.via', { name: c.egress.machineName }) : t('ops.viaKite')].filter(Boolean).join(' · ')

  /** 改「允许智能体做什么」：弹框与保存都在云鸢里，改了只重读这一家。 */
  async function policy(c: OpsConnection) {
    if (await hostOpen('ops.policy', { serviceId: c.serviceId })) await load(false, undefined, c.serviceId)
  }

  // ── 行上的动作 ──
  /** 动过一行之后：重读这一家的概况，再重读这一行所在的地域；其他地域不动。看着「操作记录」时也读，切回来就是新的。 */
  async function reread(row: OpsResource, id: string | undefined) {
    await load(true, undefined, id)
    if (id && cur.value?.serviceId === id) await region.rebuildRow(row)
  }
  async function runAction(row: OpsResource, a: OpsResourceActionCall) {
    if (busy.value) return
    busy.value = `${row.id}/${a.action}`
    const id = cur.value?.serviceId
    try {
      const result = await app.callTool(a.tool, plain(a.arguments))
      if (result.isError) throw failure(result)
      toast(t('ops.act.sent', { act: a.label, name: row.name }))
      await reread(row, id)
    } catch (e) {
      await refused(e, cur.value?.name, true, 'ops_act', a.tool)
    } finally {
      busy.value = ''
    }
  }
  const terminalTarget = (row: OpsResource) => {
    const terminal = row.terminal
    return terminal?.serverId ? { serverId: terminal.serverId, name: terminal.name || row.name, kind: terminal.kind ?? 'ssh' } : undefined
  }
  const canTerminal = (row: OpsResource) => (row.terminal?.state === 'ready' && !!row.terminal.serverId) || (row.terminal?.state === 'not_joined' && !!row.terminal.joinable)
  async function openTerminal(row: OpsResource) {
    const id = cur.value?.serviceId
    const target = terminalTarget(row)
    if (row.terminal?.state === 'ready' && target) {
      await hostOpen('server.terminal', target)
    } else if (row.terminal?.state === 'not_joined' && row.terminal.joinable) {
      if (await hostOpen('server.join', { serverId: row.terminal.serverId, name: row.name, address: row.terminal.address })) await reread(row, id)
    }
  }
  const canOpenDevice = (row: OpsResource) => row.actions.includes('open_device') && !!row.deviceId
  const openDevice = (row: OpsResource) => hostOpen('device', { machineId: row.deviceId })
  const canRelease = (row: OpsResource) => row.actions.includes('release') && !!row.deviceId
  async function release(row: OpsResource) {
    const id = cur.value?.serviceId
    if (await hostOpen('server.release', { serverId: row.deviceId, name: row.name })) await reread(row, id)
  }
  // 终端会话数：宿主随上下文给每台服务器开着几个会话（只有自带应用拿得到）
  const terminals = ref<Record<string, number>>({})
  const readTerminals = (ctx: { [key: string]: unknown }) => { terminals.value = (ctx['com.lumenlan.kite/terminals'] as Record<string, number> | undefined) ?? {} }
  const terminalCount = (row: OpsResource) => (row.terminal?.serverId ? terminals.value[row.terminal.serverId] ?? 0 : 0)
  const terminalLabel = (row: OpsResource) => {
    if (row.terminal?.state !== 'ready') return t('terminal.join')
    const n = terminalCount(row)
    return n ? t(n === 1 ? 'terminal.sessions.one' : 'terminal.sessions', { n }) : t('terminal.label')
  }
  // 打不开终端的原因：一条浮在页面上的提示（不占位），几秒后自己消失
  const tip = ref('')
  let tipTimer: ReturnType<typeof setTimeout> | undefined
  function showTip(message: string) {
    tip.value = message
    clearTimeout(tipTimer)
    tipTimer = setTimeout(() => { tip.value = '' }, 5000)
  }
  function linkUnavailable(row: OpsResource) {
    const terminal = row.terminal
    const reasons: Record<string, MessageKey> = {
      not_joined: terminal?.joinable ? 'terminal.notJoined.joinable' : 'terminal.notJoined',
      joining: 'terminal.joining',
      needs_fix: terminal?.kind === 'host' ? 'terminal.noHostAccess' : 'terminal.needsFix',
      stopped: 'terminal.stopped',
    }
    showTip(t(reasons[terminal?.state ?? ''] ?? 'terminal.linkFailed'))
  }

  // ── 地址承接：读一次、先从地址里抹掉，再做事 ──
  let pending: { path: string; query: Query } | null = null
  const INTAKE = ['service', 'tab', 'connect', 'card', 'terminal', 'server', 'kind']
  const until = (ready: () => boolean) => new Promise<void>((resolve) => {
    if (ready()) return resolve()
    const stop = watch(ready, (ok) => { if (ok) { stop(); resolve() } })
  })
  async function take() {
    const route = pending
    if (!route || phase.value !== 'ready') return
    pending = null
    const q = route.query
    if (!INTAKE.some((k) => q[k])) return
    const rest = Object.fromEntries(Object.entries(q).filter(([k]) => !INTAKE.includes(k)))
    void app.navigate({ path: route.path, query: rest, replace: true }).catch(() => {})
    if (q.service && shown.value.some((c) => c.serviceId === q.service)) choose(q.service)
    if (q.tab === 'calls') pickTab('activity')
    else if (q.tab === 'resources' && cur.value && provides(cur.value, 'resources')) pickTab('resources')
    // 这两样要看那一家的状态和资源行，只等用得上的那一家。
    if (q.connect) {
      await until(() => !conns.value.some((c) => c.catalogId === q.connect && c.scope === 'user' && c.pending))
      await routeConnect(q.connect, q.card ?? '')
    }
    if (q.terminal === 'open' && q.server) {
      const chosen = sel.value
      await until(() => !reading.value || shown.value.some((c) => c.resources?.rows?.some((r) => r.terminal?.serverId === q.server)))
      await terminalLink(q.server, sel.value === chosen, q.kind)
    }
  }
  // 从「等你决定」里的「去连接」卡过来：这家还没有连接 → 开连接弹框；已有但没连好 → 换原连接的凭据；已连好 → 说一句并试连一次。
  async function routeConnect(catalogId: string, card: string) {
    const mine = conns.value.find((c) => c.catalogId === catalogId && c.scope === 'user')
    if (!mine) await connect({ catalogId, card })
    else if (mine.health !== 'ok') await connect({ catalogId, replaceServiceId: mine.serviceId, card })
    else {
      toast(t('ops.toast.alreadyConnected', { name: mine.name }))
      void testConnection(mine, true)
    }
  }
  /** mayChoose：等待期间用户没换过选中项，才替用户选到那台服务器所在的一家。 */
  async function terminalLink(serverId: string, mayChoose: boolean, kind?: string) {
    const find = (rows: OpsResource[] | undefined) => rows?.find((r) => r.terminal?.serverId === serverId)
    let row = find(resRows.value)
    if (!row) {
      const c = shown.value.find((x) => find(x.resources?.rows))
      if (c) {
        if (mayChoose) choose(c.serviceId)
        row = find(c.resources?.rows)
      }
    }
    if (row?.terminal?.state === 'ready' && terminalTarget(row)) await openTerminal(row)
    else if (row) linkUnavailable(row)
    // 这一行还没读到：链接写明了类型就直接打开，结果由终端面板说；没写的只提示，不替用户去查其他地域。
    else if (kind === 'ssh' || kind === 'host') await hostOpen('server.terminal', { serverId, kind })
    else showTip(t('terminal.findFirst'))
  }

  async function start() {
    const init = await app.ready.catch(() => undefined)
    if (!init) { phase.value = 'failed'; return }
    setLocale(app.locale)
    readTerminals(app.hostContext)
    app.onHostContext((ctx) => { setLocale(ctx.locale); readTerminals(ctx) })
    app.onRoute((route) => { pending = route; void take() })
    pending = app.route
    void loadPlugins()
    // 名称一列出来页面就能点了：记住的选中项和地址参数这时就接上，不等读完再改用户的选择。
    await load(false, undefined, undefined, () => {
      const remembered = (init.viewState as { service?: string } | null)?.service
      if (remembered && shown.value.some((c) => c.serviceId === remembered)) choose(remembered, false)
      void take()
    })
    void take() // 第一次读取被后一次顶掉时上面不会走到；处理过的参数不会再处理
  }

  return reactive({
    conns, phase, busy, shown, sel, cur, attention, unbilled, reading, totals, healthName, attentionText,
    curPlugin, thirdParty, entryOf, provides, tab, kindFilter, memberFilter, region, resRows, resKinds, resStatus, resUnread, calls, loadingMore, tableFailed,
    isTeam, members, kindLabel, resourceTotal, tileResources, resourceCounts, showResources, hasMore, rowCount,
    healthLine, accountLine, callWhat, callWhere,
    start, load, choose, pickTab, pickKind, refreshTable, more, allow, refused, connect, settings, policy, runAction, canTerminal, openTerminal, canOpenDevice, openDevice, canRelease, release,
    terminalCount, terminalLabel, tip,
  })
}

export type Ops = ReturnType<typeof useOps>
export const OPS_KEY: InjectionKey<Ops> = Symbol('ops')
export function useOpsState(): Ops {
  const ops = inject(OPS_KEY)
  if (!ops) throw new Error('ops state missing')
  return ops
}
