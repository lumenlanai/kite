// kite/host.open：应用请宿主打开宿主自己的界面。这里只开界面，不替用户执行；谁能用哪个目标、能带哪些参数都在 TARGETS 一处。
// 凭据、确认、报价都在宿主自己的弹框里完成，应用看不到。弹框关上之后才回包，回包里只有「有没有改动」，应用据此重读。
// 打开对话、会话、待决事项、会话文件时立即回包，不等查找：有没有这个对象不告诉应用，从内容和快慢都看不出来。
import { onScopeDispose, shallowRef, type Ref } from 'vue'
import type { RouteLocationRaw } from 'vue-router'
import { pluginsLink } from '../components/plugins/pluginsLink'
import { opsApi } from '../api/ops'
import { pluginsApi, type PluginView } from '../api/plugins'
import { AppApiError, appsApi } from '../api/apps'
import { flowsApi } from '../api/flows'
import { readDoc } from '../api/actionDossier'
import type { ActionFilePreview } from '../api/actionFilePreview'
import { getTaskRecord } from '../api/tasks'
import { toast, toastError, toastSuccess } from '../composables/useToast'
import { isDebugConnectionError, listDebugTunnels, reenterDebugTunnel, type DebugTunnel } from '../api/debugTunnels'
import { copyText } from '../util/clipboard'
import { useContainersStore } from '../stores/containers'
import { t } from '../i18n'
import { useAppsStore } from '../stores/apps'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { useDecisionsStore } from '../stores/decisions'
import { useTerminalDockStore } from '../stores/terminalDock'
import type { OpsCredentialRef } from '../api/mcpServices'
import { APP_ERROR_CODES } from '../wire/apps'
import type { OpsConnection, OpsRisk } from '../wire/events'
import type { FlowRun } from '../wire/flows'
import { lt, RISK_KEY } from '../util/opsFormat'
import { flowCardIdOf } from '../util/flowCard'
import { isHostReservedQuery } from '../router/hostQuery'
import { cleanSubpath } from './appBridge'
import type { PluginAppPermission } from '../wire/plugins'
import { codeList, linkOptions, linksKey, ownSession, plainText, type LinkOption } from './appLinks'

/** 宿主弹框的当前状态；同一时刻只开一个。 */
export type HostDialog =
  | { kind: 'connect'; catalogId: string; replacement?: OpsConnection; credential?: OpsCredentialRef; done: (changed: boolean) => void }
  | { kind: 'join'; serverId: string; name: string; address: string; done: (changed: boolean) => void }
  | { kind: 'release'; serverId: string; name: string; done: (changed: boolean) => void }
  | { kind: 'policy'; installId: string; done: (changed: boolean) => void }
  | { kind: 'grant'; runId: string; done: (changed: boolean) => void }
  | { kind: 'settle'; run: FlowRun; done: (changed: boolean) => void }
  | { kind: 'permissions'; installId: string; done: (changed: boolean) => void }
  | { kind: 'file'; file: ActionFilePreview; done: (changed: boolean) => void }
  | { kind: 'start'; app: string; prefill: string; started: (sessionId: string) => void; done: (changed: boolean) => void }
  | { kind: 'compose'; machineId?: string; started: (sessionId: string) => void; done: (changed: boolean) => void }
  | { kind: 'page'; title: string; go: () => void; done: (changed: boolean) => void }
  | { kind: 'debug'; machineId: string; port?: number; done: (changed: boolean) => void }
  | { kind: 'power'; containerId: string; name: string; done: (changed: boolean) => void }
  | { kind: 'link'; installId: string; key: string; options: LinkOption[]; cover: string; done: (changed: boolean) => void }

/** 每个目标能带的参数；needs 是用户得先允许给这个应用的权限，与应用从哪里来无关。表里没有的目标、没列出的参数一律拒绝；ignore 的多带了也照开，带来的一概不看；strict 的连安装编号也不许带。needs 写几项的，允许其中一项就行。 */
type Permission = PluginAppPermission['id']
const TARGETS = new Map<string, { params: string[]; needs?: Permission | Permission[]; ignore?: boolean; strict?: boolean }>(Object.entries({
  plugin: { params: ['installId', 'focus'], needs: 'ops_view' },
  device: { params: ['machineId'], needs: ['ops_view', 'container_manage'] },
  'plugin.add': { params: [], needs: 'ops_view' },
  'ops.connect': { params: ['catalogId', 'replaceServiceId', 'credentialId', 'card'], needs: 'ops_act' },
  'ops.policy': { params: ['serviceId'], needs: 'ops_act' },
  'server.terminal': { params: ['serverId', 'name', 'kind'], needs: 'ops_view' },
  'server.join': { params: ['serverId', 'name', 'address'], needs: 'ops_act' },
  'server.release': { params: ['serverId', 'name'], needs: 'ops_act' },
  session: { params: ['sessionId', 'place'] },
  action: { params: ['actionId'] },
  decision: { params: ['decisionId'] },
  'action.file': { params: ['actionId', 'path', 'version'] },
  'session.new': { params: ['prefill', 'key', 'role', 'covers'] },
  'link.pick': { params: ['key', 'options', 'cover'] },
  'flow.card': { params: ['runId'], strict: true },
  'flow.grant': { params: ['runId'], strict: true },
  'flow.settle': { params: ['runId'], strict: true },
  'debug.open': { params: ['id', 'path'], needs: 'debug_manage', strict: true },
  'debug.new': { params: ['machineId', 'port'], needs: 'debug_manage', strict: true },
  'debug.copy': { params: ['id'], needs: 'debug_manage', strict: true },
  'container.new': { params: [], needs: 'container_manage', strict: true },
  'container.start': { params: ['id'], needs: 'container_manage', strict: true },
  'action.new': { params: [], needs: 'action_manage', strict: true },
  'action.upload': { params: ['actionId', 'dir'], needs: 'action_files_manage', strict: true },
  'app.permissions': { params: [], ignore: true },
  'app.open': { params: ['app', 'path', 'query'], strict: true },
}))
// 运维权限弹框用到的服务（多为没有界面的运维插件）不在应用缓存里：按 serviceId / installId 单条查询后放这里，
// 与 appsStore 完全独立；同一项再打开时直接命中，不重复查，也不依赖应用列表拉过没有。
// 缓存按当前账号隔离，换号/登出/策略变更或卸载时清空；在途结果若跨账号或已被清掉则绝不回写。
const opsPlugins = new Map<string, PluginView>()
const opsRequests = new Map<string, Promise<PluginView | undefined>>()
let opsOwner = ''
let opsGeneration = 0
function currentOpsOwner(): string {
  try { return useAuthStore().user?.id ?? '' } catch { return '' }
}
function syncOpsOwner(): string {
  const owner = currentOpsOwner()
  if (owner !== opsOwner) {
    opsOwner = owner
    opsGeneration++
    opsPlugins.clear()
    opsRequests.clear()
  }
  return owner
}
/** 清空独立运维插件缓存（换号、登出、策略变更、卸载时调用）。 */
export function clearOpsPluginCache(): void {
  opsOwner = currentOpsOwner()
  opsGeneration++
  opsPlugins.clear()
  opsRequests.clear()
}
export function cachedOpsPlugin(id: string): PluginView | undefined {
  syncOpsOwner()
  return opsPlugins.get(id)
}
function rememberOpsPlugin(p: PluginView): PluginView {
  syncOpsOwner()
  opsPlugins.set(p.installId, p)
  if (p.serviceId) opsPlugins.set(p.serviceId, p)
  return p
}
/** fresh：不认缓存，向服务端重读（改权限之前）。 */
export async function lookupOpsPlugin(id: string, fresh = false): Promise<PluginView | undefined> {
  const owner = syncOpsOwner()
  const hit = opsPlugins.get(id)
  if (hit && !fresh) return hit
  const key = `${owner}\u0000${id}`
  const generation = opsGeneration
  let request = opsRequests.get(key)
  if (!request) {
    request = pluginsApi.get(id).then(
      (p) => {
        if (currentOpsOwner() === owner && opsGeneration === generation) rememberOpsPlugin(p)
        return p
      },
      () => undefined,
    ).finally(() => { if (opsRequests.get(key) === request) opsRequests.delete(key) })
    opsRequests.set(key, request)
  }
  const found = await request
  if (currentOpsOwner() !== owner) return undefined
  return found
}

const MAX_PREFILL = 20_000
const MAX_OPEN_TEXT = 512
const MAX_OPEN_QUERY = 8
const MAX_DIR = 255
const MAX_PAGE_PATH = 1024

interface HostApp { installId: string; name: string; title: string; /** 清单里列出的、能打开的其它应用 */ canOpen: string[] }
interface HostOpenDeps {
  push: (to: RouteLocationRaw) => void
  here: () => { path: string; query: Record<string, string> }
  /** 当前打开的应用：关联写到谁名下只看这里，应用在参数里写的安装编号不算数。 */
  app: () => HostApp | undefined
}

const str = (v: unknown) => (typeof v === 'string' ? v : '')

/** 要打开的应用里的地址；不合要求返回 null，宿主保留的参数去掉。 */
function placeIn(path: unknown, query: unknown): { path: string; query: Record<string, string> } | null {
  if (typeof path !== 'string' || path.length > MAX_OPEN_TEXT || !cleanSubpath(path)) return null
  if (typeof query !== 'object' || query === null || Array.isArray(query)) return null
  const all = Object.entries(query as Record<string, unknown>)
  if (all.length > MAX_OPEN_QUERY || all.some(([, v]) => typeof v !== 'string' || v.length > MAX_OPEN_TEXT)) return null
  return { path: path === '/' ? '' : path, query: Object.fromEntries(all.filter(([k]) => !isHostReservedQuery(k))) as Record<string, string> }
}

/** 调试页里的地址：只认站内路径，不合要求返回 null。服务端还会再核一次。 */
function safePagePath(path: unknown): string | null {
  if (typeof path !== 'string' || path.length > MAX_PAGE_PATH || !path.startsWith('/')) return null
  if (path.includes('//') || /[\\\u0000-\u0020\u007f]/.test(path)) return null
  return path.split(/[?#]/)[0]!.split('/').includes('..') ? null : path
}

/** 刚领到的进入地址能不能打开：只认 https；http 只在服务端说明这是部署自己的端口池时才行。path 换掉要进的那一页。 */
function enterAddress(tunnel: DebugTunnel, path = ''): string | null {
  let url: URL
  try { url = new URL(tunnel.enterUrl ?? '') } catch { return null }
  if (url.protocol !== 'https:' && !(url.protocol === 'http:' && tunnel.plainHttp === true)) return null
  if (path) url.searchParams.set('next', path)
  return url.href
}

/** 打开宿主界面。返回 null = 目标或参数不对；这个应用不能用时承诺以 AppApiError 拒绝；否则给出 { changed }。 */
export function useHostOpen(deps: HostOpenDeps): { dialog: Ref<HostDialog | null>; open: (target: string, params: Record<string, unknown>) => Promise<{ changed: boolean }> | null; close: () => void; policyOff: (serviceId: string, risk: OpsRisk) => void } {
  const dialog = shallowRef<HostDialog | null>(null)
  const apps = useAppsStore()
  const auth = useAuthStore()
  const fleet = useFleetStore()
  const routeDialogs = useRouteDialogsStore()
  const decisions = useDecisionsStore()
  const dock = useTerminalDockStore()
  const containers = useContainersStore()
  const unchanged = Promise.resolve({ changed: false })
  const show = (make: (done: (changed: boolean) => void) => HostDialog) =>
    new Promise<{ changed: boolean }>((resolve) => {
      // 已经开着一个：用户正在用它，不换掉。
      if (dialog.value) { resolve({ changed: false }); return }
      const mine = make((changed) => { if (dialog.value === mine) dialog.value = null; resolve({ changed }) })
      dialog.value = mine
    })
  const close = () => dialog.value?.done(false)

  let gone = false
  onScopeDispose(() => { gone = true })
  /** 查找回来时用户已经离开这个应用，就不再打开任何东西。 */
  const still = (app: HostApp) => !gone && deps.app()?.installId === app.installId
  const asked = (app: HostApp, id: PluginAppPermission['id']) => apps.byInstall(app.installId)?.plugin.permissions.app?.find((p) => p.id === id)
  const allowed = (app: HostApp, id: PluginAppPermission['id']) => asked(app, id)?.state === 'allowed'

  /** 打开用户自己的一样东西：找不到只提示用户；应用得到的回应与找得到时相同。 */
  function reveal(app: HostApp, find: () => Promise<(() => void) | null>) {
    void find().catch(() => null).then((show) => {
      if (!still(app)) return
      if (show) show()
      else toast(t('apps.open.missing'))
    })
    return unchanged
  }

  /** 当前应用自己名下的一次运行；归属只看服务端读回的，不是它的与不存在一样。 */
  async function ownRun(app: HostApp, runId: string, plan = false) {
    const run = await flowsApi.run(runId, plan)
    return run.app === app.name ? run : null
  }
  /** 允许智能体自己开始这种运行，或处理停下的这一次：都在云鸢的弹框里做，应用只知道有没有改。 */
  async function openRun(app: HostApp, runId: string, kind: 'grant' | 'settle'): Promise<{ changed: boolean }> {
    const run = await ownRun(app, runId, kind === 'settle').catch(() => null)
    if (!still(app)) return { changed: false }
    if (!run) { toast(t('apps.open.missing')); return { changed: false } }
    return show((done) => (kind === 'grant' ? { kind, runId, done } : { kind, run, done }))
  }

  /** 打开一个调试页。窗口在收到消息的当下就开，晚一步浏览器会拦；开不出来就由用户在云鸢里再点一下。进入地址不回给应用。 */
  function openPage(app: HostApp, id: string, path: string): Promise<{ changed: boolean }> {
    const win = window.open('', '_blank')
    if (win) return enterPage(app, id, path, win)
    return pageTitle(id).then((title) => {
      if (!still(app)) return { changed: false }
      if (!title) { toast(t('apps.open.missing')); return { changed: false } }
      let going = false
      return show((done) => ({
        kind: 'page', title, done,
        go: () => {
          if (going) return
          going = true
          const again = window.open('', '_blank')
          if (again) void enterPage(app, id, path, again).then((r) => done(r.changed))
          else { toastError(t('debug.ask.popupBlocked')); done(false) }
        },
      }))
    })
  }
  async function pageTitle(id: string): Promise<string> {
    if (id.startsWith('vw_')) {
      const ask = await askOf(id)
      return ask ? ask.title || t('debug.port', { port: ask.port }) : ''
    }
    const page = await listDebugTunnels().then((r) => r.tunnels.find((x) => x.id === id), () => undefined)
    return page ? page.title || page.label || t('debug.port', { port: page.port }) : ''
  }
  async function askOf(id: string) {
    const find = () => decisions.views.find((v) => v.id === id)
    if (!find()) await decisions.load()
    return find()
  }
  async function enterPage(app: HostApp, id: string, path: string, win: Window): Promise<{ changed: boolean }> {
    let landed = false
    const land = (tunnel: DebugTunnel, to: string) => {
      const url = enterAddress(tunnel, to)
      if (!url) { toastError(t('apps.page.unsafe')); return }
      if (win.closed) return
      win.opener = null
      win.location.href = url
      landed = true
    }
    let changed = false
    try {
      if (id.startsWith('vw_')) {
        const ask = await askOf(id)
        if (!ask) toastError(t('debug.err.askGone'))
        else changed = await decisions.openView(ask, path || undefined, (tunnel) => land(tunnel, ''))
      } else land(await reenterDebugTunnel(id), path)
    } catch (e) {
      if (still(app)) toastError(isDebugConnectionError(e) || !(e instanceof Error) ? t('debug.err.unknown') : e.message)
    }
    if (!landed) {
      win.close()
      if (decisions.isViewConnecting(id)) toast(t('dbg.connecting'))
    }
    return { changed }
  }

  /** 新建对话的弹框；cloud：先选好一台云电脑。 */
  function compose(app: HostApp, cloud: boolean): Promise<{ changed: boolean }> {
    const started = (done: (changed: boolean) => void) => (sessionId: string) => {
      done(true)
      toast(t('apps.start.done'), 6000, 'info', { label: t('apps.start.open'), run: () => deps.push({ path: '/actions', query: { session: sessionId } }) })
    }
    const open = (machineId?: string) => show((done) => ({ kind: 'compose', machineId, started: started(done), done }))
    if (!cloud) return open()
    return containers.load().then(() => (still(app) ? open(containers.list.find((c) => c.machineId)?.machineId) : { changed: false }))
  }

  /** 给一台云电脑开机：费用与「先关掉另一台」都在云鸢的弹框里问。 */
  async function startContainer(app: HostApp, id: string): Promise<{ changed: boolean }> {
    const find = () => containers.list.find((c) => c.containerId === id)
    if (!find()) await containers.load()
    if (!still(app)) return { changed: false }
    const it = find()
    if (!it) { toast(t('apps.open.missing')); return { changed: false } }
    return show((done) => ({ kind: 'power', containerId: id, name: it.name, done }))
  }

  /** 改一个运维服务允许做什么。先看独立轻缓存 / 已装应用，再按 serviceId 单条查询；都没有只提示用户。 */
  async function openPolicy(app: HostApp, serviceId: string): Promise<{ changed: boolean }> {
    let plugin = cachedOpsPlugin(serviceId) ?? apps.plugins?.find((p) => p.serviceId === serviceId && p.category === 'ops' && p.policy)
    if (plugin) rememberOpsPlugin(plugin)
    else plugin = await lookupOpsPlugin(serviceId)
    if (!still(app)) return { changed: false }
    if (!plugin || plugin.category !== 'ops' || !plugin.policy) { toast(t('apps.open.missing')); return { changed: false } }
    return show((done) => ({ kind: 'policy', installId: plugin.installId, done }))
  }
  /** 应用要做的事被这个服务的权限挡住了：说清是哪一项，并给「改权限」。 */
  function policyOff(serviceId: string, risk: OpsRisk) {
    const app = deps.app()
    if (!app) return
    const notify = (plugin: PluginView) => {
      const go = plugin.category === 'ops' ? { label: t('apps.policy.go'), run: () => void openPolicy(app, serviceId) } : undefined
      toast(t('apps.policy.off', { name: lt(plugin.displayName), risk: t(RISK_KEY[risk] ?? RISK_KEY.unrated) }), 8000, 'error', go)
    }
    const known = cachedOpsPlugin(serviceId) ?? apps.plugins?.find((p) => p.serviceId === serviceId)
    if (known) { rememberOpsPlugin(known); notify(known); return }
    void lookupOpsPlugin(serviceId).then((plugin) => { if (plugin && still(app)) notify(plugin) })
  }

  /** 应用请用户开的对话起来了：允许了查看对话才关联，而且只关联这一个。 */
  async function linkStarted(app: HostApp, link: { key: string; role: string; covers: string[] }, sessionId: string): Promise<boolean> {
    const go = { label: t('apps.start.open'), run: () => deps.push({ path: '/actions', query: { session: sessionId } }) }
    await apps.load(true)
    if (!allowed(app, 'conversations')) { toast(t('apps.start.done'), 6000, 'info', go); return false }
    const added = { id: sessionId, roles: [link.role], ...(link.covers.length ? { covers: link.covers } : {}) }
    try {
      await appsApi.putLinks(app.installId, { key: link.key, add: { sessions: [added] }, remove: {} })
    } catch {
      toast(t('apps.start.notLinked'), 8000, 'error', go)
      return false
    }
    toast(t('apps.start.done'), 6000, 'info', go)
    return true
  }

  function open(target: string, params: Record<string, unknown>) {
    const app = deps.app()
    const spec = TARGETS.get(target)
    if (!app || !spec) return null
    if (spec.needs) {
      let missing: Permission | undefined
      if (Array.isArray(spec.needs)) {
        const declared = spec.needs.filter((id) => asked(app, id))
        if (!declared.length) return Promise.reject(new AppApiError(APP_ERROR_CODES.notAllowed))
        missing = declared.some((id) => allowed(app, id)) ? undefined : declared[0]
      } else {
        // 能改先得能看：ops_act 两项都要允许。
        const needs: Permission[] = spec.needs === 'ops_act' ? ['ops_view', 'ops_act'] : [spec.needs]
        if (needs.some((id) => !asked(app, id))) return Promise.reject(new AppApiError(APP_ERROR_CODES.notAllowed))
        missing = needs.find((id) => !allowed(app, id))
      }
      if (missing) return Promise.reject(new AppApiError(APP_ERROR_CODES.permissionRequired, 0, { permission: missing }))
    }
    if (!spec.ignore && Object.keys(params).some((k) => (spec.strict || k !== 'installId') && !spec.params.includes(k))) return null
    switch (target) {
      case 'session': {
        const sessionId = str(params.sessionId)
        // place=side：想在侧栏里打开；现在一律去对话页。
        if (!sessionId || (params.place !== undefined && params.place !== 'side')) return null
        return reveal(app, async () => {
          const s = await fleet.resolveSession(sessionId)
          return s && ownSession(s, auth.user?.id ?? '') ? () => deps.push({ path: '/actions', query: { session: sessionId } }) : null
        })
      }
      case 'action': {
        const actionId = str(params.actionId)
        if (!actionId) return null
        return reveal(app, async () => {
          await getTaskRecord(actionId)
          return () => deps.push({ path: '/actions', query: { task: `task:${actionId}` } })
        })
      }
      case 'decision': {
        const decisionId = str(params.decisionId)
        if (!decisionId) return null
        return reveal(app, async () => {
          await decisions.load()
          return decisions.items.some((d) => d.id === decisionId) ? () => routeDialogs.open('waiting', { decision: decisionId }) : null
        })
      }
      case 'flow.card': {
        const runId = str(params.runId)
        if (!runId) return null
        return reveal(app, async () => {
          const run = await ownRun(app, runId)
          if (!run) return null
          await decisions.load()
          const decision = flowCardIdOf(decisions.items, run)
          return decision ? () => routeDialogs.open('waiting', { decision }) : null
        })
      }
      case 'flow.grant':
      case 'flow.settle': {
        const runId = str(params.runId)
        return runId ? openRun(app, runId, target === 'flow.grant' ? 'grant' : 'settle') : null
      }
      case 'action.file': {
        const taskId = str(params.actionId)
        const path = str(params.path)
        const version = params.version
        if (!taskId || !path || (version !== undefined && !(Number.isInteger(version) && (version as number) > 0))) return null
        return reveal(app, async () => {
          const doc = await readDoc(taskId, path, { version: version as number | undefined, limit: 1 })
          return () => void show((done) => ({ kind: 'file', file: { taskId, path, version: doc.version, size: doc.size }, done }))
        })
      }
      case 'session.new': {
        const [prefill, key, role, covers] = [plainText(params.prefill, MAX_PREFILL), linksKey(params.key), plainText(params.role, 64), codeList(params.covers)]
        if (!prefill || !key || !role || !covers) return null
        return show((done) => ({ kind: 'start', app: app.title, prefill, started: (id) => { dialog.value = null; void linkStarted(app, { key, role, covers }, id).then(done) }, done }))
      }
      case 'link.pick': {
        const [key, options] = [linksKey(params.key), linkOptions(params.options)]
        const cover = str(params.cover)
        if (!key || !options || (params.cover !== undefined && !options.some((o) => o.code === cover))) return null
        return (async () => {
          await apps.load(true)
          if (!still(app)) return { changed: false }
          if (!allowed(app, 'conversations') && !allowed(app, 'action_files')) throw new AppApiError(APP_ERROR_CODES.permissionRequired)
          return show((done) => ({ kind: 'link', installId: app.installId, key, options, cover, done }))
        })()
      }
      case 'plugin': {
        const installId = str(params.installId)
        if (!installId) return null
        // focus=egress：直接打开这个插件的「从哪里访问」。
        deps.push(pluginsLink({ plugin: installId, ...(params.focus === 'egress' ? { focus: 'egress' } : {}) }, deps.here()))
        return unchanged
      }
      case 'device': {
        // 资源行上的「设备卡片」：去设备页，定位到这台电脑。
        const machineId = str(params.machineId)
        if (params.machineId !== undefined && !machineId) return null
        deps.push(machineId ? { path: '/devices', query: { machine: machineId } } : '/devices')
        return unchanged
      }
      case 'debug.open': {
        const id = str(params.id)
        const path = params.path === undefined ? '' : safePagePath(params.path)
        return id && path !== null ? openPage(app, id, path) : null
      }
      case 'debug.copy': {
        const id = str(params.id)
        if (!id) return null
        return reveal(app, async () => {
          const page = (await listDebugTunnels()).tunnels.find((x) => x.id === id)
          return page ? () => void copyText(page.openUrl || page.url).then((ok) => (ok ? toastSuccess(t('apps.page.copied')) : toastError(t('common.copyFailed')))) : null
        })
      }
      case 'debug.new': {
        const machineId = str(params.machineId)
        const port = params.port as number | undefined
        if ((params.machineId !== undefined && !machineId) || (port !== undefined && !(Number.isInteger(port) && port > 0 && port < 65536))) return null
        if (machineId && !fleet.machines.some((m) => m.id === machineId)) { toast(t('apps.open.missing')); return unchanged }
        return show((done) => ({ kind: 'debug', machineId, port, done }))
      }
      case 'container.new':
        return compose(app, true)
      case 'container.start': {
        const id = str(params.id)
        return id ? startContainer(app, id) : null
      }
      case 'action.new':
        return compose(app, false)
      case 'action.upload': {
        if (!str(params.actionId) || (params.dir !== undefined && !(typeof params.dir === 'string' && params.dir.length <= MAX_DIR && cleanSubpath(`/${params.dir}`)))) return null
        // 网页上还没有往会话里传文件的地方：如实回「现在用不了」，不假装传过。
        return Promise.reject(new AppApiError(APP_ERROR_CODES.unavailable))
      }
      case 'plugin.add':
        deps.push(pluginsLink({ add: 'find', category: 'ops' }, deps.here()))
        return unchanged
      case 'ops.connect': {
        const catalogId = str(params.catalogId)
        const replaceServiceId = str(params.replaceServiceId)
        const credentialId = str(params.credentialId)
        const card = str(params.card)
        return (async () => {
          // 弹框先出、列表在框里取；换凭据只要这条连接本身，不向任何一家询问。
          const overview = replaceServiceId ? await opsApi.overview({ probe: false }) : []
          const replacement = replaceServiceId ? overview.find((c) => c.serviceId === replaceServiceId) : undefined
          // 智能体建议的凭据：从那张卡的内容里取（地址里只有卡号）；没有这张卡就不预选。
          const credential = decisions.items.find((d) => d.id === card)?.opsCall?.credential
          return show((done) => ({ kind: 'connect', catalogId: catalogId || replacement?.catalogId || '', replacement, credential: credential ?? (credentialId ? { id: credentialId, name: '', fit: 'matched' } : undefined), done }))
        })()
      }
      case 'server.terminal': {
        const serverId = str(params.serverId)
        if (!serverId) return null
        dock.openFor({ kind: params.kind === 'host' ? 'host' : 'ssh', serverId, name: str(params.name) })
        return unchanged
      }
      case 'server.join': {
        const serverId = str(params.serverId)
        return show((done) => ({ kind: 'join', serverId, name: str(params.name), address: str(params.address), done }))
      }
      case 'server.release': {
        const serverId = str(params.serverId)
        if (!serverId) return null
        return show((done) => ({ kind: 'release', serverId, name: str(params.name), done }))
      }
      case 'app.open': {
        const name = str(params.app)
        const to = placeIn(params.path ?? '/', params.query ?? {})
        if (!name || !to) return null
        if (!app.canOpen.includes(name)) return Promise.reject(new AppApiError(APP_ERROR_CODES.notAllowed))
        // 打不开时去它在插件页里的位置；应用得到的回应一样，看不出装没装。
        const there = apps.byName(name)
        if (there && there.state !== 'disabled' && there.state !== 'revoked') deps.push({ path: `/apps/${name}${to.path}`, query: to.query })
        else deps.push(pluginsLink(there ? { plugin: there.installId } : { add: 'install', plugin: name }, deps.here()))
        return unchanged
      }
      case 'ops.policy': {
        const serviceId = str(params.serviceId)
        return serviceId ? openPolicy(app, serviceId) : null
      }
      case 'app.permissions':
        return show((done) => ({ kind: 'permissions', installId: app.installId, done }))
      default:
        return null
    }
  }
  return { dialog, open, close, policyOff }
}
