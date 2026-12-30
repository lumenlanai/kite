// 手机上哪些页面由云鸢自己渲染，哪些整体交给手机应用。
//
// 窄屏的控制台早已整体交给手机应用，但「整体」不能连**功能性页面**一起吞掉——那几页在手机上恰恰最常被打开：
// 隐私政策与服务条款是合规内容（在生产上实测被吞过，手机上根本读不到）；分享邀请多半就是微信里点开的；
// 登录与回调是承接邀请的必经一步；支付回跳在手机上比桌面更常见；调试地址失效那一页本身就是给
// 「点开一条打不开的链接」的人看的。
//
// 还有一类是带着明确目的的地址（某张等你决定的卡、某条密钥请求、要连的某项服务）：没有这个目的时照旧交给手机应用，带着就由云鸢办完。
//
// 判定必须只有一处：登录守卫、选外壳（App.vue 据外壳决定挂哪些弹框）都用 isMobileKept 的结果，各写一份清单的话，
// 某一天一定会分叉成「守卫把人送去登录，而登录页在手机上又被换成了下载页」这种谁都说不清的死循环。
import { shallowRef } from 'vue'
import type { LocationQuery, RouteLocationNormalized } from 'vue-router'
import { kiteCap, shellsHook, type MobileLink } from '@lumenlanai/kite-web/hooks'
import { isNarrowViewport } from '../composables/useViewport'

const MOBILE_KEPT_ROUTES = new Set([
  'devices',
  'devices-pair',
  'authz',
  'agent-auth',
  'agent-access',
  'login',
  'callback',
  'mcp-oauth-callback',
  'policy',
  'help',
  'debug-unavailable',
  'invite',
  // 创作台（CZ0 v2）：创作者多半从手机上的分享链接进来，整页在手机上可用。
  'create',
])

// 核心自己带目的的地址；版本的页面用 shells.mobileLinks 登记，写法相同。
// 应用页是一条路由带全部应用，核心的运维链接另按应用名限定。
const MOBILE_LINKS: readonly (MobileLink & { app?: string })[] = [
  { name: 'home', query: { dialog: 'waiting' } },
  { name: 'app', app: 'ops', query: { connect: '', card: '' } },
  { name: 'app', app: 'debug-pages', query: {} },
]

type Target = Pick<RouteLocationNormalized, 'name'> & Partial<Pick<RouteLocationNormalized, 'path' | 'query' | 'params'>>

function hasPurpose(name: unknown, query: LocationQuery, app?: unknown): boolean {
  const links: readonly (MobileLink & { app?: string })[] = [...MOBILE_LINKS, ...(shellsHook().mobileLinks ?? [])]
  return links.some((link) => link.name === name && (!link.app || link.app === app) && Object.entries(link.query).every(([key, prefix]) => {
    const value = query[key]
    return typeof value === 'string' && !!value && value.startsWith(prefix)
  }))
}

// 目的只写在查询参数里，页面处理后随即抹掉：导航完成时记下这次访问，同一路径上一直算数；换了路径或刷新就不再算。
const visit = shallowRef<{ path: string; fullPath: string; done: boolean } | null>(null)

/** 导航完成后调用（路由的 afterEach）。 */
export function trackMobileVisit(to: RouteLocationNormalized): void {
  if (hasPurpose(to.name, to.query, to.params.name)) visit.value = { path: to.path, fullPath: to.fullPath, done: false }
  else if (visit.value?.path !== to.path) visit.value = null
}

/** 这个部署的窄屏控制台交给手机应用（有手机应用页，且没有要求窄屏保留控制台）。 */
export function handsOffToApp(): boolean {
  return !!shellsHook().zhaoye && !kiteCap('narrowKeepsConsole')
}

/** 这个路由在窄屏下仍由云鸢自己渲染（true），还是交给手机应用入口页（false）。只看路由名与查询参数。 */
export function isMobileKeptRoute(name: unknown, query: LocationQuery = {}, app?: unknown): boolean {
  return typeof name === 'string' && (MOBILE_KEPT_ROUTES.has(name) || !!shellsHook().mobileRoutes?.includes(name) || hasPurpose(name, query, app))
}

/** 同上，并算上「这次访问是带着目的来的、参数已经处理掉」。守卫与外壳都用它。 */
export function isMobileKept(to: Target): boolean {
  return isMobileKeptRoute(to.name, to.query, to.params?.name) || (!!visit.value && visit.value.path === to.path)
}

/** 窄屏保留下来的地址里，只办「等你决定」、背后不放页面的：带卡来的首页，或目的已经办完的页面。 */
export function isWaitingOnly(to: Target): boolean {
  return to.name === 'home' || (!!visit.value?.done && visit.value.path === to.path)
}

/** 手机上带着目的来的页面办完（或放弃）了：页面收起，只剩「等你决定」。不是这种访问时返回 false，什么都不做。 */
export function finishMobileVisit(): boolean {
  if (!visit.value || consoleOpensHere()) return false
  visit.value = { ...visit.value, done: true }
  return true
}

/** 这块屏幕上打得开控制台页面；手机上交给手机应用的部署打不开。 */
export function consoleOpensHere(): boolean {
  return !handsOffToApp() || !isNarrowViewport()
}

/** 登录中途失效时要回到的地址：带着目的来的，回到带参数的原地址。 */
export function returnAddress(cur: RouteLocationNormalized): string {
  return visit.value?.path === cur.path && !consoleOpensHere() ? visit.value.fullPath : cur.fullPath
}
