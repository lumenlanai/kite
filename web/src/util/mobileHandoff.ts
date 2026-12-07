// 手机上哪些页面由云鸢自己渲染，哪些整体交给手机应用。
//
// 窄屏的控制台早已整体交给手机应用，但「整体」不能连**功能性页面**一起吞掉——那几页在手机上恰恰最常被打开：
// 隐私政策与服务条款是合规内容（在生产上实测被吞过，手机上根本读不到）；分享邀请多半就是微信里点开的；
// 登录与回调是承接邀请的必经一步；支付回跳在手机上比桌面更常见；调试地址失效那一页本身就是给
// 「点开一条打不开的链接」的人看的。
//
// 判定必须只有一处：App.vue 决定渲染什么、路由守卫决定要不要先送去登录，两处若各写一份清单，
// 某一天一定会分叉成「守卫把人送去登录，而登录页在手机上又被换成了下载页」这种谁都说不清的死循环。
import { shellsHook } from '@lumenlanai/kite-web/hooks'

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

// isMobileKeptRoute 报告这个路由在窄屏下仍由云鸢自己渲染（true），还是交给手机应用入口页（false）。
export function isMobileKeptRoute(name: unknown): boolean {
  return typeof name === 'string' && (MOBILE_KEPT_ROUTES.has(name) || !!shellsHook().mobileRoutes?.includes(name))
}
