// 「添加设备」四张能力卡片的矩阵：四种设备 × 五个维度，单一来源（卡片、文案测试、视觉门都读这里）。
// ✓ = 是 / 能，— = 否 / 不能；note 是灰色短说明。语音助手设备桌面不在这里（它是另一个按钮）。
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import type { ChoiceArt, ChoiceOption, ChoiceRow } from '../common/choiceCards'
import sceneComputer from '../../assets/devices/scenes/computer.svg'
import sceneCloudHost from '../../assets/devices/scenes/cloud-host.svg'
import sceneCloudServer from '../../assets/devices/scenes/cloud-server.svg'
import sceneContainer from '../../assets/devices/scenes/container.svg'
import { DEVICE_KIND_MARK } from './deviceKindMarks'

export type DeviceKind = 'computer' | 'cloud_host' | 'cloud_server' | 'container' | 'team_workspace'
export type DeviceDim = 'chat' | 'run' | 'terminal' | 'noServer' | 'noInstall'

export interface MatrixCell { mark: 'yes' | 'no'; noteKey?: MessageKey }

/** 卡片从左到右的顺序。 */
export const DEVICE_KIND_ORDER: readonly DeviceKind[] = ['computer', 'cloud_host', 'cloud_server', 'container']

export const DEVICE_KIND_DIMENSIONS: readonly { key: DeviceDim; labelKey: MessageKey }[] = [
  { key: 'chat', labelKey: 'dev.cap.chat' },
  { key: 'run', labelKey: 'dev.cap.run' },
  { key: 'terminal', labelKey: 'dev.cap.terminal' },
  { key: 'noServer', labelKey: 'dev.cap.noServer' },
  { key: 'noInstall', labelKey: 'dev.cap.noInstall' },
]

export const DEVICE_KIND_MATRIX: Record<DeviceKind, Record<DeviceDim, MatrixCell>> = {
  computer: {
    chat: { mark: 'yes' },
    run: { mark: 'yes' },
    terminal: { mark: 'yes' },
    noServer: { mark: 'yes', noteKey: 'dev.cap.noServer.computer' },
    noInstall: { mark: 'no', noteKey: 'dev.cap.noInstall.computer' },
  },
  cloud_host: {
    chat: { mark: 'yes', noteKey: 'dev.cap.chat.cloudHost' },
    run: { mark: 'yes' },
    terminal: { mark: 'yes' },
    noServer: { mark: 'no', noteKey: 'dev.cap.noServer.cloud' },
    noInstall: { mark: 'no', noteKey: 'dev.cap.noInstall.cloudHost' },
  },
  cloud_server: {
    chat: { mark: 'no', noteKey: 'dev.cap.chat.cloudServer' },
    run: { mark: 'yes', noteKey: 'dev.cap.run.cloudServer' },
    terminal: { mark: 'yes' },
    noServer: { mark: 'no', noteKey: 'dev.cap.noServer.cloud' },
    noInstall: { mark: 'yes', noteKey: 'dev.cap.noInstall.cloudServer' },
  },
  // 内网团队版的工作空间：不在「添加设备」的卡片里出现（不进 DEVICE_KIND_ORDER），这里只为类型完整。
  team_workspace: {
    chat: { mark: 'yes' },
    run: { mark: 'yes' },
    terminal: { mark: 'no' },
    noServer: { mark: 'yes' },
    noInstall: { mark: 'no' },
  },
  container: {
    chat: { mark: 'yes', noteKey: 'dev.cap.chat.container' },
    run: { mark: 'yes' },
    terminal: { mark: 'no' },
    noServer: { mark: 'yes', noteKey: 'dev.cap.noServer.container' },
    noInstall: { mark: 'no', noteKey: 'dev.cap.noInstall.container' },
  },
}

/** 每种设备的卡名、卡底按钮、费用行用到的文案键。 */
export const DEVICE_KIND_COPY: Record<DeviceKind, { name: MessageKey; cta: MessageKey; fee: MessageKey; feeSub?: MessageKey }> = {
  computer: { name: 'dev.card.computer.name', cta: 'dev.card.computer.cta', fee: 'dev.card.fee.free' },
  cloud_host: { name: 'dev.card.cloudHost.name', cta: 'dev.card.cloudHost.cta', fee: 'dev.card.fee.free', feeSub: 'dev.card.fee.vendor' },
  cloud_server: { name: 'dev.card.cloudServer.name', cta: 'dev.card.cloudServer.cta', fee: 'dev.card.fee.free', feeSub: 'dev.card.fee.vendor' },
  container: { name: 'dev.card.container.name', cta: 'dev.card.container.cta', fee: 'dev.card.fee.container', feeSub: 'dev.card.fee.containerModel' },
  team_workspace: { name: 'team.dev.kind.workspace', cta: 'team.dev.kind.workspace', fee: 'team.dev.kind.workspace' },
}

/** 矩阵与卡片文案引用的全部键（文案测试逐个核对中英都在）。 */
export function deviceKindMatrixKeys(): MessageKey[] {
  const keys = new Set<MessageKey>(DEVICE_KIND_DIMENSIONS.map((d) => d.labelKey))
  for (const kind of DEVICE_KIND_ORDER) {
    for (const cell of Object.values(DEVICE_KIND_MATRIX[kind])) if (cell.noteKey) keys.add(cell.noteKey)
    const c = DEVICE_KIND_COPY[kind]
    keys.add(c.name)
    keys.add(c.cta)
    keys.add(c.fee)
    if (c.feeSub) keys.add(c.feeSub)
  }
  return [...keys]
}

/** 每种设备卡顶的场景条与卡名前的标志（标志与设备页同一份 SVG）；配色名就是设备种类，对到 kite.css 的 --dk-* 。 */
export const DEVICE_KIND_ART: Record<DeviceKind, ChoiceArt> = {
  computer: { src: sceneComputer, mark: DEVICE_KIND_MARK.computer, tone: 'computer' },
  cloud_host: { src: sceneCloudHost, mark: DEVICE_KIND_MARK.cloud_host, tone: 'cloud_host' },
  cloud_server: { src: sceneCloudServer, mark: DEVICE_KIND_MARK.cloud_server, tone: 'cloud_server' },
  container: { src: sceneContainer, mark: DEVICE_KIND_MARK.container, tone: 'container' },
  team_workspace: { src: sceneContainer, mark: DEVICE_KIND_MARK.team_workspace, tone: 'container' },
}

export interface DeviceCardState {
  /** 深链 ?add=<kind> 指定、要强调的那张。 */
  emphasized?: DeviceKind | ''
  /** 容器的单价（来自能力位）；缺省不显示价格行。 */
  containerPrice?: { points: number; minutes: number } | null
}

/** 把矩阵铺成 ChoiceCards 要的选项；kinds 决定显示哪几张（部署开关关掉的不传）。 */
export function deviceKindOptions(kinds: readonly DeviceKind[], state: DeviceCardState = {}): ChoiceOption[] {
  return kinds.map((kind) => {
    const copy = DEVICE_KIND_COPY[kind]
    const rows: ChoiceRow[] = DEVICE_KIND_DIMENSIONS.map((d) => {
      const cell = DEVICE_KIND_MATRIX[kind][d.key]
      return { key: d.key, mark: cell.mark, label: t(d.labelKey), note: cell.noteKey ? t(cell.noteKey) : undefined }
    })
    const price = kind === 'container' ? state.containerPrice : null
    const params: TParams = price ? { points: price.points, minutes: price.minutes } : {}
    return {
      id: kind,
      name: t(copy.name),
      fee: kind === 'container' && !price ? undefined : t(copy.fee, params),
      feeSub: kind === 'container' && !price ? undefined : copy.feeSub ? t(copy.feeSub) : undefined,
      rows,
      cta: t(copy.cta),
      emphasized: state.emphasized === kind,
      art: DEVICE_KIND_ART[kind],
    }
  })
}
