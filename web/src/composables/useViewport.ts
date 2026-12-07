// 单一断点真相源：narrow（innerWidth ≤ 680）= 移动布局。
// 动机：narrow 此前只在 App.vue 本地 ref；路由守卫等也要判 narrow，不能各算各的
// （多个 resize 监听 + 漂移）。抽成**模块级单例**——一个 ref + 一个 resize 监听，所有消费者共享，
// SSR / 测试安全。NARROW_MAX 必须与 kite.css @media(max-width:680px) 断点严格一致。
import { onMounted, onUnmounted, readonly, ref } from 'vue'

const NARROW_MAX = 680 // 与 kite.css @media(max-width:680px) 断点严格一致
const narrow = ref(false) // 模块级单例：全应用共享同一个值
let listeners = 0

function recompute() {
  narrow.value = typeof window !== 'undefined' && window.innerWidth <= NARROW_MAX
}
// 模块加载即算一次（覆盖「组件挂载前就读 narrow」的同步场景，如路由守卫 / 首屏）。
recompute()

// isNarrowViewport 给**组件之外**的消费者用（路由守卫）：那里没有生命周期，调 useViewport() 会
// 触发 onMounted 警告，而守卫每次导航都要现算一次最准的值（用户可能横竖屏切换后才点链接）。
export function isNarrowViewport(): boolean {
  recompute()
  return narrow.value
}

export function useViewport() {
  onMounted(() => {
    if (listeners++ === 0) {
      recompute()
      window.addEventListener('resize', recompute)
    }
  })
  onUnmounted(() => {
    // 引用计数归零才摘监听；防御负数（重复卸载）。
    if (listeners > 0 && --listeners === 0) window.removeEventListener('resize', recompute)
  })
  return { narrow: readonly(narrow), NARROW_MAX }
}
