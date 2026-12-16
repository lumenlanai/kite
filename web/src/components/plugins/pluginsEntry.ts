// 插件入口放在哪（D-PLUG v4 §6.0 待用户定）：'page' = 顶栏「插件」整页（推荐），'settings' = 设置弹框里的「插件」页签。
// 调试页上用 ?entry=settings / ?entry=page 切换并记在本标签页里，好让用户两种都点一遍；用户定了之后删掉本文件和没选中的外壳，
// 所有指向插件的链接都走 pluginsLink()，换入口只改这一处。
import type { LocationQueryRaw, RouteLocationRaw } from 'vue-router'

export type PluginsEntry = 'page' | 'settings'
export const PLUGINS_PATH = '/plugins'
const KEY = 'kite.dev.pluginsEntry'

export function pluginsEntry(): PluginsEntry {
  if (!import.meta.env.DEV || typeof window === 'undefined') return 'page'
  const q = new URLSearchParams(window.location.search).get('entry')
  if (q === 'page' || q === 'settings') sessionStorage.setItem(KEY, q)
  return sessionStorage.getItem(KEY) === 'settings' ? 'settings' : 'page'
}

/** 去插件那里（可带 plugin / add / own / open / focus 等深链参数）。settings 入口留在当前页、在上面开设置弹框。 */
export function pluginsLink(q: LocationQueryRaw = {}, here?: { path: string; query: LocationQueryRaw }): RouteLocationRaw {
  if (pluginsEntry() === 'page') return { path: PLUGINS_PATH, query: q }
  return { path: here?.path ?? '/', query: { ...(here?.query ?? {}), settings: 'plugins', ...q } }
}
