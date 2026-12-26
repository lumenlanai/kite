import type { RouteLocationNormalizedLoaded } from 'vue-router'
import { config } from '../api/config'
import { handsOffToApp, isMobileKept, isWaitingOnly } from '../util/mobileHandoff'
import { shellsHook } from '@lumenlanai/kite-web/hooks'

// App.vue 挂哪一个外壳：判断顺序就是原先 App.vue 里 v-if 链的顺序。
//   gate     登录门页（含授权页）：整页，不套任何壳；
//   creator  创作台：独立界面，不套控制台顶栏，桌面与手机同一套（路由 meta.shell === 'creator'，版本给了创作台）；
//   手机应用窄屏的控制台整体交给手机应用下载页（版本给了手机应用页）；
//   waiting  窄屏上只办「等你决定」：背后是空白底（带卡来的首页、办完了的带目的页面）；
//   narrow   窄屏上云鸢自己渲染的功能页（政策、邀请、登录回调、支付回跳……，清单见 util/mobileHandoff.ts）；
//   console  桌面控制台。
export type ShellKind = 'gate' | 'creator' | 'zhaoye' | 'waiting' | 'narrow' | 'console'

type RouteLike = Pick<RouteLocationNormalizedLoaded, 'name' | 'meta'> & Partial<Pick<RouteLocationNormalizedLoaded, 'path' | 'query' | 'params'>>

export function shellOf(route: RouteLike, narrow: boolean): ShellKind {
  if (route.meta.gate || route.name === 'agent-auth' || (!config.mock && (route.name === 'login' || route.name === 'callback'))) return 'gate'
  const shells = shellsHook()
  if (route.meta.shell === 'creator' && shells.creator) return 'creator'
  // 内网团队版没有手机应用：窄屏照样是同一个控制台（顶栏收进「更多」），不分流到下载页。
  if (narrow && handsOffToApp()) {
    if (!isMobileKept(route)) return 'zhaoye'
    return isWaitingOnly(route) ? 'waiting' : 'narrow'
  }
  return 'console'
}

declare module 'vue-router' {
  interface RouteMeta {
    /** 这个路由用哪个外壳；没写就是控制台。 */
    shell?: 'creator'
    /** 不带控制台外壳的单页（初始化、登录这类），演示模式下也一样。 */
    gate?: true
    /** 不需要登录就能打开。 */
    public?: true
  }
}
