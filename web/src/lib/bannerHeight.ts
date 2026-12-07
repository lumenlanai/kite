// 顶栏下方横幅的合计高度写到 :root 的 --kite-banner-h，让固定高的三栏壳按横幅高收缩（避免 100vh 溢出双滚动条）。
// 多条横幅同时出现时各报各的高度，这里求和——谁也不会把对方的高度覆盖成 0。
const heights = new Map<string, number>()

export function setBannerHeight(key: string, px: number) {
  if (px > 0) heights.set(key, Math.round(px))
  else heights.delete(key)
  if (typeof document === 'undefined') return
  let sum = 0
  for (const h of heights.values()) sum += h
  document.documentElement.style.setProperty('--kite-banner-h', `${sum}px`)
}
