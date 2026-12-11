// 对话栏的版式：对话页与群聊页共用这一份，宽度与左右留白只在这里定。
//   · 可用宽 < 780：对话栏占满，左右各留 16；
//   · 其余：对话栏 = min(860, 可用宽 − 2×48)，在主区居中，左右各留 20——两侧对称，没有挂件压在一边。
import { computed, onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'

const COL_MAX = 860
const SIDE = 48
const FULL_BELOW = 780
/** 栏内正文左右留白：居中版式 20，占满版式 16。 */
const COL_PAD = { center: 20, full: 16 } as const

interface ChatColumn {
  mode: 'full' | 'center'
  /** 栏左边到主区左边的距离。 */
  x: number
  /** 栏宽（占满版式等于可用宽）。 */
  col: number
}

function chatColumnOf(width: number): ChatColumn {
  if (width < FULL_BELOW) return { mode: 'full', x: 0, col: width }
  const col = Math.min(COL_MAX, width - SIDE * 2)
  return { mode: 'center', x: Math.round((width - col) / 2), col }
}

/** 量根元素的宽，给出版式与要挂在根元素 style 上的变量（--chv-x / --chv-col / --chv-pad）。根元素可以晚一点才出现。 */
export function useChatColumn(root: Ref<HTMLElement | null>) {
  const layout = ref<ChatColumn>(chatColumnOf(0))
  let ro: ResizeObserver | null = null
  function measure() {
    layout.value = chatColumnOf(root.value?.clientWidth ?? 0)
  }
  let attached: HTMLElement | null = null
  function attach(el: HTMLElement | null) {
    if (el === attached) return
    ro?.disconnect()
    ro = null
    attached = el
    if (!el) return
    measure()
    if (typeof ResizeObserver !== 'undefined') {
      ro = new ResizeObserver(measure)
      ro.observe(el)
    }
  }
  onMounted(() => attach(root.value))
  watch(root, attach, { flush: 'post' })
  onBeforeUnmount(() => ro?.disconnect())
  const frame = computed(() => ({
    '--chv-x': `${layout.value.x}px`,
    '--chv-col': layout.value.mode === 'full' ? '100%' : `${layout.value.col}px`,
    '--chv-pad': `${layout.value.mode === 'full' ? COL_PAD.full : COL_PAD.center}px`,
  }))
  return { layout, frame }
}
