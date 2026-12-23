// 授权页的等待窗口：浏览器只放行点击当下打开的窗口，所以点「安装并连接账号」的那一下就先打开，装好后再换成授权页。
// 一次只有一个；装失败、装好后不用授权、或人离开了，都把它关掉。
import type { PluginConnectMethod } from '../../wire/plugins'
import { pt } from './pluginText'

let held: Window | null = null

/** 默认选中的方式：第一种现在能用的；都用不了就是第一种。 */
export const firstMethod = (all: PluginConnectMethod[]) => all.find((m) => !m.unavailable) ?? all[0]
/** 这种方式点下去就能打开授权页（授权登录、能用、应用也登记好了）。 */
export const canAuthorize = (m?: PluginConnectMethod) => m?.kind === 'oauth' && !m.unavailable && (!m.app || m.app.ready)

/** 必须在点击处理里同步调用；被浏览器拦下时返回 null。 */
export function openWaiting(): Window | null {
  const w = window.open('', '_blank')
  if (w) { w.document.title = pt('plugins.connect.opening'); w.document.body.textContent = pt('plugins.connect.opening') }
  return w
}
export function holdConnectWindow(): void { dropConnectWindow(); held = openWaiting() }
export function takeConnectWindow(): Window | null { const w = held; held = null; return w }
export function dropConnectWindow(): void { takeConnectWindow()?.close() }
