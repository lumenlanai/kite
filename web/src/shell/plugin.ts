import type { KitePlugin } from '@lumenlanai/kite-web'
import { SURFACE } from '@lumenlanai/kite-web/surface'
import ShellDeepLinkNotice from './ShellDeepLinkNotice.vue'

// 移动应用内嵌时显示深链等待提示。各入口与 initShellBridge 一起注册；
// 不在壳内时通知条不渲染。
export const shellPlugin: KitePlugin = {
  id: 'shell',
  surfaces: {
    [SURFACE.appNotice]: { component: ShellDeepLinkNotice },
  },
}
