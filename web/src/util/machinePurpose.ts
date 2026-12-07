// 电脑用途：账号自建的标签，一台电脑可以有多个，任一个打开「不派活」这台就不接新会话 / 派活。
// 事实只认 relay 随机群快照下发的三项：purposes（带各自的 noDispatch）、dispatchable（relay 算好的结论）、
// purposesUnknown（relay 暂时读不到这台的用途）。界面不自己推导可不可派活，也不把「读不到」当成「没指定」。
import { t } from '../i18n'
import type { Machine, MachinePurpose } from '../wire/view'

type PurposeFacts = Pick<Machine, 'purposes' | 'dispatchable' | 'purposesUnknown'>

export function purposesOf(m: Pick<Machine, 'purposes'>): MachinePurpose[] {
  return m.purposes ?? []
}

/** 界面上显示哪一态：读不到用途单独成一态，既不归到「未指定」，也不算可派活。 */
export type PurposeShown = 'tagged' | 'none' | 'unknown'
export function purposeShown(m: PurposeFacts): PurposeShown {
  if (m.purposesUnknown) return 'unknown'
  return purposesOf(m).length ? 'tagged' : 'none'
}

/** 能不能在这台电脑上开新会话 / 接派活。读不到用途时先不当成可派活；没有任何用途的电脑可以派。 */
export function machineDispatchable(m: PurposeFacts): boolean {
  if (m.purposesUnknown) return false
  return m.dispatchable !== false
}

/** 预置的三条按界面语言叫（服务端不带账号语言）；自建的用户起什么名就是什么名。 */
export function purposeLabel(p: Pick<MachinePurpose, 'name' | 'preset'>): string {
  return p.preset ? t(`dev.kind.${p.preset}` as never) : p.name
}

/** 标签配色：预置三条各一色，自建的一色。 */
export function purposeTone(p: Pick<MachinePurpose, 'preset'>): 'dev' | 'env' | 'prod' | 'custom' {
  return p.preset || 'custom'
}
