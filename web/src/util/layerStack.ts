// 浮层与行内确认共用的一摞「层」。点空白处、按 Esc 只收最上面那一层——
// 浮层开在弹框里时，Esc 先收浮层、再按一次才关弹框；点弹框内空白只收浮层，不连弹框一起关。
// 各处浮层不各自挂 document 监听，一律经这里（components/AnchoredPopover、components/ui/InlineConfirm）。
export interface Layer {
  /** 点在这些元素里不算「点空白」（浮层本身、打开它的那颗按钮）。 */
  inside: () => (HTMLElement | null | undefined)[]
  close: () => void
  /** 弹框类：点遮罩由自己处理，点外面不收（遮罩已经盖住了外面）。 */
  modal?: boolean
}

const stack: Layer[] = []

function top(): Layer | undefined {
  return stack[stack.length - 1]
}

function onPointer(e: PointerEvent) {
  const layer = top()
  if (!layer || layer.modal) return
  const target = e.target as Node | null
  if (target && layer.inside().some((el) => el?.contains(target))) return
  layer.close()
}

function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || e.isComposing) return
  const layer = top()
  if (!layer) return
  // 只收最上面一层，不再往外传（外面可能还有带 Esc 的弹框或编辑框）。
  e.stopPropagation()
  e.preventDefault()
  layer.close()
}

function listen(on: boolean) {
  if (on) {
    document.addEventListener('pointerdown', onPointer, true)
    window.addEventListener('keydown', onKey, true)
  } else {
    document.removeEventListener('pointerdown', onPointer, true)
    window.removeEventListener('keydown', onKey, true)
  }
}

export function pushLayer(layer: Layer): () => void {
  if (!stack.length) listen(true)
  stack.push(layer)
  return () => {
    const i = stack.indexOf(layer)
    if (i >= 0) stack.splice(i, 1)
    if (!stack.length) listen(false)
  }
}

/** 这一层是不是现在最上面那层（Tab 移出、别处滚动这类只该由最上层响应的事用它判断）。 */
export function isTopLayer(layer: Layer): boolean {
  return top() === layer
}
