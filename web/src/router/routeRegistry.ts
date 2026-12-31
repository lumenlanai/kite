// 路由登记表用于检查插件声明的路由是否在登记范围内。
//
// 控制台里每一条路由都必须在这里登记它是什么：
//   page     —— 一个真页面，必须说明用户从哪里走进来（entry），没有入口的页面就是「旧页」，会变成总漏斗；
//   redirect —— 一跳重定向（旧地址 / 兜底），不是页面；
//   dialog   —— 「当前页 + 弹框」的落地（dialogLanding），也不是页面。
// `routeRegistry.test.ts` 把本表与 router.getRoutes() 对账；页面取代旧页时，同一个 PR 要么删旧视图，
// 要么把旧路由改成一跳重定向，并改这张表。

import type { KitePlugin, RouteRow } from '@lumenlanai/kite-web'

// i18n-allow-block: 登记表里的 why / note 是写给开发者看的说明，不会出现在界面上
const ROUTE_REGISTRY: RouteRow[] = [
  { key: 'login', kind: 'page', entry: { via: 'link' } },
  { key: 'callback', kind: 'page', entry: { via: 'external', why: 'OAuth 回调地址' } },
  { key: 'mcp-oauth-callback', kind: 'page', entry: { via: 'external', why: 'MCP 服务网页登录授权的回调地址' } },
  { key: 'home', kind: 'page', entry: { via: 'link' }, note: '首页：按机器列表分流到行动页 / 设备页；列表没到时是「正在打开」占位页（router/home.ts）' },
  // 以下旧地址集中在 router/legacyRedirects.ts，每条注明来源、长期保留。
  // retired-path-allow-block: 登记旧地址的一跳重定向（legacyRedirects.ts），不是页面链接
  { key: '/fleet', kind: 'redirect', note: '旧机群页：落设备页（升级 / 接入 / 弹框意图各有落点）' },
  { key: '/machines', kind: 'redirect', note: '旧机器列表：落设备页' },
  { key: '/session', kind: 'redirect', note: '会话页退役（会话并进行动，v0.25.0）：?session= / ?sid= 落行动页并选中那个会话，?machine=&aside=files 落设备页打开文件，其余落行动页' },
  { key: '/machines/:id', kind: 'redirect', note: '旧单机详情：落设备页并选中那台' },
  { key: 'machine-files', kind: 'redirect' },
  { key: '/files', kind: 'redirect', note: '旧文件浏览页：落设备页打开那台机器的文件' },
  { key: '/archives/:id', kind: 'redirect', note: '旧归档回放页（v0.27.1 撤）：落行动页并按归档编号定位到对应会话（?locate=）' },
  { key: '/memory', kind: 'redirect', note: '旧记忆页：落知识页记忆分页' },
  { key: '/archives', kind: 'redirect', note: '旧归档页（v0.27.1 撤）：落行动页；带 ?archive= 的定位到对应会话' },
  { key: '/ops', kind: 'redirect', note: '旧运维页：落 /apps/ops，参数原样带过去（?service= / ?tab= / ?connect=&card= / ?terminal=&server=）' },
  { key: '/debug', kind: 'redirect', note: '旧调试页：落 /apps/debug-pages，参数与锚点原样带过去（?ask=）' },
  // retired-path-allow-block-end
  { key: 'debug-unavailable', kind: 'page', entry: { via: 'external', why: '调试隧道子域失效后的落地说明' } },
  { key: '/shares', kind: 'dialog' },
  { key: 'invite', kind: 'page', entry: { via: 'external', why: '分享邀请链接' } },
  { key: '/privacy/rights', kind: 'dialog' },
  { key: '/security', kind: 'dialog' },
  { key: '/notify-settings', kind: 'dialog' },
  { key: 'agent-auth', kind: 'page', entry: { via: 'external', why: '生态应用把用户导来授权' } },
  { key: 'agent-access', kind: 'page', entry: { via: 'link' }, note: '窄屏整页；桌面是设置弹框「智能体接入」' },
  { key: 'authz', kind: 'page', entry: { via: 'link' }, note: '窄屏整页（进来即打开「等你决定」）；桌面落到 /trust?section=pending（授权管理 + 打开「等你决定」）' },
  { key: '/waiting', kind: 'dialog' }, // retired-path-ok: 登记旧地址的落地方式，不是页面链接
  { key: 'actions', kind: 'page', entry: { via: 'nav' } },
  { key: 'knowledge', kind: 'page', entry: { via: 'nav' } },
  { key: 'automations', kind: 'page', entry: { via: 'nav' }, note: '自动化：顶栏紧跟「会话」；通知与「等你决定」里的自动化确认卡用 ?automation=&run= 落到某一次运行' },
  { key: 'app', kind: 'page', entry: { via: 'nav' }, note: '应用页 /apps/{名字}/…：顶栏上的应用（含自带的「运维」），界面在沙箱框架里；顶栏显示、顺序与首页是账号偏好' },
  { key: 'apps', kind: 'page', entry: { via: 'link' }, note: '应用管理独立页：复用设置「应用」页签的目录 / 已下载 / 详情视图，顶栏调整与全页入口或设置里「全页打开」进入' },
  { key: 'trust', kind: 'page', entry: { via: 'nav' } },
  { key: 'audit', kind: 'page', entry: { via: 'link' }, note: '窄屏整页；桌面落到 /trust?section=audit' },
  { key: '/delegations', kind: 'redirect' }, // retired-path-ok: 登记旧地址的落地方式，不是页面链接
  { key: '/call-audit', kind: 'redirect' },
  { key: '/:pathMatch(.*)*', kind: 'redirect', note: '兜底' },
]
// i18n-allow-block-end

export function registryFor(plugins: KitePlugin[]): RouteRow[] {
  const rows = [...ROUTE_REGISTRY]
  if (plugins.some((plugin) => plugin.routeComponents?.policy)) {
    rows.push({ key: 'policy', kind: 'page', entry: { via: 'link' } })
  }
  return [...rows, ...plugins.flatMap((plugin) => plugin.registry ?? [])]
}
