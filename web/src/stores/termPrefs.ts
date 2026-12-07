import { reactive, watch } from 'vue'
import { defineStore } from 'pinia'
import { useThemeStore } from './theme'

// 终端外观个性化（[#11]）：字体族 / 字号 / 行高 / 背景色 / 背景图。全局一套、localStorage 持久化（同 dir.ts
// 范式，try/catch 静默降级）。纯前端、不涉 relay/daemon 协议——只影响网页 xterm 渲染，PTY 字节流与尺寸上报不变。
// 背景图（[#11b]）：URL（仅 http/https/data:image，拒 javascript: 防注入），按 (1-不透明度) 用背景色遮罩叠在图上
// 保文字可读；因 xterm allowTransparency 只能构造时设 + WebGL 透明冲突，开关背景图须重建终端（TerminalView 处理）。
export interface TermPrefs {
  fontFamily: string
  fontSize: number
  lineHeight: number
  bgColor: string
  bgImage: string // 背景图 URL（空=无）；仅 http(s)/data:image
  bgImageOpacity: number // 背景图可见度 0-1（越低图越淡、文字越可读）
}

const PREFS_KEY = 'kite.termPrefs'

// 默认值与 TerminalView 原硬编码一致（不改默认观感）。
const DEFAULT_FONT =
  '"JetBrains Mono", "Cascadia Code", Menlo, Consolas, "Noto Sans Mono CJK SC", "Microsoft YaHei", monospace'
const DEFAULT_BG = '#1a1b26'

// 字体预设：每项都带 CJK fallback（保中文不错位）。
export const FONT_PRESETS: { label: string; value: string }[] = [
  { label: 'JetBrains Mono', value: DEFAULT_FONT },
  { label: 'Cascadia Code', value: '"Cascadia Code", "Noto Sans Mono CJK SC", monospace' },
  { label: 'Menlo / Monaco', value: 'Menlo, Monaco, "Noto Sans Mono CJK SC", monospace' },
  { label: 'Consolas', value: 'Consolas, "Microsoft YaHei", monospace' },
  { label: 'System Mono', value: 'ui-monospace, SFMono-Regular, "Noto Sans Mono CJK SC", monospace' },
]

export const FONT_SIZE_MIN = 10
export const FONT_SIZE_MAX = 22
export const LINE_HEIGHT_MIN = 1.0
export const LINE_HEIGHT_MAX = 1.6

// 竖屏移动默认：≈50-52 列 @375px CSS 宽，让 claude/codex 有更多可用列宽。
// 移动端默认比桌面（13）小一号 = 12（[真机反馈：移动字体略大]）：窄屏 13 偏大、可视列偏少。
// 经 ensureMobileDefaults 只播给「窄屏且从未持久过 prefs」的用户，**永不覆盖**用户已显式设过的字号
//（pinch 缩放持久的仍按用户选择）。
const MOBILE_FONT_SIZE = 12
const MOBILE_LINE_HEIGHT = 1.2

const BG_IMG_OPACITY_DEFAULT = 0.18

function defaultTermPrefs(): TermPrefs {
  return { fontFamily: DEFAULT_FONT, fontSize: 13, lineHeight: 1.2, bgColor: DEFAULT_BG, bgImage: '', bgImageOpacity: BG_IMG_OPACITY_DEFAULT }
}

function clamp(n: number, lo: number, hi: number): number {
  return Number.isFinite(n) ? Math.min(hi, Math.max(lo, n)) : lo
}

// safeImageUrl 只放行 http(s) / data:image，拒 javascript: 等 scheme（防注入）。
function safeImageUrl(s: unknown): string {
  if (typeof s !== 'string') return ''
  const t = s.trim()
  if (!t) return ''
  return /^https?:\/\//i.test(t) || /^data:image\//i.test(t) ? t : ''
}

// 背景图上传（用户直接选本地图片，不填 URL）：把文件压到 ≤maxDim 边长 + JPEG 重编码成 data URL，
// 控制体积以能落 localStorage（~5MB 配额）——存原图常超限被静默丢，缩放后才稳。小图保原样不重压。
const BG_IMG_MAX_DIM = 1920
export const BG_IMG_MAX_FILE_BYTES = 20 * 1024 * 1024 // 原始文件上限，防超大图爆内存
export async function fileToBackgroundDataUrl(file: File, maxDim = BG_IMG_MAX_DIM): Promise<string> {
  if (!file.type.startsWith('image/')) throw new Error('not-image')
  const dataUrl = await new Promise<string>((resolve, reject) => {
    const fr = new FileReader()
    fr.onload = () => resolve(String(fr.result))
    fr.onerror = () => reject(new Error('read-failed'))
    fr.readAsDataURL(file)
  })
  const img = await new Promise<HTMLImageElement>((resolve, reject) => {
    const im = new Image()
    im.onload = () => resolve(im)
    im.onerror = () => reject(new Error('decode-failed'))
    im.src = dataUrl
  })
  const scale = Math.min(1, maxDim / Math.max(img.width, img.height))
  // 小图（未超 maxDim 且 data URL < 1.5MB）直接用原图，保质、保 PNG 透明。
  if (scale >= 1 && dataUrl.length < 1_500_000) return dataUrl
  const w = Math.max(1, Math.round(img.width * scale))
  const h = Math.max(1, Math.round(img.height * scale))
  const canvas = document.createElement('canvas')
  canvas.width = w
  canvas.height = h
  const ctx = canvas.getContext('2d')
  if (!ctx) return dataUrl
  ctx.drawImage(img, 0, 0, w, h)
  return canvas.toDataURL('image/jpeg', 0.82)
}

// hexToRgb 把 #rgb / #rrggbb 转 [r,g,b]（背景图遮罩按背景色叠）。
function hexToRgb(hex: string): [number, number, number] {
  let h = hex.replace('#', '')
  if (h.length === 3)
    h = h
      .split('')
      .map((c) => c + c)
      .join('')
  const n = parseInt(h.slice(0, 6), 16)
  return [(n >> 16) & 255, (n >> 8) & 255, n & 255]
}

function sanitize(p: Partial<TermPrefs>): TermPrefs {
  const d = defaultTermPrefs()
  return {
    fontFamily: typeof p.fontFamily === 'string' && p.fontFamily.trim() ? p.fontFamily : d.fontFamily,
    fontSize: clamp(Number(p.fontSize ?? d.fontSize), FONT_SIZE_MIN, FONT_SIZE_MAX),
    lineHeight: clamp(Number(p.lineHeight ?? d.lineHeight), LINE_HEIGHT_MIN, LINE_HEIGHT_MAX),
    // 背景色限十六进制色，防注入/坏值（坏值回落默认）。
    bgColor: typeof p.bgColor === 'string' && /^#[0-9a-fA-F]{3,8}$/.test(p.bgColor) ? p.bgColor : d.bgColor,
    bgImage: safeImageUrl(p.bgImage),
    bgImageOpacity: clamp(Number(p.bgImageOpacity ?? d.bgImageOpacity), 0, 1),
  }
}

function load(): TermPrefs {
  try {
    const raw = localStorage.getItem(PREFS_KEY)
    if (raw) return sanitize(JSON.parse(raw) as Partial<TermPrefs>)
  } catch {
    // 读失败 → 默认（降级可用）
  }
  return defaultTermPrefs()
}

// 浅色主题下的默认终端底色（工作台改版）：用户从没改过背景色（仍是 DEFAULT_BG）时，终端跟随界面明暗；
// 用户亲手调过的颜色一律原样保留——主题不接管用户设置的红线不变。
export const LIGHT_DEFAULT_BG = '#FFFFFF'
export function effectiveTermBg(bgColor: string, dark: boolean): string {
  return !dark && bgColor.toLowerCase() === DEFAULT_BG ? LIGHT_DEFAULT_BG : bgColor
}

export const useTermPrefsStore = defineStore('termPrefs', () => {
  const prefs = reactive<TermPrefs>(load())
  const theme = useThemeStore()
  const bg = () => effectiveTermBg(prefs.bgColor, theme.isDark)

  // 背景色 / 背景图经 CSS 变量下发（一处引用、一改全联动）：
  //  --term-bg：背景纯色（TerminalView/格 的底色基准）；
  //  --term-bg-image：背景图 url() 或 none；--term-bg-overlay：背景色按 (1-不透明度) 的半透明遮罩
  //  （叠在图上保文字可读，opacity 越低图越淡）——这两者作用在「整个 TUI 正文工作区」容器上（会话舞台
  //  .term-workspace），一张图铺满，取代旧「每个终端各画一张」的割裂观感；
  //  --term-cell-bg：单个终端格/容器的背景色——有背景图时置 transparent（让工作区那张整图透出），
  //  无背景图时回落 --term-bg 纯色（各格自画底色，行为同旧版）。
  function applyVars() {
    if (typeof document === 'undefined') return
    const root = document.documentElement.style
    root.setProperty('--term-bg', bg())
    if (prefs.bgImage) {
      const [r, g, b] = hexToRgb(bg())
      root.setProperty('--term-bg-overlay', `rgba(${r},${g},${b},${(1 - prefs.bgImageOpacity).toFixed(3)})`)
      root.setProperty('--term-bg-image', `url("${prefs.bgImage}")`)
      root.setProperty('--term-cell-bg', 'transparent')
    } else {
      root.setProperty('--term-bg-overlay', 'transparent')
      root.setProperty('--term-bg-image', 'none')
      root.setProperty('--term-cell-bg', bg())
    }
  }
  applyVars()
  watch(() => theme.isDark, applyVars)

  watch(
    prefs,
    () => {
      applyVars()
      try {
        localStorage.setItem(PREFS_KEY, JSON.stringify(prefs))
      } catch {
        // 配额满 / 隐私模式 → 静默（本次会话仍生效，只是不持久）
      }
    },
    { deep: true },
  )

  function set<K extends keyof TermPrefs>(key: K, value: TermPrefs[K]) {
    prefs[key] = sanitize({ ...prefs, [key]: value })[key]
  }
  function reset() {
    Object.assign(prefs, defaultTermPrefs())
  }

  // hasPersisted：localStorage 是否已写过 prefs（= 用户调过任意外观项 / pinch 持久化过字号）。
  // 用作 ensureMobileDefaults 的「不覆盖用户」判据：只对从未持久过的全新用户播种窄屏默认。
  function hasPersisted(): boolean {
    try {
      return localStorage.getItem(PREFS_KEY) !== null
    } catch {
      return false
    }
  }
  // ensureMobileDefaults：竖屏首次播种窄屏友好字号/行高。幂等——
  // 仅当 isNarrow 且「用户从未持久过 prefs」时设值；已持久（用户选过）一律不动，绝不覆盖用户选择。
  // 注意：set() 对「赋同值」不触发深 watch（Vue 响应式同值不更新），故默认本就 13/1.2 时此 seed 可能不写
  // localStorage——无害（仍是 13/1.2），且不影响后续 pinch 持久化正常建键。
  function ensureMobileDefaults(isNarrow: boolean) {
    if (!isNarrow || hasPersisted()) return
    set('fontSize', MOBILE_FONT_SIZE)
    set('lineHeight', MOBILE_LINE_HEIGHT)
  }

  return { prefs, set, reset, ensureMobileDefaults }
})
