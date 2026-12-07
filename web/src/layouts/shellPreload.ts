import { watch } from 'vue'
import type { ShellKind } from './shellKind'

type Loader = () => Promise<unknown>
type IdleWindow = Window & { requestIdleCallback?: (cb: () => void, o?: { timeout: number }) => number }

/**
 * 进了创作台或控制台之后，等浏览器空闲时把另一边外壳的代码先取下来（只取代码、不挂载），
 * 「创作 | 开发」切过去的那一刻就不用再现取、现解析。每边只取一次；取失败了下次进来再试。
 * 窄屏上「开发」那一边是手机应用下载页（随首屏一起），所以窄屏的创作台不取控制台；手机应用页上能回创作台，取创作台。
 * 系统要求减少动态效果（过场本来就只淡出）、或浏览器开了省流量时不取。
 * loaders 必须与 App.vue 里 defineAsyncComponent 用的是同一个函数，两边才命中同一份模块。
 */
export function preloadOtherShell(shell: () => ShellKind, narrow: () => boolean, loaders: { creator?: Loader; console: Loader }): void {
  const taken = new Set<'creator' | 'console'>()
  watch(
    shell,
    (kind) => {
      const other = kind === 'console' || kind === 'zhaoye' ? 'creator' : kind === 'creator' && !narrow() ? 'console' : null
      const load = other && loaders[other]
      if (!other || !load || taken.has(other) || !worthIt()) return
      taken.add(other)
      whenIdle(() => {
        load().catch(() => taken.delete(other))
      })
    },
    { immediate: true },
  )
}

function worthIt(): boolean {
  if (typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches) return false
  const conn = (navigator as Navigator & { connection?: { saveData?: boolean } }).connection
  return !conn?.saveData
}

function whenIdle(fn: () => void): void {
  const ric = (window as IdleWindow).requestIdleCallback
  if (ric) ric.call(window, fn, { timeout: 5000 })
  else window.setTimeout(fn, 1500)
}
