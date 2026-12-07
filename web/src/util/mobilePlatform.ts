// 手机上「下载」这一下该落到哪儿。
//
// 两条渠道的形态本来就不同：iOS 只能经 App Store 装，Android 直接给安装包最省事——在手机浏览器里
// 再跳一次下载页，用户还得在那一页里找一次按钮。所以这里只回答一个问题：这台设备是谁。
//
// iPadOS 13 起，iPad 默认以「桌面版 Safari」自称（UA 里是 Macintosh），单看 UA 会把它判成桌面；
// 触点数是目前唯一稳定的分辨方式。
//
// 认不出的一律落 other 走官方下载页（那里有版本号与安装说明），这是诚实的兜底——不硬塞一个装不上的
// 文件。鸿蒙 NEXT 就走这条：它的 UA 里没有 Android，本来就落不到安装包上。
// （这里原本还专门写了一行拦 OpenHarmony，照出它退掉门也不红——不带 Android 的 UA 本就落
// other，而兼容 Android 的旧鸿蒙装得了 apk、本来就不该被它拦。删掉，不留一个让人以为在起作用的东西。）
export type MobilePlatform = 'ios' | 'android' | 'other'

export function detectMobilePlatform(
  ua: string = typeof navigator === 'undefined' ? '' : navigator.userAgent,
  maxTouchPoints: number = typeof navigator === 'undefined' ? 0 : (navigator.maxTouchPoints ?? 0),
): MobilePlatform {
  if (/iPhone|iPad|iPod/i.test(ua)) return 'ios'
  // iPadOS 桌面模式：Macintosh + 有触点。真 Mac 的触点数是 0（触控板不算触点）。
  if (/Macintosh/i.test(ua) && maxTouchPoints > 1) return 'ios'
  if (/Android/i.test(ua)) return 'android'
  return 'other'
}
