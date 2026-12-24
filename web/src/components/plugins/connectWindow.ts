// 授权页的等待窗口：浏览器只放行点击当下打开的窗口，所以点「安装并连接账号」的那一下就先打开，装好后再换成授权页。
// 一次只有一个；装失败、装好后不用授权、或人离开了，都把它关掉。
import type { PluginConnectMethod } from '../../wire/plugins'
import { pt } from './pluginText'

let held: Window | null = null
/** 只在那个窗口自己的会话存储里记一笔「是云鸢打开的」，不含授权地址等任何内容。 */
const MARK = 'kite.connectWindow'

/** 默认选中的方式：第一种现在能用的；都用不了就是第一种。 */
export const firstMethod = (all: PluginConnectMethod[]) => all.find((m) => !m.unavailable) ?? all[0]
/** 这种方式点下去就能打开授权页（授权登录、能用、应用也登记好了）。 */
export const canAuthorize = (m?: PluginConnectMethod) => m?.kind === 'oauth' && !m.unavailable && (!m.app || m.app.ready)

/** 必须在点击处理里同步调用；被浏览器拦下时返回 null。 */
export function openWaiting(): Window | null {
  const w = window.open('', '_blank')
  if (w) { w.document.title = pt('plugins.connect.opening'); w.document.body.textContent = pt('plugins.connect.opening') }
  try { w?.sessionStorage.setItem(MARK, '1') } catch { /* 记不下就不自动关，照常跳回设置 */ }
  return w
}
/** 当前窗口是不是云鸢为授权打开的；只认一次，留下来接着用的窗口之后就是普通窗口。 */
export function takeOwnMark(): boolean {
  try { const own = sessionStorage.getItem(MARK) === '1'; sessionStorage.removeItem(MARK); return own } catch { return false }
}
export function holdConnectWindow(): void { dropConnectWindow(); held = openWaiting() }
export function takeConnectWindow(): Window | null { const w = held; held = null; return w }
export function dropConnectWindow(): void { takeConnectWindow()?.close() }
