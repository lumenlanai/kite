import type { PluginView } from '../../api/plugins'
import type { PluginAppPermission, PluginPermissionChoices } from '../../wire/plugins'

/** 已经选过的几项；还没决定的不带。 */
export const permissionChoices = (items: PluginAppPermission[]): PluginPermissionChoices['choices'] =>
  Object.fromEntries(items.filter((x) => x.state !== 'pending').map((x) => [x.id, x.state === 'allowed' ? 'allow' : 'deny'] as const))
/** 要先允许另一项才算数的权限：能操作先得能查看。 */
export const PERMISSION_NEEDS: Partial<Record<PluginAppPermission['id'], PluginAppPermission['id']>> = { ops_act: 'ops_view' }
/** 选一项之后的整份选择：它不允许了，靠它的那几项跟着不允许，重新允许时不会自己恢复。 */
export function withChoice(items: PluginAppPermission[], choices: PluginPermissionChoices['choices'], id: PluginAppPermission['id'], v: 'allow' | 'deny'): PluginPermissionChoices['choices'] {
  const next = { ...choices, [id]: v }
  if (v === 'deny') for (const x of items) if (PERMISSION_NEEDS[x.id] === id) next[x.id] = 'deny'
  return next
}
/** 申请了权限、这个人一项都还没选过。 */
export const neverAsked = (p: PluginView) => !!p.permissions.app?.length && p.permissions.app.every((x) => x.state === 'pending')
/** 还有几项没选。 */
export const undecided = (items: PluginAppPermission[], choices: PluginPermissionChoices['choices']) => items.filter((x) => !choices[x.id]).length
