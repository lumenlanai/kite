// UA / 能力嗅探单一真相源（纯 web、零依赖、SSR 安全）。
//
// 分别检测浏览器特征与原生桥注入：
//   ① 壳身份（弱判定）——嗅 UA 串决定「要不要给降级出口」。误判成微信只是多给一张「浏览器打开」卡，
//      不致命，故宁可多给；这些函数只读 navigator.userAgent，无任何运行时配置（符合「禁硬编码运行时配置」红线）。
//   ② 能力探真（强判定）——CSS.supports / video.canPlayType 真探，决定走哪条路（dvh / 安全区 / 视频源）。
//
// 所有探测对 SSR / 缺失全局安全：navigator / window / CSS / document 缺失时返回 false，绝不抛。

function ua(): string {
  return typeof navigator !== 'undefined' ? navigator.userAgent || '' : ''
}

// ── 壳身份（弱判定，决定是否给「浏览器打开」出口）──

/** 微信内置浏览器（公众号 H5 / 小程序 webview 都含 MicroMessenger）。 */
export function isWechat(): boolean {
  return /micromessenger/i.test(ua())
}

/** 任意「内嵌壳」（微信 / QQ / 微博等）——受限能力都该给「浏览器打开」出口。 */
export function isInAppBrowser(): boolean {
  return isWechat() || /qq\//i.test(ua()) || /weibo/i.test(ua())
}

/**
 * 位于移动应用的 WebView 内。此处依赖同源 iframe 中由原生应用
 * 同步注入 window.__LUMENLAN_APP__（ModuleContainer onLoad + 打包 index 注入双保险），存在即壳内。
 * 壳是完整 WebView（能力齐全），不属「受限内嵌壳」——用于排除 isInAppBrowser 类降级误判。
 */
export function isInLumenlanApp(): boolean {
  return typeof window !== 'undefined' && !!window.__LUMENLAN_APP__
}

// ── 能力探真（强判定，决定走哪条路）──

/** 原生 dvh 单位是否可用（X5 旧内核 / 老 iOS 不支持 → 走 useViewportFallback 的 --app-vh）。 */
export function supportsDvh(): boolean {
  return typeof CSS !== 'undefined' && !!CSS.supports && CSS.supports('height', '100dvh')
}

