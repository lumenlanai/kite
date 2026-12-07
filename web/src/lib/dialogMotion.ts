// 弹框进出场动效的公共常量与锚点计算（S2-8）。
//
// 节奏：弹出 300ms 带一点回弹（与顶栏菜单 / 流量面板的 wb-pop 同一条贝塞尔，是一家人），收回 220ms 干脆；
// 都落在「约 0.2–0.35 秒」内。时长只在这里定一次：DialogMotion 把它们写成 CSS 变量给样式用，
// 也用同一份数算「离场结束」的兜底计时——两处各写一个数，迟早有一边改了另一边没改。
export const DIALOG_ENTER_MS = 300
export const DIALOG_LEAVE_MS = 220
// 系统开了「减少动态效果」：只留淡入淡出，且更短。
export const DIALOG_REDUCED_MS = 120
// 离场计时比样式时长多留的余量。计时必须 ≥ 样式时长：先卸载就会把收回动画截断在半途。
export const DIALOG_SETTLE_MS = 60

export interface DialogOrigin {
  x: number
  y: number
}

export interface DialogAnchor {
  // 触发它的元素（关闭后焦点回到这里）；没有按钮的入口（深链等）为 null。
  el: HTMLElement | null
  // 元素中心的视口坐标；null = 从屏幕中央出现。
  origin: DialogOrigin | null
}

const NONE: DialogAnchor = { el: null, origin: null }

// 把「谁触发的」换成锚点。接受元素或事件（取 currentTarget，没有就取 target 的最近按钮）。
// 必须在事件处理的同步段里调用：事件走完 currentTarget 会被浏览器清掉。
export function anchorOf(from?: Element | Event | null): DialogAnchor {
  if (!from) return NONE
  let el: Element | null = null
  if (typeof Event !== 'undefined' && from instanceof Event) {
    const cur = from.currentTarget
    const tgt = from.target
    if (cur instanceof Element) el = cur
    else if (tgt instanceof Element) el = tgt.closest('button, a, [role="button"]') ?? tgt
  } else if (from instanceof Element) {
    el = from
  }
  if (!(el instanceof HTMLElement)) return NONE
  const r = el.getBoundingClientRect()
  // 隐藏 / 未布局的元素量出来是 0×0：给了原点也只会让弹框从左上角飞出来，不如回到中央。
  if (r.width === 0 && r.height === 0) return { el, origin: null }
  return { el, origin: { x: r.left + r.width / 2, y: r.top + r.height / 2 } }
}
