import type { PluginAppPermission, PluginPermissionChoices } from '../../wire/plugins'

/** 已经选过的几项；还没决定的不带。 */
export const permissionChoices = (items: PluginAppPermission[]): PluginPermissionChoices['choices'] =>
  Object.fromEntries(items.filter((x) => x.state !== 'pending').map((x) => [x.id, x.state === 'allowed' ? 'allow' : 'deny'] as const))
/** 还有几项没选。 */
export const undecided = (items: PluginAppPermission[], choices: PluginPermissionChoices['choices']) => items.filter((x) => !choices[x.id]).length
