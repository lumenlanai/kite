// 一项插件的「要你做的那件事」与「更多」菜单：详情的提示条按钮、详情标题行的「更多」、
// 「已下载」页签每一项的「更多」都从这里取，同一状态下三处给出的动作一致。
// 详情里那件事放在提示条上，「更多」不再重复；列表项没有提示条，那件事排在「更多」的第一项。
// editable 为假（团队里别人建的、自己没有管理权的自建项）时不给启停、编辑、删除。
import type { PopupMenuItem } from '../PopupMenu.vue'
import { isContentUpdate, type PluginView } from '../../api/plugins'
import type { PluginAct } from './PluginDetail.vue'
import { canMoveRun, connectTodo, machineGone, pt, unreadable, waitingForMachine } from './pluginText'

/** 版本号没变、只是内容变了的更新，按钮上不写版本号。 */
const upgradeLabel = (p: PluginView) => (isContentUpdate(p) ? pt('plugins.act.upgrade') : pt('plugins.act.upgradeTo', { v: p.availableVersion ?? '' }))

export interface PluginTodo { act: PluginAct; label: string }

/** 这一项此刻要你做的那件事；没有就是 null。 */
export function pluginTodo(p: PluginView): PluginTodo | null {
  if (!p.editable) return null
  if (p.kind === 'custom_guide') return p.state === 'disabled' ? { act: 'enable', label: pt('plugins.act.enable') } : null
  if (p.state === 'revoked') return { act: 'uninstall', label: pt('plugins.act.uninstall') }
  if (p.state === 'broken' || p.state === 'failed') {
    if (machineGone(p) && canMoveRun(p)) return { act: 'moveRun', label: pt('plugins.act.moveRun') }
    if (p.retryable) return { act: 'retry', label: pt('plugins.act.retry') }
    return { act: 'uninstall', label: pt(p.kind === 'package' ? 'plugins.act.uninstall' : 'plugins.act.remove') }
  }
  if (p.state === 'disabled') return { act: 'enable', label: pt('plugins.act.enable') }
  if (unreadable(p)) return { act: 'refresh', label: pt('plugins.act.refresh') }
  const conn = connectTodo(p)
  if (conn) return { act: conn.act, label: conn.label }
  // 管理员收回的连接本人连不回来，不给按钮。
  if (p.connection?.status === 'revoked') return null
  if (p.credentialState === 'needs_binding' || p.credentialState === 'expired' || p.credentialState === 'revoked') return { act: 'signin', label: pt('plugins.act.signin') }
  if (p.availableVersion) return { act: 'upgrade', label: upgradeLabel(p) }
  return null
}

/** 「更多」菜单。withTodo：把那件事排在第一项（列表项用）。删除类在最底、红字、分隔线下。 */
export function pluginMenu(p: PluginView, go: (a: PluginAct) => void, withTodo = false): PopupMenuItem[] {
  const todo = pluginTodo(p)
  const items: PopupMenuItem[] = []
  const add = (act: PluginAct, label: string, extra: Partial<PopupMenuItem> = {}) => {
    if (todo?.act === act && !withTodo) return
    if (items.some((i) => i.testid === `plugin-${act}`)) return
    items.push({ label, onClick: () => go(act), testid: `plugin-${act}`, ...extra })
  }
  if (withTodo && todo) add(todo.act, todo.label)
  if (p.kind === 'custom_guide') {
    if (p.editable) add('edit', pt('plugins.act.edit'))
  } else if (p.kind === 'custom_tools') {
    if (p.editable) { add('refresh', pt('plugins.act.refresh')); add('edit', pt('plugins.act.edit')) }
    add('records', pt('plugins.act.records'))
  } else {
    // 要你做的是连接账号或启用时，更新排在这里（停用的更新后仍停用）；要做的就是更新时由 add 去重。
    if (p.editable && p.availableVersion && (p.state === 'active' || p.state === 'installing' || p.state === 'disabled')) add('upgrade', upgradeLabel(p))
    if (p.editable && p.state !== 'revoked' && !p.availableVersion) add('checkUpdate', pt('plugins.act.checkUpdate'))
    add('records', pt('plugins.act.records'))
  }
  if (!p.editable) return items
  if (p.state !== 'revoked') {
    if (p.state === 'disabled') add('enable', pt('plugins.act.enable'), { separatorBefore: true })
    // 插件包只有在用时能停用：安装中、等待连接和没准备好的，服务端都不接受。
    // 等电脑上线的可以直接停用。
    else if (p.kind !== 'package' || p.state === 'active' || waitingForMachine(p)) add('disable', pt('plugins.act.disable'), { separatorBefore: true })
  }
  const del = p.kind === 'package' ? 'plugins.act.uninstall' : p.kind === 'custom_tools' ? 'plugins.act.remove' : 'plugins.act.delete'
  add('uninstall', pt(del), { danger: true, separatorBefore: !items.some((i) => i.separatorBefore) })
  return items
}
