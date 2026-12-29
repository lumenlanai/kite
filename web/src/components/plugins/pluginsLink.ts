// 指向插件 / 应用的链接只走这里：插件在设置弹框的「插件」页签，应用在「应用」页签（独立全页是 /apps）；
// 由 App.vue 打开设置弹框并定位到对应页签；其余参数（plugin / item / add / own / open / focus / tab / category 等深链）原样带上，由 usePluginsHub 读取后抹掉。
import type { LocationQueryRaw, RouteLocationRaw } from 'vue-router'

/** 去插件那里（可带深链参数）。here 给出时留在那一页、在上面开设置弹框；不给时落首页再开。 */
export function pluginsLink(q: LocationQueryRaw = {}, here?: { path: string; query: LocationQueryRaw }): RouteLocationRaw {
  return { path: here?.path ?? '/', query: { ...(here?.query ?? {}), settings: 'plugins', ...q } }
}

/** 去应用那里（默认设置弹框的「应用」页签；已经在 /apps 全页时留在全页）。
 * compat: T-40 旧插件深链 ?settings=plugins&plugin=<appId> 由 App.vue 单条确认后落到 ?settings=apps&item=<id>，这里给新入口用。 */
export function appsLink(q: LocationQueryRaw = {}, here?: { path: string; query: LocationQueryRaw }): RouteLocationRaw {
  if (here?.path === '/apps') return { path: '/apps', query: { ...(here.query ?? {}), ...q } }
  return { path: here?.path ?? '/', query: { ...(here?.query ?? {}), settings: 'apps', ...q } }
}
