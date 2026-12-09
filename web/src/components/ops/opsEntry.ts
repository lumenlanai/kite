// 运维入口的名字与位置集中在这一处（用户定入口名与位置前按推荐项：顶栏「运维」，紧跟「设备」）。
// 改名：改 ops.nav 这一条文案；改位置：改 Topbar 里 OPS_AFTER；改地址：改这里的 OPS_PATH 与 router 登记。
import type { MessageKey } from '../../i18n'

export const OPS_PATH = '/ops'
export const OPS_NAV_KEY: MessageKey = 'ops.nav'
/** 顶栏里「运维」排在哪一格后面。 */
export const OPS_AFTER = '/devices'
/** 添加服务的默认写入方式（用户定前按推荐项：直接执行）。 */
export const OPS_DEFAULT_WRITE_MODE = 'direct' as const
