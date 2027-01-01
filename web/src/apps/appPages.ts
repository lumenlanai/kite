// 应用里后来才有的页面：装着的版本低于这里写的，先请用户更新。以及行动应用可见的页签。
import { pluginSettingsTab, settingsTabVisible } from '../kite-core/surface'

const PAGES: readonly { app: string; paths: readonly string[]; minVersion: string }[] = [
  { app: 'action-insights', paths: ['/dispatch', '/rules'], minVersion: '1.1.0' },
]

/** 预发布版（1.1.0-rc1）按它对应的正式版算。 */
function olderThan(version: string, min: string): boolean {
  const parts = (v: string) => v.replace(/^v/, '').split(/[-+]/)[0]!.split('.').map((n) => Number(n) || 0)
  const [have, need] = [parts(version), parts(min)]
  for (let i = 0; i < 3; i++) if ((have[i] ?? 0) !== (need[i] ?? 0)) return (have[i] ?? 0) < (need[i] ?? 0)
  return false
}

/** 自带的运维应用从这一版起，算不准费用没开机时会自己说清原因。 */
export const tellsUnpricedStart = (app: string, source: string, version: string) => app === 'ops' && source === 'builtin' && !!version && !olderThan(version, '1.1.4')

/** 装着的这一版还没有这一页。 */
export function pageNeedsUpdate(app: string, path: string, version: string): boolean {
  return PAGES.some((p) => p.app === app && p.paths.some((x) => path === x || path.startsWith(`${x}/`)) && olderThan(version, p.minVersion))
}

const TABS = [{ page: 'dispatch', settings: 'dispatchPolicy' }, { page: 'rules', settings: 'rules' }] as const

/** 行动应用可见的页签：这个版本收起的、已经自带这一页的都不出现。别的应用没有这一项。 */
export function visibleAppPages(app: string): { pages?: string[] } {
  if (app !== 'action-insights') return {}
  return { pages: TABS.filter((x) => settingsTabVisible(x.settings) && !pluginSettingsTab(x.settings)).map((x) => x.page) }
}
