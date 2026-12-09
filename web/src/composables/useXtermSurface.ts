// 网页里 xterm 的公共部分：选项默认值、主题、Fit 与 Unicode 11、WebGL 回退。
// 会话终端（TerminalView）与授权终端弹框（AdminTerminalDialog）各自建实例，输入输出的接线各管各的，这里只管「怎么建」。
import { Terminal, type ITerminalOptions } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { Unicode11Addon } from '@xterm/addon-unicode11'
import { WebglAddon } from '@xterm/addon-webgl'
import '@xterm/xterm/css/xterm.css'
import { effectiveTermBg, LIGHT_DEFAULT_BG } from '../stores/termPrefs'
import { useThemeStore } from '../stores/theme'

// xterm 主题：非默认纯黑、精调暗色 + 柔和前景与 ANSI 调色板。
const THEME = {
  background: '#1a1b26',
  foreground: '#c0caf5',
  cursor: '#c0caf5',
  cursorAccent: '#1a1b26',
  selectionBackground: '#33467c',
  black: '#15161e',
  red: '#f7768e',
  green: '#9ece6a',
  yellow: '#e0af68',
  blue: '#7aa2f7',
  magenta: '#bb9af7',
  cyan: '#7dcfff',
  white: '#a9b1d6',
  brightBlack: '#414868',
  brightRed: '#f7768e',
  brightGreen: '#9ece6a',
  brightYellow: '#e0af68',
  brightBlue: '#7aa2f7',
  brightMagenta: '#bb9af7',
  brightCyan: '#7dcfff',
  brightWhite: '#c0caf5',
}
// 浅色终端调色板（Tokyo Night Day 取向）：白底深字，ANSI 色压暗一档保证白底可读。
const LIGHT_THEME = {
  background: LIGHT_DEFAULT_BG,
  foreground: '#343b58',
  cursor: '#343b58',
  cursorAccent: LIGHT_DEFAULT_BG,
  selectionBackground: '#c4d3ef',
  black: '#0f0f14',
  red: '#c64343',
  green: '#3d7a2f',
  yellow: '#8f5e15',
  blue: '#2e5fb3',
  magenta: '#7847bd',
  cyan: '#166775',
  white: '#6a6f87',
  brightBlack: '#8990b3',
  brightRed: '#c64343',
  brightGreen: '#3d7a2f',
  brightYellow: '#8f5e15',
  brightBlue: '#2e5fb3',
  brightMagenta: '#7847bd',
  brightCyan: '#166775',
  brightWhite: '#343b58',
}

export interface XtermSurface {
  term: Terminal
  fit: FitAddon
}

export function useXtermSurface() {
  const themeStore = useThemeStore()

  function termTheme(bgColor: string, transparent: boolean) {
    const bg = effectiveTermBg(bgColor, themeStore.isDark)
    const base = bg === LIGHT_DEFAULT_BG ? LIGHT_THEME : THEME
    return { ...base, background: transparent ? 'rgba(0,0,0,0)' : bg }
  }

  /** 建终端与 Fit、Unicode 11（CJK 全角占 2 列，防中文错位）。options 盖在默认值上，调用方自己 open。 */
  function createSurface(options: ITerminalOptions): XtermSurface {
    const term = new Terminal({
      allowProposedApi: true, // unicode11 addon 需要
      cursorBlink: true,
      scrollback: 5000,
      ...options,
    })
    const fit = new FitAddon()
    term.loadAddon(fit)
    term.loadAddon(new Unicode11Addon())
    term.unicode.activeVersion = '11'
    return { term, fit }
  }

  /**
   * 须在 term.open 之后调用。失败（无 GPU / WebGL 不可用）返回 null，终端用 xterm 默认的渲染；
   * 上下文丢失时先 dispose 回落，再把这个 addon 交给 onContextLoss（调用方据此清自己的引用并整屏重绘）。
   */
  function loadWebgl(term: Terminal, onContextLoss: (lost: WebglAddon) => void): WebglAddon | null {
    try {
      const webgl = new WebglAddon()
      webgl.onContextLoss(() => {
        webgl.dispose()
        onContextLoss(webgl)
      })
      term.loadAddon(webgl)
      return webgl
    } catch {
      return null
    }
  }

  return { termTheme, createSurface, loadWebgl }
}
