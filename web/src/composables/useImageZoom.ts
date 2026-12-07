// 图片缩放与平移：滚轮以光标为中心缩放、按住拖动平移、两指捏合缩放。
// 适应容器为 1 倍；放大后才能拖，拖动范围夹在「图片边缘不离开视口」之内。
// 算法取自文件预览（FilePreview）里那一份，实现时两处都改用这里，只留一份。
import { computed, ref, type Ref } from 'vue'

export interface ImageZoomOptions {
  min?: number
  max?: number
  /** 滚轮一格的倍率。 */
  step?: number
}

export function useImageZoom(viewport: Ref<HTMLElement | null>, opts: ImageZoomOptions = {}) {
  const min = opts.min ?? 1
  const max = opts.max ?? 8
  const step = opts.step ?? 1.14
  const scale = ref(1)
  const panX = ref(0)
  const panY = ref(0)
  const dragging = ref(false)
  const transform = computed(() => `translate3d(${panX.value}px, ${panY.value}px, 0) scale(${scale.value})`)

  function clampPan() {
    const v = viewport.value
    if (!v || scale.value <= 1) {
      panX.value = 0
      panY.value = 0
      return
    }
    const mx = (v.clientWidth * (scale.value - 1)) / 2
    const my = (v.clientHeight * (scale.value - 1)) / 2
    panX.value = Math.max(-mx, Math.min(mx, panX.value))
    panY.value = Math.max(-my, Math.min(my, panY.value))
  }

  // 以 (clientX, clientY) 为中心缩放：正在看的那一处留在原地。
  function setScale(next: number, clientX?: number, clientY?: number) {
    const prev = scale.value
    const target = Math.max(min, Math.min(max, Math.round(next * 100) / 100))
    if (target === prev) return
    const v = viewport.value
    if (v && clientX != null && clientY != null) {
      const r = v.getBoundingClientRect()
      const px = clientX - (r.left + r.width / 2)
      const py = clientY - (r.top + r.height / 2)
      panX.value = px - ((px - panX.value) / prev) * target
      panY.value = py - ((py - panY.value) / prev) * target
    }
    scale.value = target
    clampPan()
  }

  function reset() {
    scale.value = 1
    panX.value = 0
    panY.value = 0
    dragging.value = false
    pointers.clear()
    pinch = null
  }

  function onWheel(e: WheelEvent) {
    e.preventDefault()
    setScale(scale.value * (e.deltaY < 0 ? step : 1 / step), e.clientX, e.clientY)
  }

  // 指针：一根拖动，两根捏合。
  const pointers = new Map<number, { x: number; y: number }>()
  let pinch: { dist: number; scale: number } | null = null
  const dist = () => {
    const [a, b] = [...pointers.values()]
    return a && b ? Math.hypot(a.x - b.x, a.y - b.y) : 0
  }
  const mid = () => {
    const [a, b] = [...pointers.values()]
    return a && b ? { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 } : null
  }

  function onPointerDown(e: PointerEvent) {
    if (e.pointerType === 'mouse' && e.button !== 0) return
    pointers.set(e.pointerId, { x: e.clientX, y: e.clientY })
    viewport.value?.setPointerCapture?.(e.pointerId)
    if (pointers.size === 2) {
      pinch = { dist: dist(), scale: scale.value }
      dragging.value = false
    } else if (pointers.size === 1 && scale.value > 1) dragging.value = true
  }
  function onPointerMove(e: PointerEvent) {
    const last = pointers.get(e.pointerId)
    if (!last) return
    const now = { x: e.clientX, y: e.clientY }
    pointers.set(e.pointerId, now)
    if (pinch && pointers.size === 2) {
      const d = dist()
      const m = mid()
      if (pinch.dist > 0 && m) setScale(pinch.scale * (d / pinch.dist), m.x, m.y)
      return
    }
    if (dragging.value) {
      panX.value += now.x - last.x
      panY.value += now.y - last.y
      clampPan()
    }
  }
  function onPointerUp(e: PointerEvent) {
    if (!pointers.delete(e.pointerId)) return
    viewport.value?.releasePointerCapture?.(e.pointerId)
    if (pointers.size < 2) pinch = null
    dragging.value = pointers.size === 1 && scale.value > 1
  }

  return { scale, panX, panY, dragging, transform, setScale, reset, clampPan, onWheel, onPointerDown, onPointerMove, onPointerUp }
}
