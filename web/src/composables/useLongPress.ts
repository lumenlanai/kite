// 触屏长按手势：500ms 内未发生明显移动（>10px）则回调触点坐标，
// 用于在移动端用「长按」替代桌面「右键」唤出 ContextMenu。手势失败仍有省略号按钮兜底（长按是增强、非唯一路径）。
// 返回的 onTouchStart/onTouchMove/onTouchEnd/onTouchCancel 直接绑到目标元素的同名事件。纯前端、无副作用全局监听。
import { onBeforeUnmount } from 'vue'

const LONG_PRESS_MS = 500
const MOVE_TOLERANCE_PX = 10

export interface LongPressHandlers {
  onTouchStart: (e: TouchEvent) => void
  onTouchMove: (e: TouchEvent) => void
  onTouchEnd: () => void
  onTouchCancel: () => void
}

// cb 收到长按触发时的视口坐标（x,y），与桌面 contextmenu 的 clientX/clientY 同义，可直接喂 ContextMenu。
export function useLongPress(cb: (x: number, y: number) => void): LongPressHandlers {
  let timer: ReturnType<typeof setTimeout> | null = null
  let startX = 0
  let startY = 0

  function clear() {
    if (timer) {
      clearTimeout(timer)
      timer = null
    }
  }

  function onTouchStart(e: TouchEvent) {
    const t = e.touches[0]
    if (!t) return
    startX = t.clientX
    startY = t.clientY
    clear()
    timer = setTimeout(() => {
      timer = null
      cb(startX, startY)
    }, LONG_PRESS_MS)
  }

  function onTouchMove(e: TouchEvent) {
    if (!timer) return
    const t = e.touches[0]
    if (!t) return
    if (Math.abs(t.clientX - startX) > MOVE_TOLERANCE_PX || Math.abs(t.clientY - startY) > MOVE_TOLERANCE_PX) {
      clear() // 移动超阈 = 在滚动/选择，取消长按
    }
  }

  function onTouchEnd() {
    clear()
  }
  function onTouchCancel() {
    clear()
  }

  onBeforeUnmount(clear)

  return { onTouchStart, onTouchMove, onTouchEnd, onTouchCancel }
}
