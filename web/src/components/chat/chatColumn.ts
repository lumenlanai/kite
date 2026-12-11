import { computed, onBeforeUnmount, onMounted, ref, type Ref } from 'vue'

// 对话栏版式（用户评审 v4 / v5），对话页（ChatView）与群聊（GroupPane）共用这一套，数值只在这里：
//   · 可用宽不到 780px：对话栏占满，正文左右各留 16px；
//   · 其余：对话栏 = 可用宽 − 两侧各 48，最宽 860，在主区居中，正文左右各留 20px。
// 「可用宽」是挂这一套的根元素自己的宽度（对话页是对话区，群聊是消息区所在的主栏），右栏收起 / 展开时跟着变。
export const CHAT_COL_MAX = 860
export const CHAT_COL_SIDE = 48
export const CHAT_FULL_BELOW = 780
export const CHAT_COL_PAD = { center: 20, full: 16 } as const

export type ChatColumnLayout = { mode: 'full' | 'center'; x: number; col: number }

export function chatColumnOf(w: number): ChatColumnLayout {
  if (w < CHAT_FULL_BELOW) return { mode: 'full', x: 0, col: w }
  const col = Math.min(CHAT_COL_MAX, w - CHAT_COL_SIDE * 2)
  return { mode: 'center', x: Math.round((w - col) / 2), col }
}

/** 量根元素的宽度并给出对话栏的位置；frame 挂在根元素的 style 上，栏用 --chv-x / --chv-col / --chv-pad 排。 */
export function useChatColumn(root: Ref<HTMLElement | null>) {
  const layout = ref<ChatColumnLayout>({ mode: 'full', x: 0, col: 0 })
  let ro: ResizeObserver | null = null
  function measure() {
    layout.value = chatColumnOf(root.value?.clientWidth ?? 0)
  }
  onMounted(() => {
    measure()
    if (root.value && typeof ResizeObserver !== 'undefined') {
      ro = new ResizeObserver(measure)
      ro.observe(root.value)
    }
  })
  onBeforeUnmount(() => ro?.disconnect())
  const frame = computed(() => ({
    '--chv-x': `${layout.value.x}px`,
    '--chv-col': layout.value.mode === 'full' ? '100%' : `${layout.value.col}px`,
    '--chv-pad': `${CHAT_COL_PAD[layout.value.mode]}px`,
  }))
  return { layout, frame, measure }
}
