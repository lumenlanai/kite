// 创作与开发切换的几何与时间曲线由主线程和绘制器共用，
// 都是按 t（毫秒）算的纯函数，截帧时可以停在任意时刻。

// ───────────────────────── 撕纸的几何（主线程算裁剪多边形也用它） ─────────────────────────

export const clamp = (v: number, a: number, b: number) => Math.min(b, Math.max(a, v))
export const ease = (u: number) => u * u * (3 - 2 * u)

/** 撕的进度 p（0–1.18，按视口宽归一）与翻起的程度 d（0–1）。先慢 → 卡一下 → 一口气撕完。 */
export function tearState(t: number): { p: number; d: number } {
  if (t <= 0) return { p: 0, d: 0 }
  if (t < 450) {
    const u = t / 450
    return { p: 0.42 * Math.pow(u, 1.25), d: 0.35 + 0.4 * ease(u) }
  }
  if (t < 600) {
    const u = (t - 450) / 150
    // 停住：撕口几乎不动，只是被拽紧，翻起的那片又鼓起一点
    return { p: 0.42 + 0.012 * u, d: 0.75 + 0.06 * Math.sin(u * Math.PI * 0.5) }
  }
  if (t < 1000) {
    const u = (t - 600) / 400
    return { p: 0.432 + 0.748 * (1 - Math.pow(1 - u, 2.2)), d: 0.81 + 0.19 * ease(u) }
  }
  return { p: 1.18, d: 1 }
}
/** 撕口的走向有低频的随机抖动（不是直线） */
function wander(x: number): number {
  return 0.5 * Math.sin(x * 0.013 + 1.3) + 0.3 * Math.sin(x * 0.031 + 0.2) + 0.2 * Math.sin(x * 0.071 + 2.1)
}
export function padEdge(x: number): number {
  return Math.max(0.4, 1.4 + 1.7 * wander(x))
}
/**
 * 卷边从页顶往下翻进去的长度（px）：离撕口尖端越远翻得越多，很快就到这片能翻下来的深度（视口高的 32%）——
 * 撕开的那段马上就耷拉下来，尖端处斜着收拢成一个约 33° 的口子。
 */
export function rollLen(x: number, W: number, H: number, t: number): number {
  const { p, d } = tearState(t)
  const torn = p - x / W
  return torn <= 0 ? 0 : d * 0.32 * H * (1 - Math.exp(-torn / 0.25))
}
/** 卷边看上去的直径一半（px） */
export function rollRadius(L: number): number {
  return L <= 0 ? 0 : Math.min(4 + 0.1 * L, 34) * Math.min(1, L / 14)
}
/** 撕开后露出新纸的那块的下沿（再往下是卷边） */
export function revealBottom(x: number, W: number, H: number, t: number): number {
  const L = rollLen(x, W, H, t)
  return Math.max(padEdge(x), L - 2 * rollRadius(L))
}
/** 副本到 1.0 s 撕完后的形状：顶上撕开的那块裁掉（39 个点，与团纸的轮廓点一一对应） */
export const CLIP_TOP = 28
export function tearClipPoints(W: number, H: number): [number, number][] {
  const pts: [number, number][] = []
  for (let i = 0; i <= CLIP_TOP; i++) {
    const x = (i / CLIP_TOP) * W
    pts.push([x, revealBottom(x, W, H, 1000)])
  }
  for (const [x, y] of [[1, 1 / 3], [1, 2 / 3], [1, 1], [0.8, 1], [0.6, 1], [0.4, 1], [0.2, 1], [0, 1], [0, 2 / 3], [0, 1 / 3]]) pts.push([x * W, y * H])
  return pts
}

// ───────────────────────── 时间曲线 ─────────────────────────

export function seg(t: number, keys: [number, number][]): number {
  if (t <= keys[0][0]) return keys[0][1]
  for (let i = 1; i < keys.length; i++) {
    if (t <= keys[i][0]) {
      const [t0, v0] = keys[i - 1]
      const [t1, v1] = keys[i]
      return v0 + (v1 - v0) * ease((t - t0) / (t1 - t0))
    }
  }
  return keys[keys.length - 1][1]
}
/** 团纸：一把一把攥紧，三级 */
export const crumpleLevel = (t: number) => seg(t, [[1000, 0], [1130, 0.35], [1180, 0.35], [1300, 0.7], [1340, 0.7], [1450, 1]])
/** 纸团自转角（弧度）：飞行时快，落地后慢下来 */
export function ballSpin(t: number): number {
  const a = Math.max(0, Math.min(t, 1820) - 1340) * 0.014
  return a + Math.max(0, t - 1820) * 0.007
}
/** 幕布：褶深、上部堆积程度、下摆的竖向滞后（px）、下摆的横向摆动（px） */
export const clothDepth = (t: number) => seg(t, [[0, 0.4], [200, 1], [360, 0.8], [500, 0.75], [1550, 1]])
export const clothGather = (t: number) => seg(t, [[500, 0], [1550, 0.5]])
export const hemLag = (t: number) => seg(t, [[0, 0], [200, -4], [300, 6], [420, -2], [500, 0], [620, 9], [820, -3], [1020, 3], [1250, -1], [1550, 0]])
export function hemSway(t: number): number {
  if (t < 180) return 0
  if (t < 500) return 5 * Math.exp(-(t - 180) / 260) * Math.sin((t - 180) / 70)
  return 9 * Math.exp(-(t - 500) / 600) * Math.sin((t - 500) / 165)
}

// ───────────────────────── 固定种子的随机数 ─────────────────────────

export function rng(seed: number) {
  let a = seed >>> 0
  return () => {
    a = (a + 0x6d2b79f5) >>> 0
    let t = a
    t = Math.imul(t ^ (t >>> 15), t | 1)
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61)
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}
export type Fiber = { x: number; len: number; dx: number; bend: number; w: number; a: number }
/** 撕口纤维：长短不一（八成 0.6–2.2 px，一成多 2.5–5 px，少数 5–10 px 且弯），方向各偏，疏密不匀 */
export function fibers(W: number, seed: number): Fiber[] {
  const r = rng(seed)
  const out: Fiber[] = []
  for (let x = 0; x < W + 4; x += 0.9 + r() * r() * 3.2) {
    const k = r()
    const len = k < 0.8 ? 0.6 + r() * 1.6 : k < 0.97 ? 2.5 + r() * 2.5 : 5 + r() * 5
    out.push({ x, len, dx: (r() - 0.5) * len * 1.3, bend: (r() - 0.5) * len * 0.8, w: 0.35 + r() * 0.4, a: 0.3 + r() * 0.55 })
  }
  return out
}
export function foldBounds(W: number, seed: number, min: number, max: number): number[] {
  const r = rng(seed)
  const b: number[] = []
  // 收起时上部的褶会变密（横向压缩到 1/1.75），所以两边各多备出半个视口宽
  let x = -0.45 * W - max
  while (x < 1.45 * W + max && b.length < 200) {
    b.push(x)
    x += min + r() * (max - min)
  }
  b.push(x)
  return b
}

/**
 * 褶的查找表：把一排宽窄不一的褶（每道 min–max px）展开成一张一维表，每格存「这道褶里的高低（0–1）」与「坡度（−1–1）」。
 * 着色器只查一次表（不在每个像素上循环找褶）。x0 / span 是表覆盖的横向范围（px）。
 */
export function foldTable(W: number, seed: number, min: number, max: number, N = 2048): { data: Uint8Array; x0: number; span: number } {
  const b = foldBounds(W, seed, min, max)
  const r = rng(seed + 101)
  const amps = b.map(() => 0.62 + 0.38 * r())
  const x0 = b[0]
  const span = b[b.length - 1] - x0
  const data = new Uint8Array(N * 4)
  let k = 0
  for (let i = 0; i < N; i++) {
    const x = x0 + ((i + 0.5) / N) * span
    while (k < b.length - 2 && x >= b[k + 1]) k++
    const u = (x - b[k]) / (b[k + 1] - b[k])
    const h = 0.5 - 0.5 * Math.cos(2 * Math.PI * u)
    const slope = amps[k] * Math.sin(2 * Math.PI * u)
    data[i * 4] = Math.round(h * 255)
    data[i * 4 + 1] = Math.round((slope * 0.5 + 0.5) * 255)
    data[i * 4 + 2] = 0
    data[i * 4 + 3] = 255
  }
  return { data, x0, span }
}
