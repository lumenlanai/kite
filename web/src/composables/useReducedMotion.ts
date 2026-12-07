import { onBeforeUnmount, ref, type Ref } from 'vue'

// useReducedMotion：响应式读 prefers-reduced-motion。JS 侧据此关掉视频自播 /
// tour spotlight 过渡 / 高亮动画（CSS @media 兜不到的行为差异）。SSR / 无 matchMedia 环境回落 false。
export function useReducedMotion(): Ref<boolean> {
  const reduced = ref(false)
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return reduced
  }
  const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
  reduced.value = mq.matches
  const onChange = (e: MediaQueryListEvent) => {
    reduced.value = e.matches
  }
  // addEventListener 是现代 API；旧 Safari 用 addListener 兜底。
  if (typeof mq.addEventListener === 'function') {
    mq.addEventListener('change', onChange)
    onBeforeUnmount(() => mq.removeEventListener('change', onChange))
  } else if (typeof (mq as unknown as { addListener?: unknown }).addListener === 'function') {
    const legacy = mq as unknown as {
      addListener: (cb: (e: MediaQueryListEvent) => void) => void
      removeListener: (cb: (e: MediaQueryListEvent) => void) => void
    }
    legacy.addListener(onChange)
    onBeforeUnmount(() => legacy.removeListener(onChange))
  }
  return reduced
}
