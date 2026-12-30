import { createRouter, createWebHistory, type LocationQueryRaw, type RouteLocationRaw, type RouteRecordRaw, type RouteRecordSingleView, type Router } from 'vue-router'
import { config } from '../api/config'
import { isNarrowViewport } from '../composables/useViewport'
import { consoleOpensHere, isMobileKept, trackMobileVisit } from '../util/mobileHandoff'
import { useAuthStore } from '../stores/auth'
import { legacyRedirectRoutes } from './legacyRedirects'
import { homeLocation } from './home'
import { campaignQuery } from './campaignQuery'
import { settingsIntentLanding } from '../lib/notifyTarget'
import type { KitePlugin } from '@lumenlanai/kite-web'
import { analyticsHook } from '@lumenlanai/kite-web/hooks'

// 公开路由（不入登录守卫）：登录入口 + OAuth 回调 + 政策全文（微信爬虫 / 未登录可读，
// 同意门链接 /policy/:kind 须在未登录态也能打开）。
const PUBLIC_ROUTES = new Set(['login', 'callback', 'policy', 'help', 'debug-unavailable', 'activate'])

// 弹框落地（弹框规范）：没有导航入口、只为处理一件事的旧地址，不再是一页，而是「当前页 + 弹框」。
// 站内跳过来（from 是控制台里的一页）→ 留在原页，只在 query 上加一次性意图；从外面进来（书签 / 通知 /
// 邮件外链，from 是起点或功能性页面）→ 落到首页（再按有没有机器去行动页 / 设备页）开弹框。意图由 App.vue 承接并随即抹掉。
// 用 router.currentRoute 取 from：redirect 函数只拿得到 to，而导航确认前 currentRoute 仍是出发的那一页。
const DIALOG_HOST_ROUTES = new Set(['actions', 'release', 'knowledge', 'mail', 'projects', 'debug', 'devices', 'trust'])

export function createKiteRouter(plugins: KitePlugin[]): Router {
  const pluginIds = new Set<string>()
  const pluginRoutes = plugins.flatMap((plugin) => {
    if (pluginIds.has(plugin.id)) throw new Error(`Duplicate Kite plugin id: ${plugin.id}`)
    pluginIds.add(plugin.id)
    return plugin.routes ?? []
  })
  const policyComponent = plugins.find((plugin) => plugin.routeComponents?.policy)?.routeComponents?.policy

  function dialogLanding(intent: LocationQueryRaw): RouteLocationRaw {
    const from = router.currentRoute.value
    if (from.matched.length && DIALOG_HOST_ROUTES.has(String(from.name ?? ''))) {
      return { path: from.path, query: { ...from.query, ...intent }, hash: from.hash }
    }
    return { path: '/', query: intent }
  }

  const routes: RouteRecordRaw[] = [
    { path: '/login', name: 'login', component: () => import('../views/LoginView.vue') },
    { path: '/callback', name: 'callback', component: () => import('../views/OAuthCallback.vue') },
    // MCP 服务「网页登录授权」的回调（需登录；整页、不套控制台外壳）：完成绑定后跳回设置里对应服务的绑定弹框。
    { path: '/mcp/oauth/callback/:issuerKey?', name: 'mcp-oauth-callback', component: () => import('../views/McpOAuthCallback.vue'), meta: { gate: true } },
    // 首页：有机器 → 行动页，没有机器 → 设备页（空态教你安装与连入）；query（弹框意图等）原样带过去。
    // 手机上带着「等你决定」来的留在这里只开弹框，不分流。
    // 机器列表已到就在守卫里直接分流；还没到先落「正在打开」占位页，到了再 replace（不设超时、不先跳错页）。
    { path: '/', name: 'home', component: () => import('../views/HomeGate.vue'), beforeEnter: (to) => (!consoleOpensHere() && isMobileKept(to)) || (homeLocation(to.query) ?? true) },
    // 设备页由版本插件登记（公网：电脑与语音助手设备硬件并成一页；团队：只列工作空间），这里没有。
    // 会话并进行动：会话页退役，每个会话都是行动列表里的一行；/session 是一跳重定向（legacyRedirects.ts）。
    // 机器文件管理：现在在设备页打开那台机器的文件。旧深链薄重定向 → 设备页带选中机 + 打开文件的意图，不 404。
    {
      path: '/machines/:id/files', // retired-path-ok: 旧深链的一跳重定向
      name: 'machine-files',
      redirect: (to) => ({ path: '/devices', query: { machine: String(to.params.id || ''), files: '1' } }),
    },
    // 调试地址失效说明：隧道子域上的门是服务端的，文案在这里出。
    // 公开路由——用户可能是在登录态过期之后才点到那个地址的，那时更需要一句能读的话。
    {
      path: '/debug/unavailable',
      name: 'debug-unavailable',
      component: () => import('../views/DebugUnavailableView.vue'),
    },
    { path: '/invite/:token', name: 'invite', component: () => import('../views/InviteView.vue') },
    ...(policyComponent ? [{ path: '/policy/:kind', name: 'policy', component: policyComponent }] : []),
    // 授权中心（需登录）：跨机四粒度授权统一管理——待授权 / 授权管理 / 审计三页签 + 红点。
    // 生态互联授权页：应用把用户导来这里点「允许」。
    // **需登录**（不在 PUBLIC_ROUTES）——授权页要绑定并明示当前云鸢账号，未登录先经守卫去登录、
    // 携 redirect 原样带回（连接参数都在 query 里，回来即续上）。
    { path: '/agent-auth', name: 'agent-auth', component: () => import('../views/AgentAuthView.vue') },
    { path: '/actions', name: 'actions', component: () => import('../views/ActionCenterView.vue') },
    // 知识区分记忆和项目文档两个标签页。旧地址由 legacyRedirects.ts 重定向。
    { path: '/knowledge', name: 'knowledge', component: () => import('../views/KnowledgeView.vue') },
    { path: '/automations', name: 'automations', component: () => import('../views/BotsView.vue') },
    // 应用管理：独立顶层页，复用设置弹框「应用」页签的同一套管理视图。
    { path: '/apps', name: 'apps', component: () => import('../views/AppsHubView.vue') },
    // 应用：带界面的插件（含自带的「运维」）。界面在沙箱框架里，子路径与参数交给应用自己（/apps/ops?service=…）；旧 /ops 地址由 legacyRedirects.ts 接到 /apps/ops。
    { path: '/apps/:name/:rest(.*)*', name: 'app', component: () => import('../views/AppHostView.vue') },
    { path: '/trust', name: 'trust', component: () => import('../views/SecurityHubView.vue') },
    // 调试：智能体请你看的调试页 + 你已经打开的 + 已结束的，错过提示或关掉之后都从这里找回。
    { path: '/debug', name: 'debug', component: () => import('../views/DebugHubView.vue') },
    // 版本插件登记的页面（公网：设备、邮件、项目、存储、发布、密钥、创作、帮助、连接、支付回跳；团队：团队区、我的账号、激活）。
    ...pluginRoutes,
    // 旧地址：一跳落到新页，永久保留（来源与说明见 legacyRedirects.ts）。
    ...legacyRedirectRoutes({ dialogLanding, isNarrow: isNarrowViewport, dialogLinks: plugins.flatMap(plugin => plugin.shells?.dialogLinks ?? []) }),
    // 未知地址落首页，query 带过去。
    { path: '/:pathMatch(.*)*', redirect: (to) => ({ path: '/', query: to.query }) },
  ]

  // Vue Router replaces routes with the same name. Reject duplicates before registration.
  const names = new Set<NonNullable<RouteRecordRaw['name']>>()
  function checkRouteNames(records: RouteRecordRaw[]) {
    for (const route of records) {
      if (route.name != null) {
        if (names.has(route.name)) throw new Error(`Duplicate Kite route name: ${String(route.name)}`)
        names.add(route.name)
      }
      if (route.children) checkRouteNames(route.children)
    }
  }
  checkRouteNames(routes)
  // 插件登记的路由：同一个地址不许登记两次（vue-router 不报错，只会让其中一条永远走不到）；页面要有名字。
  const paths = new Set(routes.filter((r) => !pluginRoutes.includes(r)).map((r) => r.path))
  for (const route of pluginRoutes) {
    if (paths.has(route.path)) throw new Error(`Duplicate Kite route path: ${route.path}`)
    if (route.name == null && route.component) throw new Error(`Kite plugin route needs a name: ${route.path}`)
    paths.add(route.path)
  }
  // 插件把同名核心路由换成自己的页面（例如登录页、设备页）：只认核心表里已有的名字，同一个名字不许两个插件换。
  const replaced = new Set<string>()
  for (const plugin of plugins) {
    for (const [name, component] of Object.entries(plugin.routeComponents ?? {})) {
      const route = routes.find((r): r is RouteRecordSingleView => r.name === name && 'component' in r && !!r.component)
      if (!route) throw new Error(`Unknown Kite route name: ${name}`)
      if (replaced.has(name)) throw new Error(`Duplicate Kite route component: ${name}`)
      replaced.add(name)
      route.component = component
    }
    // 同名核心路由补上插件给的外壳 / 公开标记（例如个人版的登录页演示时也不带控制台外壳）。
    for (const [name, meta] of Object.entries(plugin.routeMeta ?? {})) {
      const route = routes.find((r) => r.name === name)
      if (!route) throw new Error(`Unknown Kite route name: ${name}`)
      route.meta = { ...route.meta, ...meta }
    }
  }
  const router = createRouter({ history: createWebHistory(), routes })

  // 登录守卫：未登录访受保护路由 → 重定向 /login（携 redirect 回原路）。
  // mock 模式跳过登录门，保原型可离线跑。
  // 「设置的某一栏」其实是独立一页的通知目的地（/?settings=storage）：导航时就落到那一页，先于首页分流与登录判断。
  router.beforeEach(settingsIntentLanding)

  // 插件自己的守卫（例如团队版收起的页面落到会话页）：在上面那一道之后、登录守卫之前，按插件顺序。
  for (const plugin of plugins) for (const guard of plugin.guards ?? []) router.beforeEach(guard)

  router.beforeEach((to) => {
    if (config.mock) return true
    if (to.meta.public || (to.name && PUBLIC_ROUTES.has(to.name as string))) return true
    const auth = useAuthStore()
    // ready 防护：main.ts 现在**在 bootstrap 完成后才 app.use(router)**（router.install 会立即发起首屏
    // 导航 + 跑本守卫），故正常进站时 ready 必为真、能据 isAuthed 正确重定向。这里仅作冗余防护——
    // 若守卫在 bootstrap 前被触发（测试直进等），放行避免「未判定先打回登录」，待 ready 后由后续导航再判。
    // 切忌把 router 的 use 放回 bootstrap 之前：那会让首屏守卫在 ready=false 时放行到首页且不再重导航，
    // 未登录用户永远卡在控制台不跳 /login（曾经的真机 bug）。
    if (!auth.ready) return true
    if (auth.isAuthed) return true
    // 窄屏上控制台整体交给手机应用：未登录的人在手机上打开云鸢，先把他送去登录页是错的——
    // 他此刻要的是「手机上用什么」，不是一个登录框（生产实测就是这样：手机上打开看到的是登录框）。
    // 放行后由 App.vue 渲染手机应用入口页；功能性页面（登录 / 回调 / 政策 / 帮助 / 邀请 / 支付回跳 /
    // 调试地址失效）与带着明确目的的地址不在此列，照旧要求登录——分享邀请正是靠这条链在手机上承接的。
    if (!consoleOpensHere() && !isMobileKept(to)) return true
    // 推广参数跟着去登录页：之后记来源时读的是登录页自己的地址，参数只留在 redirect 里就丢了。
    // 暂时连不上账号中心 / 本人在账号中心断开了本应用：把原因带给登录门，不当成普通未登录。
    const reason = auth.unreachable ? 'unreachable' : auth.loginReason
    return { name: 'login', query: { redirect: to.fullPath, ...(reason ? { reason } : {}), ...campaignQuery(to.query) } }
  })

  router.afterEach((to, _from, failure) => {
    if (!failure) trackMobileVisit(to)
  })

  // 埋点 page_view：导航完成后上报，page = 路由 name（稳定、不含 id/query 敏感值）。
  // 未登录路由无 account token → analytics 内部静默不发；mock 模式不上报。埋点失败绝不影响导航。埋点由版本给，没有就不报。
  router.afterEach((to, from) => {
    const analytics = analyticsHook()
    if (analytics && to.name && analytics.shouldTrack(to, from)) {
      analytics.pageView(String(to.name))
    }
  })

  return router
}
