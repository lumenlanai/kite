// 创作台里「那句话」的颜色：正在画的卡、没有封面的灵感卡与分享卡共用，同一句话每次颜色一样。
const HUES = [[18, 340], [200, 260], [40, 10], [150, 200], [280, 330], [25, 50]]

export function paletteOf(seed: string): { '--h1': string; '--h2': string } {
  let h = 0
  for (const c of seed) h = (h * 31 + c.charCodeAt(0)) >>> 0
  const [a, b] = HUES[h % HUES.length]
  return { '--h1': String(a), '--h2': String(b) }
}
