// 应用用到的插件：每种状态说什么、下一步能做什么、去哪里做，只写在这一处。
// 安装确认、应用详情、「还没准备好」那一页都从这里取，同一状态三处说法一致。
import type { LocationQueryRaw } from 'vue-router'
import { t, type MessageKey } from '../../i18n'
import { lt, opsList } from '../../util/opsFormat'
import type { PluginAffectedApp, PluginDependency, PluginView } from '../../wire/plugins'

export type DepAct = 'install' | 'enable' | 'connect' | 'update' | 'remove' | 'moveRun' | 'fix'
/** 安装进行到哪一步：只在安装确认里有。 */
export type DepRun = 'waiting' | 'running' | 'done' | 'failed'

const ACTS: Partial<Record<PluginDependency['state'], DepAct>> = {
  missing: 'install', untrusted: 'remove', outdated: 'update', disabled: 'enable', failed: 'fix',
  machine_offline: 'moveRun', not_connected: 'connect', tools_missing: 'update',
}
export function depAct(d: PluginDependency): DepAct | null {
  const act = ACTS[d.state]
  return act && (act === 'install' || d.installId) ? act : null
}

/** 插件失败（state=failed）时依赖列表要写安装失败，不再沿用服务端按「先停用」给的 disabled；成功可用的状态照旧。 */
export function withInstalledState(items: PluginDependency[], installed?: Pick<PluginView, 'installId' | 'state'>[]): PluginDependency[] {
  const failed = new Set((installed ?? []).filter((p) => p.state === 'failed').map((p) => p.installId))
  if (!failed.size) return items
  return items.map((d): PluginDependency => (d.installId && failed.has(d.installId) && d.state !== 'ready' ? { ...d, state: 'failed' } : d))
}

/** 插件目录此刻的样子：读得到、没设置、读不到。读不到时不说成「目录里没有」。 */
export type CatalogState = 'ok' | 'none' | 'down'
/** 现在是什么情况，一句话。 */
export function depReason(d: PluginDependency, updateFirst = false, catalog: CatalogState = 'ok'): string {
  if (d.state === 'not_in_catalog' && catalog !== 'ok') return t(catalog === 'none' ? 'apps.dep.state.noCatalog' : 'apps.dep.state.catalogDown')
  if (updateFirst) return t('apps.dep.state.update_first')
  if (d.state === 'machine_offline' && !d.machineName) return t('apps.dep.state.machineGone')
  return t(`apps.dep.state.${d.state}` as MessageKey, { machine: d.machineName ?? '', list: opsList((d.missingTools ?? []).map(lt)) })
}

/** 那一步在设置 · 插件的哪个界面做（深链参数）。启用不改别的，由调用处直接办。 */
export function depQuery(d: PluginDependency, act: Exclude<DepAct, 'enable'>): LocationQueryRaw {
  if (act === 'install') return { add: 'install', plugin: d.plugin }
  return act === 'fix' ? { plugin: d.installId } : { plugin: d.installId, open: ({ connect: 'connect', update: 'upgrade', remove: 'uninstall', moveRun: 'runOn' } as const)[act] }
}

/** 受影响的应用：打不开，或少了哪些功能。 */
export const effectText = (a: PluginAffectedApp) =>
  a.effect === 'blocked' ? t('apps.dep.effect.blocked') : a.lostTools?.length ? t('apps.dep.effect.lost', { list: opsList(a.lostTools.map(lt)) }) : t('apps.dep.effect.limited')
