// 对话栏的版式：对话页与群聊页共用这一份，宽度与左右留白只在这里定。
//   · 不到 780px：栏占满，左右各留 16；
//   · 其余：栏 = 可用宽 − 两侧各 48，最宽 860，在主区居中，左右各留 20——两侧对称。
const CHAT_COL_MAX = 860
const CHAT_SIDE = 48
const CHAT_FULL_BELOW = 780
const PAD_FULL = 16
const PAD_CENTER = 20

export interface ChatColumn {
  mode: 'full' | 'center'
  /** 栏左边到主区左边的距离。 */
  x: number
  /** 栏宽。 */
  col: number
  /** 栏内左右留白。 */
  pad: number
}

export function chatColumn(width: number): ChatColumn {
  if (width < CHAT_FULL_BELOW) return { mode: 'full', x: 0, col: width, pad: PAD_FULL }
  const col = Math.min(CHAT_COL_MAX, width - CHAT_SIDE * 2)
  return { mode: 'center', x: Math.round((width - col) / 2), col, pad: PAD_CENTER }
}
