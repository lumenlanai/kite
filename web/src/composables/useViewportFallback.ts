// 用 JavaScript 提供视口高度的可靠回退，支持时再使用 CSS 动态视口特性。
//
// 职责：把「非键盘态的全视口高」实测写进 --app-vh，供本 plan 自己拥有的全屏面（.invite-wrap /
// BrowserOnlyHint 蒙版 / PromoVideo 容器）用 var(--kb-vh, var(--app-vh, 100dvh)) 级联消费——
// 治 ① X5 旧内核无 100dvh、② iOS 地址栏伸缩导致的 100vh 抖动。
//
// 协调契约（与不抢写）：
//   · --kb-vh   = 键盘感知高（键盘感知高，主路）。
//   · --app-vh  = 非键盘态全视口高（本 composable，监听 resize/orientationchange）。
//   · 本 composable **不监听 visualViewport**（那是键盘的活）——只管「无键盘时的全视口高」，避免两条 composable 抢写。
//   · 仅当 !supportsDvh()（X5 旧内核 / 老 iOS）才接管写 --app-vh；支持 dvh 的浏览器**不写**，让原生 100dvh 零开销接管。
import { onMounted, onUnmounted } from 'vue'
import { supportsDvh } from '../util/ua'

export function useViewportFallback(): void {
  let raf = 0

  function apply() {
    raf = 0
    if (typeof window === 'undefined') return
    document.documentElement.style.setProperty('--app-vh', `${window.innerHeight}px`)
  }

  function onResize() {
    if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf)
    raf = typeof requestAnimationFrame === 'function' ? requestAnimationFrame(apply) : (apply(), 0)
  }

  onMounted(() => {
    // 原生 dvh 可用 → 不接管，省事（让 CSS 100dvh 跟随地址栏）。
    if (supportsDvh()) return
    apply()
    window.addEventListener('resize', onResize, { passive: true })
    window.addEventListener('orientationchange', onResize, { passive: true })
  })

  onUnmounted(() => {
    if (raf && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf)
    if (typeof window === 'undefined') return
    window.removeEventListener('resize', onResize)
    window.removeEventListener('orientationchange', onResize)
  })
}
