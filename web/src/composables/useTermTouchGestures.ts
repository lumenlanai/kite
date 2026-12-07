// 终端触摸手势状态机（由 TerminalView 抽出以便单测）：
//   单指 = 滚动接管（xterm6 单指触摸滚动是死代码，必须自己接管，见下），双指 = pinch 调字号（WS-3 原逻辑迁入）。
//   仅窄屏（isNarrow ≤680）生效，桌面全 no-op、零回归。
//
// ── 为什么要接管单指滚动（2026-07-01 真机诊断 + Chrome 实证）──
// `@xterm/xterm@6.0.0` 内嵌的 VS Code Gesture 类的激活入口 `Gesture.addTarget()` 在构建产物中从未被调用
// （grep 实证：1 处定义、0 处调用）→ xterm6 不处理 touch 事件；且 5.5 起 `.xterm-viewport` 是假滚动条
// （空 div，仅画滚动条），滚动全由 wheel 事件驱动。于是移动端单指滑动什么都不做、touchmove 冒泡给浏览器
// 变成整页平移（真机反馈「终端不滚、页面乱飞」）。
//
// ── 滚动路线（Chrome 149 headless 实证，探针脚本见 PR）──
// xterm6 的 wheel 消费分两路，DOM 结构 .xterm-screen → .xterm-scrollable-element(滚动监听) → .terminal.xterm(协议监听)：
//   a) 协议路（鼠标跟踪开启 / alternate buffer）：监听在 term.element 上，读**原始 e.deltaY**——
//      合成 WheelEvent 派发到 `.xterm-screen`（必须是 screen：派发到 term.element 不经过内层滚动包裹层）
//      冒泡上来即被正确翻译成 SGR 滚轮序列（\x1b[<64/65;col;rowM）或 alternate-scroll 方向键（\x1b[A/B），
//      SGR/X10 编码协商、application cursor keys 全复用 xterm 自身管线，不自己拼序列。实证：claude 形态
//      （normal buffer + ?1000h/?1006h）单发合成 wheel 即上行一条 SGR、viewport 不本地滚。
//   b) 本地 scrollback 路（normal buffer 且无鼠标跟踪）：VS Code ScrollableElement 经 StandardWheelEvent
//      归一化，它**优先读 legacy `wheelDeltaY`**；而 Chrome 对合成（非 isTrusted）事件合成 `wheelDeltaY ===
//      deltaY`（真实事件是反号），实证方向翻转；显式传 `wheelDeltaY: -deltaY` 虽在 Chrome 被采纳，但该
//      非标成员在 WebKit（iOS）上行为无法本地实证 → 这一路**不用合成 wheel**，改走公共 API
//      `term.scrollLines()`：纯本地视图滚动、无协议参与、各浏览器确定性一致。
// 方向语义：手指下滑 = 看更早历史 = wheel deltaY 为负 / scrollLines 负。
//
// ── tap 不受影响 ──
// slop（10px）内的点按不接管、不 preventDefault，touchend 后浏览器照常合成 click →
// 父层「点终端聚焦 / 升草稿层」不变；一旦位移超 slop 浏览器即不再派发 click（各内核一致行为），
// 因此滚动拖拽天然不会误触发点按语义，无需跨组件 hack。
import { onBeforeUnmount, ref, type Ref } from 'vue'

// 与 xterm Terminal 的最小结构耦合（单测可注入假 term，不依赖 @xterm/xterm 类型）。
export interface TermTouchTarget {
  rows: number
  element?: HTMLElement | null
  options: { fontSize?: number }
  buffer: { active: { type: string } }
  modes: { mouseTrackingMode: string }
  scrollLines: (amount: number) => void
}

export interface UseTermTouchGesturesOptions {
  isNarrow: () => boolean
  term: () => TermTouchTarget | null
  fontMin: number
  fontMax: number
  /** pinch 起始字号回落（term.options.fontSize 可能 undefined，如 mock/初始）。 */
  fallbackFontSize: () => number
  /** pinch 松手：把最终字号一次性持久化（termPrefs.set → 深 watch 热更新 + doFit + 上报）。 */
  commitFontSize: (px: number) => void
}

export interface TermTouchGestures {
  onTouchStart: (e: TouchEvent) => void
  onTouchMove: (e: TouchEvent) => void
  onTouchEnd: (e: TouchEvent) => void
  onTouchCancel: () => void
  /** pinch 过程中浮显的当前字号（px），松手 ~700ms 后清 null。 */
  pinchHud: Ref<number | null>
}

/** 单指纵向位移超过该值才进入滚动态（之内视为点按，交还浏览器合成 click）。 */
const SCROLL_SLOP_PX = 10
/** 协议路每「格」发一发合成 wheel 的 deltaY 模：≥50 避开 xterm consumeWheelEvent 对小 delta 的 0.3 阻尼。 */
const WHEEL_NOTCH_DELTA_PX = 60
/** 量不到真实 cell 高度（如测试环境 clientHeight=0）时的回落值。 */
const FALLBACK_CELL_PX = 16
/** 单次 touchmove 最多派发的 wheel 事件数（安全上限，防异常大位移打爆）。 */
const MAX_NOTCHES_PER_MOVE = 40
const PINCH_HUD_LINGER_MS = 700

type Mode = 'idle' | 'pending' | 'scrolling' | 'pinching'

// 两触点间距（pinch 比例基准）。
function touchDist(t: TouchList): number {
  const a = t[0],
    b = t[1]
  return Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY)
}

export function useTermTouchGestures(opts: UseTermTouchGesturesOptions): TermTouchGestures {
  const pinchHud = ref<number | null>(null)
  let pinchHudTimer: ReturnType<typeof setTimeout> | null = null

  let mode: Mode = 'idle'
  // 单指滚动态
  let startY = 0
  let lastY = 0
  let acc = 0 // 已累计、未消费的纵向位移（px，正 = 手指向下）
  // pinch 态（WS-3 原逻辑迁入，行为不变）
  let pinchStartDist = 0
  let pinchStartFont = 0

  // 一行的 CSS 像素高度：优先量真实渲染（.xterm-screen 高 / rows），量不到回落 FALLBACK_CELL_PX。
  function cellHeightPx(term: TermTouchTarget, screen: Element | null): number {
    // 用视觉高（getBoundingClientRect 反映 CSS transform）而非布局高
    // （clientHeight 无视缩放）：follower 态 stage 被 scale(s<1)，手指位移是视觉像素——布局高换算会把
    // 滚动量放小 1/s（缩得越狠越迟钝）。未缩放时两者相等，controller/passive 路零变化。
    const h = screen instanceof HTMLElement ? screen.getBoundingClientRect().height : 0
    const cell = term.rows > 0 ? h / term.rows : 0
    return cell > 0 && Number.isFinite(cell) ? cell : FALLBACK_CELL_PX
  }

  // 消费累计位移：协议路（鼠标跟踪 / alternate buffer）合成 wheel 派发 .xterm-screen；
  // 本地 scrollback 路走 term.scrollLines()。缘由见文件头注释。
  function consumeScroll(term: TermTouchTarget, touch: { clientX: number; clientY: number }) {
    const screen = term.element?.querySelector('.xterm-screen') ?? null
    const cell = cellHeightPx(term, screen)
    const protocol = term.modes.mouseTrackingMode !== 'none' || term.buffer.active.type === 'alternate'
    if (!protocol) {
      // scrollLines 正 = 向新内容（向下）；acc 正 = 手指向下 = 看更早历史 → 取负。
      const lines = Math.trunc(acc / cell)
      if (lines !== 0) {
        term.scrollLines(-lines)
        acc -= lines * cell
      }
      return
    }
    // 协议路必须派发到 .xterm-screen（实证：派发到 term.element 不经过滚动包裹层，且鼠标坐标须落在
    // screen 界内才可上报）；screen 不在（term 未 open / 极端时序）则诚实 no-op，不自拼序列。
    if (!screen) return
    const rect = screen.getBoundingClientRect()
    const cx = Math.min(Math.max(touch.clientX, rect.left), rect.left + rect.width)
    const cy = Math.min(Math.max(touch.clientY, rect.top), rect.top + rect.height)
    let n = 0
    while (Math.abs(acc) >= cell && n < MAX_NOTCHES_PER_MOVE) {
      const dir = acc > 0 ? -1 : 1 // 手指向下（acc>0）= 看历史 = wheel deltaY 负
      screen.dispatchEvent(
        new WheelEvent('wheel', {
          deltaY: dir * WHEEL_NOTCH_DELTA_PX,
          deltaMode: 0,
          bubbles: true,
          cancelable: true,
          clientX: cx,
          clientY: cy,
        }),
      )
      acc += dir * cell
      n++
    }
  }

  function beginPinch(e: TouchEvent, term: TermTouchTarget) {
    mode = 'pinching'
    acc = 0
    pinchStartDist = touchDist(e.touches)
    pinchStartFont = term.options.fontSize || opts.fallbackFontSize()
    pinchHud.value = pinchStartFont
    e.preventDefault()
  }

  function endPinch(term: TermTouchTarget | null) {
    const final = term?.options.fontSize
    if (typeof final === 'number') opts.commitFontSize(final)
    if (pinchHudTimer) clearTimeout(pinchHudTimer)
    pinchHudTimer = setTimeout(() => {
      pinchHud.value = null
      pinchHudTimer = null
    }, PINCH_HUD_LINGER_MS)
  }

  function onTouchStart(e: TouchEvent) {
    const term = opts.term()
    if (!opts.isNarrow() || !term) return
    if (e.touches.length === 2) {
      // 第二指落下（含单指 pending/scrolling 中途落下）→ 无缝转 pinch。
      beginPinch(e, term)
      return
    }
    if (e.touches.length === 1 && mode === 'idle') {
      // 单指起点：先观望（pending），slop 内不接管——保 tap → click 原生语义。
      mode = 'pending'
      startY = e.touches[0].clientY
      lastY = startY
      acc = 0
    }
  }

  function onTouchMove(e: TouchEvent) {
    const term = opts.term()
    if (!term) return
    if (mode === 'pinching') {
      if (e.touches.length !== 2 || pinchStartDist <= 0) return
      e.preventDefault()
      const ratio = touchDist(e.touches) / pinchStartDist
      const next = Math.min(opts.fontMax, Math.max(opts.fontMin, Math.round(pinchStartFont * ratio)))
      if (term.options.fontSize !== next) {
        term.options.fontSize = next
        pinchHud.value = next
      }
      return
    }
    if (e.touches.length !== 1) return
    const t = e.touches[0]
    if (mode === 'pending') {
      if (Math.abs(t.clientY - startY) <= SCROLL_SLOP_PX) return
      mode = 'scrolling' // 越过 slop 才接管；slop 段位移不计入滚动（起手不跳）
      lastY = t.clientY
    }
    if (mode !== 'scrolling') return
    e.preventDefault() // 接管：不让 touchmove 冒泡成浏览器整页平移（与 .term-host touch-action:none 双保险）
    acc += t.clientY - lastY
    lastY = t.clientY
    consumeScroll(term, t)
  }

  function onTouchEnd(e: TouchEvent) {
    if (mode === 'pinching') {
      if (e.touches.length < 2) {
        endPinch(opts.term())
        // pinch 后余下的单指不再转滚动（避免松一根手指瞬间视口跳动），全部抬起后才可开始新手势
        //（残指期间 mode=idle 且不会再有 touchstart，touchmove 全 no-op）。
        mode = 'idle'
      }
      return
    }
    if (e.touches.length === 0) {
      mode = 'idle'
      acc = 0
    }
  }

  function onTouchCancel() {
    if (mode === 'pinching') endPinch(opts.term())
    mode = 'idle'
    acc = 0
  }

  onBeforeUnmount(() => {
    if (pinchHudTimer) {
      clearTimeout(pinchHudTimer)
      pinchHudTimer = null
    }
  })

  return { onTouchStart, onTouchMove, onTouchEnd, onTouchCancel, pinchHud }
}
