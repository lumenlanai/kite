// 过场的绘制线程：主线程把画布交过来（transferControlToOffscreen），这里按墙钟逐帧画。
// 新页面在主线程挂载、取数据时，撕口、纸团、布褶照常一帧一帧走，不跟着卡。
import { Painter, warmShaders, type PaintInit } from './modeTransitionPaint'

type Msg = { type: 'warm' } | { type: 'init'; init: PaintInit } | { type: 'adjust'; ms: number } | { type: 'stop' }

const scope = self as unknown as {
  postMessage: (m: unknown) => void
  requestAnimationFrame?: (cb: () => void) => number
  onmessage: ((e: MessageEvent<Msg>) => void) | null
}
let painter: Painter | null = null
let stopped = false
const next = (cb: () => void) => (typeof scope.requestAnimationFrame === 'function' ? scope.requestAnimationFrame(cb) : setTimeout(cb, 16))

function loop() {
  if (!painter || stopped) return
  let more = false
  try {
    more = painter.frame(painter.now())
  } catch (err) {
    stopped = true
    scope.postMessage({ type: 'error', message: String(err) })
    return
  }
  if (more) next(loop)
}

scope.onmessage = (e) => {
  const m = e.data
  if (m.type === 'warm') {
    try {
      warmShaders()
    } catch {
      // 预热失败不要紧，开播时照常编译
    }
  } else if (m.type === 'init') {
    try {
      painter = new Painter(m.init)
    } catch (err) {
      scope.postMessage({ type: 'error', message: String(err) })
      return
    }
    scope.postMessage({ type: 'ready', t: Math.round(painter.now()) })
    next(loop)
  } else if (m.type === 'adjust') {
    // 主线程对过时：收到 init 时本线程还在忙（例如预热还没编完），起点算晚了这么多毫秒，补回来
    painter?.adjust(m.ms)
  } else if (m.type === 'stop') {
    stopped = true
    // 线程随后就会被终止，但上下文要等回收才算还；先显式释放，来回切换时活着的上下文数才不涨。
    painter?.dispose()
    painter = null
  }
}
