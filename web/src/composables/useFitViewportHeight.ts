// 页面钉在视口剩余高度（工作台各页共用的唯一口径）。
//
// 页面在 App 里是 #app 下的普通块级节点，父级没有确定高度，样式里写不出「视口 − 顶栏 − 横幅 − 页脚」
// 这个差（横幅按订阅状态出现、页脚按备案信息出现）。这里实测一次：视口高 − 页面上方 − 下方兄弟节点，
// 写成行内高度。上下兄弟的高度不随本页变化，不会自己量自己。
// CSS 首帧兜底统一用 styles/kite.css 里的 --kite-fit-h，挂载后这里的实测值覆盖它。
import { onBeforeUnmount, onMounted, type Ref } from 'vue'

const FIT_MIN_HEIGHT = 420

function measureFitHeight(el: HTMLElement, min = FIT_MIN_HEIGHT): number {
  const top = el.getBoundingClientRect().top + window.scrollY
  let below = 0
  for (let next = el.nextElementSibling; next; next = next.nextElementSibling) {
    const style = getComputedStyle(next)
    if (style.display === 'none' || style.position === 'fixed' || style.position === 'absolute') continue
    below += next.getBoundingClientRect().height
  }
  return Math.max(min, Math.floor(window.innerHeight - top - below))
}

export function useFitViewportHeight(target: Ref<HTMLElement | null>, opts: { min?: number; onFit?: () => void } = {}) {
  let resizeObserver: ResizeObserver | null = null
  let rootStyleWatch: MutationObserver | null = null
  let siblingWatch: MutationObserver | null = null

  function fit() {
    const el = target.value
    if (!el) return
    const height = measureFitHeight(el, opts.min)
    // 只在真的变了时才写：ResizeObserver 回调里无条件写样式会把自己再叫醒一轮。
    if (el.style.height !== `${height}px`) el.style.height = `${height}px`
    opts.onFit?.()
  }

  function observeSiblings() {
    const el = target.value
    if (!el?.parentElement || typeof ResizeObserver === 'undefined') return
    resizeObserver?.disconnect()
    // 顶栏、横幅、页脚任何一个变高变矮，都要重新算。
    resizeObserver = new ResizeObserver(fit)
    for (const sibling of el.parentElement.children) if (sibling !== el) resizeObserver.observe(sibling)
  }

  onMounted(() => {
    fit()
    window.addEventListener('resize', fit)
    observeSiblings()
    const parent = target.value?.parentElement
    if (typeof MutationObserver !== 'undefined') {
      // 订阅横幅出现 / 收起时会改 :root 上的 --kite-banner-h。
      rootStyleWatch = new MutationObserver(fit)
      rootStyleWatch.observe(document.documentElement, { attributes: true, attributeFilter: ['style'] })
      // 兄弟节点增删（横幅、页脚晚于本页挂载）：重新登记观察并重算。
      if (parent) {
        siblingWatch = new MutationObserver(() => {
          observeSiblings()
          fit()
        })
        siblingWatch.observe(parent, { childList: true })
      }
    }
  })
  onBeforeUnmount(() => {
    window.removeEventListener('resize', fit)
    resizeObserver?.disconnect()
    rootStyleWatch?.disconnect()
    siblingWatch?.disconnect()
  })

  return { fit }
}
