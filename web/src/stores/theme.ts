import { computed, ref, watch } from 'vue'
import { defineStore } from 'pinia'

// 主题：浅色 / 深色 / 跟随系统三态。纯前端态、localStorage 持久化，
// 不涉 relay/daemon 协议（同 termPrefs / dir 范式，try/catch 静默降级）。
//
// 与 termPrefs.applyVars() 的关系：借它的形（模块级 store + watch + localStorage + 幂等 apply），
// **但注入方式不同**——termPrefs 是逐个 setProperty 单值（--term-bg 等 4 个），主题是**整套 21 色的切换**，
// 故走 `:root[data-theme]` 声明式覆写：CSS 里可审查、可 diff，且首屏能由内联脚本抢在 bundle 前落属性
// （见 index.html），暗色用户刷新不会先闪一下白。
//
// 🔴 红线：主题系统**绝不接管 termPrefs.bgColor**。终端背景色是用户亲手调的个性化设置
// （TermAppearanceDialog/设置·外观有 color input），主题若去接管它，切主题就会毁掉用户的配置。
// 终端 Tokyo Night 配色本就是暗的，暗色模式下无需改动。本文件不 import termPrefs，即为该红线的结构性保证。
// 唯一的跟随在 termPrefs 一侧：浅色下终端用白底深字，但**仅当用户从没改过背景色**（仍是默认值）时；
// 用户亲手调过的颜色一律原样保留（见 termPrefs.effectiveTermBg）。

export type ThemeMode = 'light' | 'dark' | 'system'
export type ResolvedTheme = 'light' | 'dark'

const THEME_KEY = 'kite.theme'
const DARK_QUERY = '(prefers-color-scheme: dark)'
export const THEME_MODES: ThemeMode[] = ['light', 'dark', 'system']

// 缺省 system：新用户跟随其 OS 设置，而不是被钉在浅色——与 i18n 首访跟随浏览器语言同一条产品直觉。
const DEFAULT_MODE: ThemeMode = 'system'

function sanitizeMode(v: unknown): ThemeMode {
  return v === 'light' || v === 'dark' || v === 'system' ? v : DEFAULT_MODE
}

// resolveTheme / applyThemeAttr 是纯函数：不碰 store、不碰 localStorage，
// 好让 index.html 的内联脚本与本 store 用**同一套判定**（两处若分叉，首帧就会闪）。
function resolveTheme(mode: ThemeMode, systemDark: boolean): ResolvedTheme {
  return mode === 'system' ? (systemDark ? 'dark' : 'light') : mode
}

function applyThemeAttr(resolved: ResolvedTheme) {
  if (typeof document === 'undefined') return
  document.documentElement.setAttribute('data-theme', resolved)
}

function systemPrefersDark(): boolean {
  try {
    return typeof window !== 'undefined' && !!window.matchMedia?.(DARK_QUERY).matches
  } catch {
    return false // 老引擎无 matchMedia → 按浅色（设计语言：浅色为默认）
  }
}

function load(): ThemeMode {
  try {
    return sanitizeMode(localStorage.getItem(THEME_KEY))
  } catch {
    return DEFAULT_MODE // 隐私模式 / localStorage 不可用 → 默认（降级可用）
  }
}

export const useThemeStore = defineStore('theme', () => {
  const mode = ref<ThemeMode>(load())
  const systemDark = ref(systemPrefersDark())

  const resolved = computed<ResolvedTheme>(() => resolveTheme(mode.value, systemDark.value))
  const isDark = computed(() => resolved.value === 'dark')

  // 跟随系统要**实时**：用户在 OS 层切暗色时页面应当当场跟上，不该等刷新（判据 2）。
  // 无条件监听（不只在 mode==='system' 时挂）——mode 随时可能切回 system，届时 systemDark 须已是最新值。
  let mql: MediaQueryList | null = null
  const onSystemChange = (e: MediaQueryListEvent | MediaQueryList) => {
    systemDark.value = e.matches
  }
  try {
    mql = window.matchMedia?.(DARK_QUERY) ?? null
    // addEventListener 是现代路；addListener 兜老 Safari/X5（该产品移动端要吃微信 X5 内核）。
    if (mql?.addEventListener) mql.addEventListener('change', onSystemChange)
    else mql?.addListener?.(onSystemChange)
  } catch {
    // matchMedia 不可用 → 无系统跟随能力，light/dark 手动两态仍完全可用。
  }

  // resolved 变即落 attr（含首次：store 建立时对齐内联脚本已落的值，幂等）。
  watch(resolved, applyThemeAttr, { immediate: true })

  // 只持久化 mode（用户的**选择**），不持久化 resolved（那是派生态）。
  watch(mode, (m) => {
    try {
      localStorage.setItem(THEME_KEY, m)
    } catch {
      // 配额满 / 隐私模式 → 静默：本次会话仍生效，只是不持久（同 termPrefs 既有取舍）
    }
  })

  function set(m: ThemeMode) {
    mode.value = sanitizeMode(m)
  }

  // 仅测试用：拆监听，避免用例间串味。
  function dispose() {
    try {
      if (mql?.removeEventListener) mql.removeEventListener('change', onSystemChange)
      else mql?.removeListener?.(onSystemChange)
    } catch {
      /* noop */
    }
  }

  return { mode, systemDark, resolved, isDark, set, dispose }
})
