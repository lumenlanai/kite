// 指向插件的链接只走这里（D-PLUG v4.3 §6.0）：插件在设置弹框的「插件」页签里，链接一律是「当前页 + ?settings=plugins」，
// 由 App.vue 打开设置弹框并定位到插件；其余参数（plugin / add / own / open / focus / tab / category 等深链）原样带上，由 usePluginsHub 读取后抹掉。
import type { LocationQueryRaw, RouteLocationRaw } from 'vue-router'

/** 去插件那里（可带深链参数）。here 给出时留在那一页、在上面开设置弹框；不给时落首页再开。 */
export function pluginsLink(q: LocationQueryRaw = {}, here?: { path: string; query: LocationQueryRaw }): RouteLocationRaw {
  return { path: here?.path ?? '/', query: { ...(here?.query ?? {}), settings: 'plugins', ...q } }
}
