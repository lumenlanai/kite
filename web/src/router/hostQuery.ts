// 宿主自己用来「打开某个界面」的地址参数键（一次性意图）：设置弹框、等你决定、通知中心、密钥请求、插件页深链。
// 全站只在这里写一份：宿主各处读它，应用的 kite/navigate 不许带它，下发给应用的路由里也要剔掉它。
export const HOST_QUERY = {
  settings: 'settings',
  dialog: 'dialog',
  dialogFocus: 'dialogFocus',
  notification: 'notification',
  notify: 'notify',
  request: 'request',
} as const

/** 插件页深链参数（?plugin=…&add=…&confirm=…&url=… 等）。 */
export const PLUGIN_DEEP_KEYS = ['plugin', 'mcp', 'focus', 'add', 'category', 'confirm', 'own', 'open', 'tab', 'url'] as const

/** 保险箱页深链参数：定位到某一份并打开更换框，按条目编号或用它的插件编号找。 */
export const VAULT_DEEP_KEYS = ['vaultItem', 'vaultPlugin'] as const

const RESERVED = new Set<string>([...Object.values(HOST_QUERY), ...PLUGIN_DEEP_KEYS, ...VAULT_DEEP_KEYS])

/** 这个键是不是宿主保留的。 */
export const isHostReservedQuery = (key: string): boolean => RESERVED.has(key)
