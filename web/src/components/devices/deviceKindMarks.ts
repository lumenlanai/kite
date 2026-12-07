// 四类设备的标志（24px 线描，遮罩用）：「添加设备」卡名前的小标志、设备页左栏类型筛选、设备卡左上角的图标位都读这里，
// 同一种设备在三处是同一份 SVG 文件。颜色由 kite.css 的 --dk-<kind>-ink / -wash 给。
import computer from '../../assets/devices/computer.svg'
import cloudHost from '../../assets/devices/cloud-host.svg'
import cloudServer from '../../assets/devices/cloud-server.svg'
import container from '../../assets/devices/container.svg'
import type { DeviceKind } from './deviceKindMatrix'

export const DEVICE_KIND_MARK: Record<DeviceKind, string> = { computer, cloud_host: cloudHost, cloud_server: cloudServer, container, team_workspace: container }

/** 给 .wb-ico 用的遮罩地址。 */
export const markSrc = (kind: DeviceKind) => ({ '--src': `url("${DEVICE_KIND_MARK[kind]}")` })
