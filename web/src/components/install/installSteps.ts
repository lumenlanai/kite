// 「添加电脑」弹框与空设备页共用的小件：步骤数据形状、状态条落点的注入键、按浏览器猜默认系统。
import type { InjectionKey, Ref } from 'vue'
import type { InstallOS } from '../../api/onboard'

/** 一步命令：trust = 先信任本服务器（团队版自建证书时才有），install = 安装并接入。 */
export interface InstallStep {
  kind: 'trust' | 'install'
  command: string
}

/** 弹框外壳把底部固定区交给 InstallSteps：状态条经 Teleport 放进去，不随主体滚动。 */
export const INSTALL_STATUS_TARGET: InjectionKey<Ref<HTMLElement | null>> = Symbol('install-status-target')

/** 默认选中的系统：按浏览器所在系统猜，猜不出按 Linux。 */
export function detectInstallOS(): InstallOS {
  const ua = typeof navigator !== 'undefined' ? navigator.userAgent || '' : ''
  if (/Win/i.test(ua)) return 'windows'
  if (/Mac/i.test(ua)) return 'macos'
  return 'linux'
}
