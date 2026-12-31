// 通知目的地：一条通知点开去哪，只在这里决定。
//
// 网页和 relay 的测试共用通知类型到路由的契约。relay 在通知顶层给出
// 语义目的地 target:{kind, ...标识}（App 的 payload 只收字符串，对象不进 payload；过渡期仍兼容 payload.target）；没有 target 的历史通知 / 旧 relay 按 type + payload 推断，再不行才用
// 通知里存的 productRoute，并先过一遍旧地址改写表（平台里冻结的 /fleet 等旧值不改库也能落到新页）。
// 通知中心整卡点击、行内跳转动作、原生壳深链（shell/bridgeAdapter.ts）共用 notifyTargetPath 这一张表。
import type { RouteLocationNormalized, RouteLocationRaw } from 'vue-router'
import { rewriteLegacyPath } from '../router/legacyRedirects'
import { HOST_QUERY } from '../router/hostQuery'
import { shellsHook } from '@lumenlanai/kite-web/hooks'
import { isSettingsTab } from '../stores/settingsUi'
import { pluginSettingsTab } from '@lumenlanai/kite-web/surface'

type CoreNotifyTargetKind =
  | 'machine'
  | 'machine.upgrade'
  | 'session'
  | 'action'
  | 'decision'
  | 'debugAsk'
  | 'debug'
  | 'share'
  | 'security'
  | 'delegation'
  | 'announcement'
  | 'settings'
  | 'release'
  | 'secret'
  | 'container'
  | 'create'

export interface NotifyTarget {
  kind: string
  machineId?: string
  sessionId?: string
  actionProjectId?: string
  decisionId?: string
  viewId?: string
  askId?: string
  section?: string
  notificationId?: string
  /** settings：设置页的哪一栏。 */
  tab?: string
  runId?: string
  /** secret：「密钥」页里的一条密钥请求。 */
  secretRequestId?: string
  /** container：设备页里的一台容器（归档 / 即将删除的提醒点进去看它当前的状态）。 */
  containerId?: string
  seriesId?: string
  workId?: string
}

const KINDS: ReadonlySet<string> = new Set<CoreNotifyTargetKind>([
  'machine', 'machine.upgrade', 'session', 'action', 'decision', 'debugAsk', 'debug',
  'share', 'security', 'delegation', 'announcement', 'settings', 'release', 'secret', 'container', 'create',
])
// 安全页的分区（SecurityHubView 认的值）；其余一律落「等你授权」。
const SECURITY_SECTIONS = new Set(['pending', 'manage', 'audit'])

const enc = encodeURIComponent

/**
 * 合同里写成「设置的某一栏」、网页上其实是独立一页的目的地：地址保持合同原样（/?settings=<栏>），
 * 由路由守卫 settingsIntentLanding 换到那一页（storage.over_quota 的 tab=storage → 存储页，不落「外观」）。
 */
const SETTINGS_INTENT_PAGES: Record<string, string> = {
  storage: '/storage',
}
const INSIGHTS_APP = 'action-insights'
// compat: T-45 旧深链：行动应用里有这一页就去那边，否则开设置里的这一页；下游自带这一页时始终开设置。见过渡台账。
const SETTINGS_INTENT_APP_PAGES: Record<string, string> = { dispatchPolicy: '/dispatch', rules: '/rules' }
const own = (map: Record<string, string>, tab: unknown): string => (typeof tab === 'string' && Object.prototype.hasOwnProperty.call(map, tab) && !pluginSettingsTab(tab) ? map[tab]! : '')
const intentPage = (tab: unknown): string => own(SETTINGS_INTENT_PAGES, tab)
const isSettingsIntent = (tab: unknown): tab is string => typeof tab === 'string' && (isSettingsTab(tab) || !!intentPage(tab))

/** 行动应用此刻打得开、装着的这一版也有这一页时给出它的地址；应用列表读不到时按打不开算。 */
async function insightsPage(tab: unknown): Promise<string> {
  const page = own(SETTINGS_INTENT_APP_PAGES, tab)
  if (!page) return ''
  try {
    // 只在真遇到这两条旧深链时才取应用列表与页面版本表，预览页等轻入口不因它们多拉模块。
    const [{ useAppsStore }, { pageNeedsUpdate }] = await Promise.all([
      import('../stores/apps'),
      import('../apps/appPages'),
    ])
    const apps = useAppsStore()
    // 上次没读成（例如登录前）也再读一次，不拿那张空表下结论。
    if (!apps.known) await apps.load(apps.loaded)
    const app = apps.byName(INSIGHTS_APP)
    const usable = app?.state === 'active' && app.plugin.appState !== 'blocked' && !pageNeedsUpdate(INSIGHTS_APP, page, app.plugin.version ?? '')
    return usable ? `/apps/${INSIGHTS_APP}${page}` : ''
  } catch {
    return ''
  }
}

/**
 * 路由守卫：?settings=<落点页> 在导航时就换到那一页，别的 query 与锚点照带。
 * 不能等 App 落地后再跳：从外面打开 /?settings=storage 时，首页守卫会在同一时刻把地址换到行动页 / 设备页，
 * App 里那次跳转被它中止，而 settings 的值没变、监听不会再触发，就停在了行动页。
 */
export async function settingsIntentLanding(to: RouteLocationNormalized): Promise<RouteLocationRaw | true> {
  const tab = to.query[HOST_QUERY.settings]
  const page = intentPage(tab) || await insightsPage(tab)
  if (!page) return true
  const query = { ...to.query }
  delete query[HOST_QUERY.settings]
  return { path: page, query, hash: to.hash, replace: true }
}

/** kind → 站内路由（含 query）。标识缺失时落该类的总入口，不拼出空参数。 */
export function notifyTargetPath(t: NotifyTarget): string {
  switch (t.kind) {
    case 'machine':
      return t.machineId ? `/devices?machine=${enc(t.machineId)}` : '/devices'
    case 'machine.upgrade':
      return t.machineId ? `/devices?machine=${enc(t.machineId)}&upgrade=1` : '/devices'
    case 'session':
      return t.sessionId ? `/actions?session=${enc(t.sessionId)}` : '/actions'
    case 'action':
      return t.actionProjectId ? `/actions?project=${enc(t.actionProjectId)}` : '/actions'
    case 'decision': {
      const focus = t.decisionId ? `decision:${t.decisionId}` : t.sessionId ? `session:${t.sessionId}` : t.viewId ? `view:${t.viewId}` : ''
      return focus ? `/?dialog=waiting&dialogFocus=${enc(focus)}` : '/?dialog=waiting'
    }
    case 'debugAsk':
      return t.askId ? `/apps/debug-pages?ask=${enc(t.askId)}` : '/apps/debug-pages'
    case 'debug':
      // 调试页消耗类提醒：没有具体哪一次申请。
      return '/apps/debug-pages'
    case 'share':
      return '/?dialog=shares'
    case 'security':
      return `/trust?section=${t.section && SECURITY_SECTIONS.has(t.section) ? t.section : 'pending'}`
    case 'delegation':
      return t.actionProjectId ? `/actions?project=${enc(t.actionProjectId)}` : '/trust?section=audit'
    case 'announcement':
      return t.notificationId ? `/?notification=${enc(t.notificationId)}` : '/'
    case 'settings':
      // 不认识的栏位不拼进地址：只开设置。
      return `/?settings=${isSettingsIntent(t.tab) ? t.tab : 'appearance'}`
    case 'release':
      return t.runId ? `/release?run=${enc(t.runId)}` : '/release'
    case 'secret':
      return t.secretRequestId ? `/keys?request=${enc(t.secretRequestId)}` : '/keys'
    case 'create': {
      const query = []
      if (t.seriesId) query.push(`series=${enc(t.seriesId)}`)
      if (t.workId) query.push(`work=${enc(t.workId)}`)
      return query.length ? `/create?${query.join('&')}` : '/create'
    }
    case 'container':
      return t.containerId ? `/devices?container=${enc(t.containerId)}` : '/devices'
    default:
      return shellsHook().dialogLinks?.some(link => link.name === t.kind) ? `/?dialog=${enc(t.kind)}` : '/'
  }
}

const str = (v: unknown): string => (typeof v === 'string' ? v.trim() : '')

/** 读 target（通知顶层，或过渡期的 payload.target）；kind 不认识就当没有（不猜）。 */
export function parseNotifyTarget(raw: unknown): NotifyTarget | null {
  if (!raw || typeof raw !== 'object') return null
  const r = raw as Record<string, unknown>
  const kind = str(r.kind)
  if (!KINDS.has(kind) && !shellsHook().dialogLinks?.some(link => link.name === kind)) return null
  const out: NotifyTarget = { kind }
  for (const key of ['machineId', 'sessionId', 'actionProjectId', 'decisionId', 'viewId', 'askId', 'section', 'notificationId', 'tab', 'runId', 'secretRequestId', 'containerId', 'seriesId', 'workId'] as const) {
    const v = str(r[key])
    if (v) out[key] = v
  }
  return out
}

/** 通知的公共形状：统一通知中心与旧面板两种条目都先折成它再解析。 */
export interface NotifyLike {
  id?: string
  type?: string
  category?: string
  announcement?: boolean
  /** 通知顶层的语义目的地（合同里的 target）。 */
  target?: unknown
  payload?: Record<string, unknown>
  /** 通知里存的站内路由（只取云鸢自己的）。 */
  productRoute?: string
}

const DECISION_TYPES = new Set(['decision.requested', 'review.request', 'action.decision_requested'])

/** 没有 target 的通知：按 type + payload 推断（与 relay 历史拼路由的口径一致，但落到新页）。 */
function inferNotifyTarget(n: NotifyLike): NotifyTarget | null {
  const p = n.payload ?? {}
  const type = n.type ?? ''
  const machineId = str(p.machineId)
  if (n.announcement) return { kind: 'announcement', notificationId: n.id }
  if (type === 'machine.upgrade_waiting' && machineId) return { kind: 'machine.upgrade', machineId }
  if (type === 'debug.tunnel.ask' || type === 'debug.ask') return { kind: 'debugAsk', askId: str(p.askId) || n.id }
  // 容器的归档 / 即将删除提醒（类别是账单，但要去的是这台容器）：必须先于下面按类别落到「账单」的那条。
  if (type.startsWith('container.') && str(p.containerId)) return { kind: 'container', containerId: str(p.containerId) }
  if (type === 'secret.requested') return { kind: 'secret', secretRequestId: str(p.secretRequestId) || undefined }
  const actionProjectId = str(p.actionProjectId)
  if (actionProjectId) return { kind: 'action', actionProjectId }
  const decisionId = str(p.decisionId)
  if (decisionId || DECISION_TYPES.has(type)) return { kind: 'decision', decisionId: decisionId || undefined }
  const sessionId = str(p.sessionId)
  if (sessionId) return { kind: 'session', sessionId }
  if (type.startsWith('share.') || n.category === 'share') return { kind: 'share' }
  if (machineId) return { kind: 'machine', machineId }
  const dialog = shellsHook().dialogLinks?.find(link => link.matchesNotice(type, n.category))
  if (dialog) return { kind: dialog.name }
  if (n.category === 'security') return { kind: 'security' }
  return null
}

/** 形如 {kind: '<字符串>'} 的目的地对象（不论认不认识这个 kind）。旧 relay 把版本号字符串放在 target 里，不算。 */
function isTargetObject(raw: unknown): boolean {
  return !!raw && typeof raw === 'object' && typeof (raw as Record<string, unknown>).kind === 'string' && !!str((raw as Record<string, unknown>).kind)
}

function internalPath(raw: string): string {
  const r = raw.trim()
  return r.startsWith('/') && !r.startsWith('//') ? r : ''
}

export interface ResolvedNotifyTarget {
  /** 语义目的地；只剩一条旧路由可用时为 null。 */
  target: NotifyTarget | null
  /** 站内路由（含 query）。 */
  path: string
  /** 通知明写了目的地（target）：这时整卡只听它，不再看历史 actions 里的旧路由。 */
  explicit?: true
}

/**
 * 一条通知去哪：顶层 target（过渡期兼容 payload.target）→ 通知自己指明的站内路由（payload.route）→ 按 type + payload 推断 →
 * 存下的 productRoute（先改写旧地址）。都没有返回 null（这条通知不可点）。
 */
export function resolveNotifyTarget(n: NotifyLike): ResolvedNotifyTarget | null {
  const p = n.payload ?? {}
  const explicit = parseNotifyTarget(n.target) ?? parseNotifyTarget(p.target)
  if (explicit) return { target: explicit, path: notifyTargetPath(explicit), explicit: true }
  // 明写了目的地、但是这版还不认识的类（新 relay 先发了新类）：按合同回首页，不当成「没有去处」（复审 B-R7）。
  if (isTargetObject(n.target) || isTargetObject(p.target)) return { target: null, path: '/', explicit: true }
  const route = internalPath(str(p.route))
  if (route) return { target: null, path: rewriteLegacyPath(route) }
  const inferred = inferNotifyTarget(n)
  if (inferred) return { target: inferred, path: notifyTargetPath(inferred) }
  const stored = internalPath(n.productRoute ?? '')
  return stored ? { target: null, path: rewriteLegacyPath(stored) } : null
}

/** 统一通知中心的行内「去哪」类动作 → 目的地（标识缺失返回 null，按钮不假装能点）。 */
export function notifyActionTarget(actionId: string, payload: Record<string, unknown> | undefined): NotifyTarget | null {
  const p = payload ?? {}
  switch (actionId) {
    case 'action.open': {
      const actionProjectId = str(p.actionProjectId)
      return actionProjectId ? { kind: 'action', actionProjectId } : null
    }
    case 'session.open': {
      const sessionId = str(p.sessionId)
      return sessionId ? { kind: 'session', sessionId } : null
    }
    case 'upgrade.open': {
      const machineId = str(p.machineId)
      return machineId ? { kind: 'machine.upgrade', machineId } : null
    }
    case 'decision.open': {
      const decisionId = str(p.decisionId)
      return { kind: 'decision', decisionId: decisionId || undefined }
    }
    default:
      return null
  }
}
