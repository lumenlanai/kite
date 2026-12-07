// 办公室场景的素材读取：房间壳、桌位块、下段前景件、角色图集与换色掩码、道具、标记、头像都在 web/src/assets/scene/px/，
// 元数据（sheet / office / palette）直接 import，图片按文件名取带指纹的资源地址，fetch 成 blob 后解码成位图。
// 角色图集按 sheet.json 的 atlases 登记、以 char-<物种>.webp 命名；成品目录里没有的图集不加载，那个物种在画布上不画。
// 运行时只做三件事：按掩码换衣服配色、夜间乘 nightGrade、离线灰度；拿不到 2D 上下文时跳过，直接用原图。
import sheet from '../../../assets/scene/px/sheet.json'
import palette from '../../../assets/scene/px/palette.json'
import type { Species } from './scenePersona'

export type Theme = 'light' | 'dark'
/** 画布能直接画的图：解码后的位图，或换色 / 灰度之后的离屏画布。 */
export type Drawable = ImageBitmap | HTMLCanvasElement | OffscreenCanvas
export type CharId = Species | 'raccoon'

export interface FrameRect {
  x: number
  y: number
  w: number
  h: number
}

/** 贴桌：桌面线以下 depth 行可见；replaces 里的桌面配件由前景件代替（画在人前面）。 */
export interface DeskContact {
  depth: number
  replaces: string[]
  foreground?: { part: string; frame: number; x: number; y: number; occludesBelow?: number }
}

/** sheet.json 的一个动作（states.<角色>.<动作> 或 marks.<标记>）；source 指向借用帧的动作。 */
export interface SheetState {
  frames: FrameRect[]
  order: number[]
  offsets: number[][]
  flip?: boolean[]
  fps: number | null
  play: string
  still: number | number[] | null
  source?: string
  backgroundFps?: number
  pause?: number
  deskContact?: DeskContact
}

export interface Grid {
  anchor: [number, number]
  width: number
  height: number
  body?: FrameRect
}

const states = sheet.states as unknown as Record<CharId, Record<string, SheetState>>
const marks = sheet.marks as unknown as Record<string, SheetState>
export const grids = sheet.grids as unknown as { seat: Grid; walk: Grid }
export const props = sheet.props as unknown as Record<string, FrameRect[]>
export const avatarRects = sheet.avatars as unknown as Record<CharId, FrameRect>
/** 房间壳三段与主持地毯补块、桌位块（地面层 / 单元层）、下段前景件在各自图集里的矩形，按主题分。 */
export const roomRects = sheet.rooms as unknown as Record<Theme, Record<'top' | 'mid' | 'bottom', FrameRect> & { hostRug: FrameRect & { stageX: number; stageY: number } }>
export const podRects = sheet.pods as unknown as Record<Theme, Record<string, { ground: FrameRect; unit: FrameRect }>>
export const bandFgRects = sheet.bandFg as unknown as Record<Theme, Record<string, FrameRect>>
/** 布景件（空座位置的布景、休息角、加长房间右侧）在布景图集里的矩形：件名 → 各变体。 */
export const decorRects = ((sheet as { decor?: unknown }).decor ?? {}) as Partial<Record<Theme, Record<string, FrameRect[]>>>
export const domColors = palette.dom as Record<string, { light: string; dark: string }>
export const nightGrade = palette.nightGrade as [number, number, number]
export const progressColor = palette.progress as { light: string; dark: string }

const PX = '../../../assets/scene/px/'
const assetUrls = import.meta.glob<string>('../../../assets/scene/px/*.{webp,png}', { eager: true, query: '?url', import: 'default' })
const urlOf = (file: string): string | undefined => assetUrls[`${PX}${file}`]
const CHAR_IDS = Object.keys(states) as CharId[]

/** 已在成品目录里的角色图集（与换色掩码）地址；缺的物种不在表里。 */
export const CHAR_URLS: Partial<Record<CharId, { body: string; mask?: string }>> = Object.fromEntries(
  CHAR_IDS.flatMap((id) => {
    const body = urlOf(`char-${id}.webp`)
    return body ? [[id, { body, mask: urlOf(`char-${id}-mask.png`) }]] : []
  }),
)
export const ROOM_URLS: Record<Theme, string> = { light: urlOf('room-light.webp')!, dark: urlOf('room-dark.webp')! }
export const POD_URLS: Record<Theme, string> = { light: urlOf('pods.webp')!, dark: urlOf('pods-dark.webp')! }
export const BAND_FG_URLS: Record<Theme, string> = { light: urlOf('band-fg.webp')!, dark: urlOf('band-fg-dark.webp')! }
export const PROPS_URL: string = urlOf('props.webp')!
export const MARKS_URL: string = urlOf('marks.png')!
export const AVATARS_URL: string = urlOf('avatars.webp')!

/** 舞台左右的延展房间（窗外外拓）：左右各一段（宽取素材），上段、按房间中段数重复的中段、下段；更外侧铺 outerFill。 */
type SideRects = Record<'top' | 'mid' | 'bottom', FrameRect>
export const roomSides = (sheet as unknown as { roomSides: Record<Theme, { atlas: string; outerFill: string; left: SideRects; right: SideRects }> }).roomSides
/** 侧景图集的整张尺寸（按逻辑像素铺，CSS 背景要按它整体缩放）。 */
export const roomSideAtlasSize = (theme: Theme): { width: number; height: number } => (sheet.atlases as Record<string, { width: number; height: number }>)[roomSides[theme].atlas]!
export const ROOM_SIDE_URLS: Record<Theme, string | undefined> = { light: urlOf(roomSides.light.atlas), dark: urlOf(roomSides.dark.atlas) }
/** 界面小件：桌上的条件卡、对话气泡九宫格与四向尾巴（局部坐标为左、上、右、下）。 */
export type TailDir = 'up' | 'down' | 'left' | 'right'
export interface SceneUI {
  atlas: string
  criteriaCard: { frame: FrameRect; contact: [number, number] }
  bubble: { frame: FrameRect; slice: number[]; contentInsets: number[]; paper: string; text: string; tailOverlap: number; tails: Record<TailDir, { frame: FrameRect; attach: [number, number]; tip: [number, number] }> }
}
export const sceneUI = (sheet as unknown as { sceneUI: Record<Theme, SceneUI> }).sceneUI
export const SCENE_UI_URLS: Record<Theme, string | undefined> = { light: urlOf(sceneUI.light.atlas), dark: urlOf(sceneUI.dark.atlas) }
const bubbleFrames: Partial<Record<Theme, Promise<string | null>>> = {}
/** 气泡九宫格单独裁成一张图（border-image 只能切整张图）；解码不了位图的环境返回 null，气泡用样式画。 */
export function bubbleFrameUrl(theme: Theme): Promise<string | null> {
  const url = SCENE_UI_URLS[theme]
  if (!url || typeof createImageBitmap !== 'function' || typeof fetch !== 'function') return Promise.resolve(null)
  return (bubbleFrames[theme] ??= decode(url).then((img) => {
    const r = sceneUI[theme].bubble.frame
    const c = document.createElement('canvas')
    ;[c.width, c.height] = [r.w, r.h]
    const ctx = c.getContext('2d')
    if (!ctx) return null
    ctx.drawImage(img, r.x, r.y, r.w, r.h, 0, 0, r.w, r.h)
    return c.toDataURL('image/png')
  }).catch(() => null))
}

/** 某角色的动作；借用帧的动作（source）换成被借动作的帧。 */
export function rowOf(id: CharId, key: string): SheetState | undefined {
  const row = states[id]?.[key]
  if (!row) return undefined
  return row.source ? { ...row, frames: states[id]?.[row.source]?.frames ?? [] } : row
}
export function markRow(key: string): SheetState | undefined {
  return marks[key]
}
/** 动作第 step 步要画的帧矩形、位移与是否翻转。 */
export function stepOf(row: SheetState, step: number): { rect: FrameRect; dx: number; dy: number; flip: boolean } | undefined {
  const i = Math.max(0, Math.min(row.order.length - 1, step))
  const rect = row.frames[row.order[i] ?? 0]
  if (!rect) return undefined
  const [dx, dy] = row.offsets[i] ?? [0, 0]
  return { rect, dx: dx ?? 0, dy: dy ?? 0, flip: !!row.flip?.[i] }
}
export function propOf(key: string, frame = 0): FrameRect | undefined {
  const list = props[key]
  return list?.[Math.max(0, Math.min(list.length - 1, frame))]
}

export interface Sprites {
  theme: Theme
  room: Drawable
  pods: Drawable
  bandFg: Drawable
  /** 布景图集；素材还没有时为 null，不画布景。 */
  decor: Drawable | null
  props: Drawable
  marks: Drawable
  avatars: Drawable
  /** 界面小件图集（条件卡等）；没有时不画。 */
  ui: Drawable | null
  chars: Partial<Record<CharId, Drawable>>
  masks: Partial<Record<CharId, Drawable>>
}

async function decode(url: string): Promise<ImageBitmap> {
  const res = await fetch(url)
  return createImageBitmap(await res.blob())
}

/** 读取当前主题的房间壳、桌位块、下段前景件、道具、标记、头像与已有的角色图集；这个环境解码不了位图（没有 createImageBitmap）就返回 null，场景只画 DOM。 */
export async function loadSprites(theme: Theme): Promise<Sprites | null> {
  if (typeof createImageBitmap !== 'function' || typeof fetch !== 'function') return null
  const ids = Object.keys(CHAR_URLS) as CharId[]
  const decorUrl = urlOf(theme === 'dark' ? 'decor-dark.webp' : 'decor.webp')
  const [room, podsImg, bandFg, propsImg, marksImg, avatars, decor, ui, ...rest] = await Promise.all([
    decode(ROOM_URLS[theme]), decode(POD_URLS[theme]), decode(BAND_FG_URLS[theme]), decode(PROPS_URL), decode(MARKS_URL), decode(AVATARS_URL),
    decorUrl ? decode(decorUrl) : Promise.resolve(null),
    SCENE_UI_URLS[theme] ? decode(SCENE_UI_URLS[theme]!) : Promise.resolve(null),
    ...ids.flatMap((id) => [decode(CHAR_URLS[id]!.body), CHAR_URLS[id]!.mask ? decode(CHAR_URLS[id]!.mask!) : Promise.resolve(null)]),
  ])
  const chars: Sprites['chars'] = {}
  const masks: Sprites['masks'] = {}
  ids.forEach((id, i) => {
    chars[id] = rest[i * 2]!
    const m = rest[i * 2 + 1]
    if (m) masks[id] = m
  })
  return { theme, room: room!, pods: podsImg!, bandFg: bandFg!, decor: decor ?? null, props: propsImg!, marks: marksImg!, avatars: avatars!, ui: ui ?? null, chars, masks }
}

// ── 换色、夜间与灰度 ────────────────────────────────────────────────────────

function canvasOf(w: number, h: number): (HTMLCanvasElement | OffscreenCanvas) & { getContext(id: '2d'): CanvasRenderingContext2D | OffscreenCanvasRenderingContext2D | null } {
  if (typeof OffscreenCanvas === 'function') return new OffscreenCanvas(w, h) as never
  const c = document.createElement('canvas')
  c.width = w
  c.height = h
  return c as never
}

function pixelsOf(src: Drawable): { w: number; h: number; data: Uint8ClampedArray } | null {
  const w = (src as { width: number }).width
  const h = (src as { height: number }).height
  const ctx = canvasOf(w, h).getContext('2d')
  if (!ctx) return null
  ctx.drawImage(src as CanvasImageSource, 0, 0)
  return { w, h, data: ctx.getImageData(0, 0, w, h).data }
}

function mapPixels(src: Drawable, fn: (px: Uint8ClampedArray, w: number, h: number) => void): Drawable {
  const w = (src as { width: number }).width
  const h = (src as { height: number }).height
  const c = canvasOf(w, h)
  const ctx = c.getContext('2d')
  if (!ctx) return src
  ctx.drawImage(src as CanvasImageSource, 0, 0)
  const img = ctx.getImageData(0, 0, w, h)
  fn(img.data, w, h)
  ctx.putImageData(img, 0, 0)
  return c as Drawable
}

// HSV 取值 0–255，与素材门（PIL 的 HSV 模式）同一口径。
function toHsv(r: number, g: number, b: number): [number, number, number] {
  const max = Math.max(r, g, b)
  const min = Math.min(r, g, b)
  if (max === min) return [0, 0, max]
  const c = max - min
  const rc = (max - r) / c
  const gc = (max - g) / c
  const bc = (max - b) / c
  const h = r === max ? bc - gc : g === max ? 2 + rc - bc : 4 + gc - rc
  return [Math.trunc((((h / 6 + 1) % 1) * 255)), Math.trunc((c / max) * 255), max]
}
function fromHsv(h: number, s: number, v: number): [number, number, number] {
  if (s === 0) return [v, v, v]
  const hh = (h / 255) * 6
  const i = Math.floor(hh) % 6
  const f = hh - Math.floor(hh)
  const ss = s / 255
  const p = Math.round(v * (1 - ss))
  const q = Math.round(v * (1 - ss * f))
  const t = Math.round(v * (1 - ss * (1 - f)))
  const table: [number, number, number][] = [[v, t, p], [q, v, p], [p, v, t], [p, q, v], [t, p, v], [v, p, q]]
  return table[i]!
}
const hexRgb = (hex: string): [number, number, number] => {
  const n = parseInt(hex.slice(1), 16)
  return [n >> 16, (n >> 8) & 255, n & 255]
}

type VariantTarget = { clothes: string; accessory: string } | null
const variants = palette.variants as unknown as Record<string, VariantTarget[]>

/** 角色图集里每个不同的帧矩形（换色按帧算饱和度均值，与素材门一致）。 */
function framesOf(id: CharId): FrameRect[] {
  const seen = new Map<string, FrameRect>()
  for (const st of Object.values(states[id] ?? {})) for (const f of st.frames ?? []) seen.set(`${f.x},${f.y},${f.w},${f.h}`, f)
  return [...seen.values()]
}

/**
 * 按掩码换衣服配色：掩码红 = 衣服、绿 = 配饰；该区的色相换成目标色的色相，饱和度整体平移到目标色的饱和度（按帧取均值）。
 * 变体 0 或没有掩码时原样返回。
 */
export function recolorByMask(body: Drawable, mask: Drawable | undefined, id: CharId, variant: number): Drawable {
  const target = variants[id]?.[variant] ?? null
  if (!target || !mask) return body
  const m = pixelsOf(mask)
  if (!m) return body
  const regions = [{ hsv: toHsv(...hexRgb(target.clothes)), on: (i: number) => m.data[i]! > 127 }, { hsv: toHsv(...hexRgb(target.accessory)), on: (i: number) => m.data[i + 1]! > 127 && m.data[i]! <= 127 }]
  return mapPixels(body, (d, w) => {
    for (const f of framesOf(id)) {
      for (const r of regions) {
        let sum = 0
        let n = 0
        const hits: number[] = []
        for (let y = f.y; y < f.y + f.h; y++) {
          for (let x = f.x; x < f.x + f.w; x++) {
            const i = (y * w + x) * 4
            if (i + 3 >= d.length || !r.on(i)) continue
            const [, s] = toHsv(d[i]!, d[i + 1]!, d[i + 2]!)
            sum += s
            n++
            hits.push(i)
          }
        }
        if (!n) continue
        const mean = sum / n
        for (const i of hits) {
          const [, s, v] = toHsv(d[i]!, d[i + 1]!, d[i + 2]!)
          const [rr, gg, bb] = fromHsv(r.hsv[0], Math.trunc(Math.min(255, Math.max(0, s - mean + r.hsv[1]))), v)
          d[i] = rr
          d[i + 1] = gg
          d[i + 2] = bb
        }
      }
    }
  })
}

/** 夜间：RGB 各乘 nightGrade（房间壳、桌位块、前景件已是夜间版，只给角色与道具用）。 */
export function graded(src: Drawable): Drawable {
  return mapPixels(src, (d) => {
    for (let i = 0; i < d.length; i += 4) {
      d[i] = Math.round(d[i]! * nightGrade[0])
      d[i + 1] = Math.round(d[i + 1]! * nightGrade[1])
      d[i + 2] = Math.round(d[i + 2]! * nightGrade[2])
    }
  })
}

/** 灰度版（离线的人）：按亮度取灰，保持 alpha。 */
export function grayOf(src: Drawable): Drawable {
  return mapPixels(src, (d) => {
    for (let i = 0; i < d.length; i += 4) {
      const g = Math.round(d[i]! * 0.299 + d[i + 1]! * 0.587 + d[i + 2]! * 0.114)
      d[i] = d[i + 1] = d[i + 2] = g
    }
  })
}

const cache = new Map<string, Drawable>()
const keyOf = (s: Sprites, tag: string) => `${s.theme}:${tag}`
function cached(s: Sprites, tag: string, make: () => Drawable): Drawable {
  const k = keyOf(s, tag)
  let d = cache.get(k)
  if (!d) {
    d = make()
    cache.set(k, d)
  }
  return d
}

/** 某位成员的角色图集（已换色、夜间已乘 nightGrade）；同样的（物种、变体）只算一次。没有这个物种的图集时返回 undefined。 */
export function charSheetFor(s: Sprites, id: CharId, variant: number): Drawable | undefined {
  const body = s.chars[id]
  if (!body) return undefined
  return cached(s, `${id}:${variant}`, () => {
    const colored = recolorByMask(body, s.masks[id], id, variant)
    return s.theme === 'dark' ? graded(colored) : colored
  })
}

/** 离线的人：灰度版的角色图集。 */
export function grayCharSheet(s: Sprites, id: CharId, variant: number): Drawable | undefined {
  const base = charSheetFor(s, id, variant)
  return base && cached(s, `gray:${id}:${variant}`, () => grayOf(base))
}

/** 道具图集：夜间乘 nightGrade。 */
export function propsFor(s: Sprites): Drawable {
  return s.theme === 'dark' ? cached(s, 'props', () => graded(s.props)) : s.props
}

/** 测试用：清空换色缓存。 */
export function resetSpriteCache(): void {
  cache.clear()
}

// ── 缩放 ────────────────────────────────────────────────────────────────────

export interface StageScale {
  /** 画布内整数倍：每个逻辑像素先放大成 K×K 个后备像素，再由浏览器缩放到 s。 */
  K: number
  /** 实际缩放比（CSS 像素 / 逻辑像素）。 */
  s: number
  /** 容器宽 < 舞台宽（s < 1）：换紧凑列表，与设备像素比无关。 */
  compact: boolean
  /** 整张放下会低于可读下限：停在下限，舞台在容器里拖动平移。 */
  pan: boolean
}

/** 可读下限：低于它桌前沿的名牌读不清（实测见报告），舞台不再缩小、改为拖动。 */
export const STAGE_READABLE_SCALE = 0.8

/**
 * 容器宽（CSS px）与设备像素比 → 缩放：s = min(W/960, smax)，smax = max(1, min(2, 3/dpr))；K = clamp(⌈s·dpr − 0.25⌉, 1, 3)。
 * 给了容器高时再取「高度放得下」：s = min(s, H/舞台高)，但不低于可读下限；低于下限时停在下限并允许拖动。
 */
export function stageScale(width: number, dpr: number, stageW = 960, room?: { height: number; stageH: number }): StageScale {
  const d = dpr > 0 ? dpr : 1
  const smax = Math.max(1, Math.min(2, 3 / d))
  const compact = width < stageW
  let s = compact ? 0 : Math.min(width / stageW, smax)
  const fit = !compact && room && room.height > 0 ? room.height / room.stageH : Infinity
  const pan = fit < STAGE_READABLE_SCALE
  if (fit < s) s = Math.max(fit, STAGE_READABLE_SCALE)
  const K = compact ? 1 : Math.min(3, Math.max(1, Math.ceil(s * d - 0.25)))
  return { K, s, compact, pan }
}

/** DOM 里的像素图（浮层框、紧凑列表头像）按设备像素取整倍：n = max(1, round(2 × dpr))，CSS 尺寸 = 源尺寸 × n ÷ dpr。 */
export function domPixelUnit(dpr: number): { n: number; css: (src: number) => number } {
  const d = dpr > 0 ? dpr : 1
  const n = Math.max(1, Math.round(2 * d))
  return { n, css: (src) => (src * n) / d }
}

/**
 * 把 palette.json 的 DOM 用色写成 CSS 变量（`--scene-<名>`，驼峰转连字符），再加上浮层框的边宽 `--px-frame`（8 × n ÷ dpr）。
 * scene.css 只用这些变量，不写色值字面量；浮层与弹框挂在场景之外时，自己再写一遍。
 */
export function sceneCssVars(theme: Theme, dpr: number): Record<string, string> {
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(domColors)) out[`--scene-${k.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`)}`] = v[theme]
  out['--px-frame'] = `${domPixelUnit(dpr).css(8)}px`
  return out
}
