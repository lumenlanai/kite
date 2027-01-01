// 旧地址一跳重定向：页面删了、改名了，地址留下来，**永久保留**。
//
// 这些地址还活在外面：平台通知墓碑保留 400 天、发出去的邮件 / 群机器人 / webhook 正文召不回来、
// 旧版 App 的深链、用户的书签。每条规则写清来源；保留期限一律「永久」，除非另注。
// 同一张表两处用：路由（router/index.ts 挂成重定向记录）与通知点击前的历史路径改写（lib/notifyTarget.ts）。
// 新页取代旧页时，旧地址在这里加一条，别在别处各写各的。
import type { LocationQuery, LocationQueryRaw, RouteLocationRaw, RouteRecordRaw } from 'vue-router'

import { shellsHook, type DialogLink } from '@lumenlanai/kite-web/hooks'
import { pluginsLink } from '../components/plugins/pluginsLink'

type Query = LocationQuery | Record<string, string>

export interface LegacyLanding {
  path: string
  query: LocationQueryRaw
  /** 弹框 / 设置类意图：站内跳过来时留在原页开弹框，从外面进来落首页再开（见 dialogLanding）。 */
  dialog?: boolean
}

interface LegacyRule {
  path: string
  /** 窄屏仍渲染的旧页保留路由名（util/mobileHandoff.ts 按名判定）。 */
  name?: string
  to: (params: Record<string, string>, query: Query) => LegacyLanding
  /** 先于窄屏分流：命中就一律按它落（桌面与窄屏同一落点），没命中再按 narrowComponent 分流。 */
  normalize?: (query: Query) => LegacyLanding | null
  /** 窄屏仍渲染的旧页（窄屏死页族另行清理前不动它）；桌面一跳重定向。 */
  narrowComponent?: RouteRecordRaw['component']
}

const first = (v: unknown): string => {
  const x = Array.isArray(v) ? v[0] : v
  return typeof x === 'string' ? x : ''
}

function without(query: Query, ...keys: string[]): LocationQueryRaw {
  const out: LocationQueryRaw = { ...(query as LocationQueryRaw) }
  for (const k of keys) delete out[k]
  return out
}

// /waiting 深链上的定位（?decision=<id> / ?session=<id> / ?view=<id>）换成弹框的定位串，免得和行动页自己的 session 撞名。
function waitingIntent(query: Query): LocationQueryRaw {
  const decision = first(query.decision)
  const session = first(query.session)
  const view = first(query.view)
  const focus = decision ? `decision:${decision}` : session ? `session:${session}` : view ? `view:${view}` : ''
  return focus ? { dialog: 'waiting', dialogFocus: focus } : { dialog: 'waiting' }
}

const dialog = (query: LocationQueryRaw): LegacyLanding => ({ path: '/', query, dialog: true })

/** 旧「智能体接入」里的 MCP 服务 / Skills 并进插件：?mcp=<服务> / ?skill=<说明>（mcpFocus=egress 直达「从哪里访问」）→ 设置 · 插件里选中那一项。 */
function agentsToPlugins(query: Query): LegacyLanding | null {
  const plugin = first(query.mcp) || first(query.skill)
  if (!plugin) return null
  const link = pluginsLink({ plugin, ...(first(query.mcpFocus) === 'egress' ? { focus: 'egress' } : {}) }) as { query: LocationQueryRaw }
  return dialog(link.query)
}

const RULES: LegacyRule[] = [
  // 旧机群页已由设备页取代。历史通知可能仍指向 /fleet，
  // 决策 / 升级 / 分享动作 route、登录落点、品牌标、旧 App 深链、书签。
  // ?upgrade=<id> → 设备页选中那台并弹「现在更新」；?onboard=1 → 设备页开接入；?dialog= / ?settings= 意图 → 首页开弹框。
  {
    path: '/fleet',
    to: (_p, q) => {
      const upgrade = first(q.upgrade)
      if (upgrade) return { path: '/devices', query: { ...without(q, 'upgrade', 'notify', 'notification'), machine: upgrade, upgrade: '1' } }
      if (first(q.onboard) === '1') return { path: '/devices', query: { ...without(q, 'onboard', 'notify', 'notification'), add: 'pc' } }
      if (first(q.notify) === 'share') return dialog({ ...without(q, 'notify', 'notification'), dialog: 'shares' })
      if (first(q.dialog) || first(q.settings)) return dialog(without(q, 'notify', 'notification'))
      return { path: '/devices', query: without(q, 'notify', 'notification') }
    },
  },
  // 旧单机详情保留重定向，用于原生应用的离线通知与历史邮件链接。
  {
    path: '/machines',
    to: (_p, q) => {
      const id = first(q.id)
      return { path: '/devices', query: id ? { ...without(q, 'id'), machine: id } : without(q, 'id') }
    },
  },
  { path: '/machines/:id', to: (p, q) => ({ path: '/devices', query: { ...(q as LocationQueryRaw), machine: p.id } }) },
  // 会话页（会话并进行动后退役，每个会话都是行动列表里的一行）。来源：旧通知墓碑里的 productRoute（平台保留 400 天）、
  // 外发邮件 / 群机器人里的链接、书签、旧版 App 内嵌页。
  // ?session= / ?sid= → 行动页并选中那个会话；?machine=&aside=files → 设备页打开那台机器的文件；其余 → 行动页（弹框类意图原样带过去）。
  {
    path: '/session',
    to: (_p, q) => {
      const sid = first(q.session) || first(q.sid)
      if (sid) return { path: '/actions', query: { ...without(q, 'session', 'sid', 'machine', 'aside'), session: sid } }
      const machine = first(q.machine)
      if (machine && first(q.aside) === 'files') return { path: '/devices', query: { ...without(q, 'machine', 'aside'), machine, files: '1' } }
      return { path: '/actions', query: without(q, 'machine', 'aside') }
    },
  },
  // 旧窄屏文件浏览 / 归档回放页（随手机应用接管窄屏删除）。来源：旧外发链接、书签。
  // /files?machine=<id> → 设备页打开那台机器的文件；/archives/<id> → 行动页按归档编号定位到对应会话（?locate=，此前落知识页会话归档）。
  {
    path: '/files',
    to: (_p, q) => {
      const machine = first(q.machine)
      return machine ? { path: '/devices', query: { machine, files: '1' } } : { path: '/devices', query: {} }
    },
  },
  { path: '/archives/:id', to: (p) => ({ path: '/actions', query: { locate: p.id } }) },
  // 记忆页、归档页并入「知识」。来源：旧书签、外发邮件与通知里的旧链接、旧 App 深链。
  // 原地址带的意图（?dialog= 等）原样带过去；/archives?archive=<编号> 照样定位到那一条。会话归档页撤了：/archives 落行动页，带编号的定位到对应会话。
  { path: '/memory', to: (_p, q) => ({ path: '/knowledge', query: { ...(q as LocationQueryRaw), tab: 'memory' } }) },
  { path: '/archives', to: (_p, q) => ({ path: '/actions', query: first(q.archive) ? { locate: first(q.archive) } : {} }) },
  // 旧运维页改成自带的「运维」应用。来源：卡片「去连接」、插件页「去运维页」、旧书签、外发通知里的 /ops?service=…。
  // 参数一个不丢地带到 /apps/ops（?service= / ?tab= / ?connect=&card= / ?terminal=&server=），由应用自己承接。
  { path: '/ops', to: (_p, q) => ({ path: '/apps/ops', query: { ...(q as LocationQueryRaw) } }) },
  // compat: T-44 旧调试页改成自带的「调试页」应用。来源：通知与外发消息里的 /debug?ask=…、旧书签。/debug/unavailable 是另一条路由，不在此列。
  { path: '/debug', to: (_p, q) => ({ path: '/apps/debug-pages', query: { ...(q as LocationQueryRaw) } }) },
  // 授权中心 / 审计并入「安全」页。来源：外发邮件授权链接 {web}/authz、审计书签、委派被拒补救指引。
  // 「等你授权」的单条请求在「等你决定」里（汇流 DC-5c）：安全页收到 section=pending 时落授权管理并打开它；
  // 窄屏仍渲染授权页，由页面自己打开「等你决定」。
  { path: '/authz', name: 'authz', to: (_p, q) => ({ path: '/trust', query: { ...(q as LocationQueryRaw), section: 'pending' } }), narrowComponent: () => import('../views/AuthzView.vue') },
  { path: '/audit', name: 'audit', to: (_p, q) => ({ path: '/trust', query: { ...(q as LocationQueryRaw), section: 'audit' } }), narrowComponent: () => import('../views/AuditView.vue') },
  // 委派页、调用审计（并入审计）。来源：外发邮件 {web}/delegations、旧书签。此前两跳，现一跳直达。
  { path: '/delegations', to: () => ({ path: '/trust', query: { section: 'audit', origin: 'app' } }) },
  { path: '/call-audit', to: () => ({ path: '/trust', query: { section: 'audit' } }) },
  // 弹框类旧地址（弹框规范）：原页 + 弹框。来源：通知、外发邮件、授权页按钮、旧 App 深链（如 /shares）。
  { path: '/waiting', to: (_p, q) => dialog(waitingIntent(q)) },
  { path: '/shares', to: () => dialog({ dialog: 'shares' }) },
  // 设置页收进设置弹框。来源：老书签、邮件外链、Skill 里的 /settings/agents。
  { path: '/privacy/rights', to: () => dialog({ settings: 'privacy' }) },
  { path: '/security', to: () => dialog({ settings: 'security' }) },
  { path: '/notify-settings', to: () => dialog({ settings: 'notify' }) },
  // 「智能体接入」只剩接入本身；原 MCP 服务 / Skills 并进「插件」：带 ?mcp= / ?skill= 的旧链接先归一化成设置 · 插件的落点（桌面与窄屏一样），
  // 其余再按屏宽分流：桌面开设置弹框，窄屏仍是整页。
  { path: '/settings/agents', name: 'agent-access', normalize: agentsToPlugins, to: (_p, q) => agentsToPlugins(q) ?? dialog({ settings: 'agents' }), narrowComponent: () => import('../views/AgentAccessView.vue') },
]

function dialogRules(links: readonly DialogLink[]): LegacyRule[] {
  return links.map(link => ({ path: link.legacyPath, to: () => dialog({ dialog: link.name }) }))
}

/** 挂进路由的重定向记录。dialogLanding 由路由注入（它要读当前页，避免这里反过来依赖路由单例）。 */
export function legacyRedirectRoutes(deps: {
  dialogLanding: (intent: LocationQueryRaw) => RouteLocationRaw
  dialogLinks?: readonly DialogLink[]
  isNarrow: () => boolean
}): RouteRecordRaw[] {
  return [...RULES, ...dialogRules(deps.dialogLinks ?? [])].map((rule) => {
    const land = (params: Record<string, unknown>, query: LocationQuery): RouteLocationRaw => {
      const ps: Record<string, string> = {}
      for (const [k, v] of Object.entries(params)) ps[k] = first(v)
      const to = rule.to(ps, query)
      return to.dialog ? deps.dialogLanding(to.query) : { path: to.path, query: to.query }
    }
    if (rule.narrowComponent) {
      return {
        path: rule.path,
        name: rule.name,
        component: rule.narrowComponent,
        beforeEnter: (to) => {
          const pre = rule.normalize?.(to.query)
          if (pre) return deps.dialogLanding(pre.query)
          return deps.isNarrow() ? true : land(to.params, to.query)
        },
      } as RouteRecordRaw
    }
    return { path: rule.path, redirect: (to) => land(to.params, to.query) } as RouteRecordRaw
  })
}

function matchRule(path: string): { rule: LegacyRule; params: Record<string, string> } | null {
  const segs = path.replace(/\/+$/, '').split('/')
  for (const rule of [...RULES, ...dialogRules(shellsHook().dialogLinks ?? [])]) {
    const want = rule.path.split('/')
    if (want.length !== segs.length) continue
    const params: Record<string, string> = {}
    let ok = true
    for (let i = 0; i < want.length; i++) {
      const w = want[i]!
      if (w.startsWith(':')) {
        if (!segs[i]) { ok = false; break }
        params[w.slice(1)] = decodeURIComponent(segs[i]!)
      } else if (w !== segs[i]) { ok = false; break }
    }
    if (ok) return { rule, params }
  }
  return null
}

function stringify(path: string, query: LocationQueryRaw, hash: string): string {
  const qs = new URLSearchParams()
  for (const [k, v] of Object.entries(query)) {
    for (const x of Array.isArray(v) ? v : [v]) if (x != null) qs.append(k, String(x))
  }
  const s = qs.toString()
  return `${path}${s ? `?${s}` : ''}${hash}`
}

/** 站内旧路径 → 新路径（纯函数）。不是旧地址就原样返回；弹框类落到首页带意图。 */
export function rewriteLegacyPath(fullPath: string): string {
  if (!fullPath.startsWith('/') || fullPath.startsWith('//')) return fullPath
  const u = new URL(fullPath, 'https://kite.invalid')
  const hit = matchRule(u.pathname)
  if (!hit) return fullPath
  const query: Record<string, string> = {}
  u.searchParams.forEach((v, k) => { if (!(k in query)) query[k] = v })
  const to = hit.rule.to(hit.params, query)
  return stringify(to.path, to.query, u.hash)
}
