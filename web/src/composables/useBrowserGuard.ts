// 浏览器缺少所需能力时，展示可操作的替代入口。
//
// 「拦截器」语义：受限动作执行前问一句「当前是内嵌壳吗」——
//   是 → **不执行原动作**、改成弹一张「在浏览器打开 + 复制链接」降级卡（hint），返回 false；
//   否 → 正常执行 action，返回 true。
// 绝不静默失败（红线 G1）：微信里点下载/装机/登录失败时，用户始终看到「为什么 + 怎么办（去浏览器）」。
//
// hint 是模块级全局单态：BrowserOnlyHint.vue（挂 App.vue 顶层）监听它渲染唯一一张卡，任意调用方
// guard() 命中即点亮同一张卡——调用方与展示层解耦。

import { ref } from 'vue'
import { isWechat, isInAppBrowser, isInLumenlanApp } from '../util/ua'

// download/install/oauth = 「需桌面 / 系统浏览器」类，所有内嵌壳一律拦；
// record（录音）= 仅微信壳拦（再据 isWechat 探真）；登录/操控/承接属「微信内可用」类，不拦。
export type GuardKind = 'download' | 'install' | 'record' | 'oauth'

// 全局单态：当前要展示的降级卡（null = 不显）。BrowserOnlyHint 监听。
const hint = ref<{ kind: GuardKind } | null>(null)

export function useBrowserGuard() {
  /**
   * 受限动作守门：内嵌壳内 → 弹卡 + 不执行（返 false）；否则执行 action（返 true）。
   * record 仅在微信内拦；其余在任意内嵌壳内拦。
   */
  function guard(kind: GuardKind, action: () => void | Promise<void>): boolean {
    // 放行移动应用内嵌的 WebView。下载、录音和 OAuth 由原生应用处理，
    // 不属微信类受限壳；且壳 UA 含 wv 可能被误嗅——强判定短路，避免壳内弹「去浏览器打开」自相矛盾。
    const blocked = !isInLumenlanApp() && (kind === 'record' ? isWechat() : isInAppBrowser())
    if (blocked) {
      hint.value = { kind }
      return false
    }
    void action()
    return true
  }

  /** 直接弹某 kind 的降级卡（不带动作，如 LoginView OAuth 失败时复用）。 */
  function show(kind: GuardKind): void {
    hint.value = { kind }
  }

  function close(): void {
    hint.value = null
  }

  return { hint, guard, show, close }
}
