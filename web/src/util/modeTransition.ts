// 仅用户主动切换创作与开发时播放过场，首登、深链和刷新时不播。
//
// 开发 → 创作（3.6 秒，不含等数据）：
//   当前开发页像一张纸从顶上撕下（1.0 s，中间停一下）→ 团成纸团、抛物线丢出、落地弹一下（1.0 s）→
//   空白纸面上用简笔线条一笔笔画出创作台：顶栏 → 接着做 → 墙格子 → 底部输入区（1.6–3.3 s，与抛纸团重叠 0.4 s）→
//   线稿淡出、真实页面露出（0.3 s）。线稿画完时作品墙还没取回，就停在线稿上「描边呼吸」等它，不另出加载动画。
// 创作 → 开发（1.8 秒）：创作页当一块幕布，先往下轻轻一拽、布面起伏，再往上收，褶皱堆到顶上后消失。
//
// 做法（不截图、不用整页截图库）：
//   · 点切换的那一刻，把当前页面的 DOM 克隆一份（cloneNode，真实 DOM，不是图片）放进全屏浮层；路由同时照常切过去，
//     新页面在浮层下面立刻开始取数据——到终态时内容已经就位，不会再等一轮加载。
//   · 撕口与卷边（Canvas 2D）、团纸折面与纸团（WebGL）、布褶与下摆（WebGL）画在叠在副本上的画布里，
//     画布交给 Worker 按墙钟逐帧画（modeTransition.worker.ts / modeTransitionPaint.ts）；
//     副本自己只做 transform / opacity，撕完后裁一次、团的时候 clip-path 收成团（只在 .mt-tear 上）。
//   · 线稿是独立 SVG 文件（public/create/sketch-create-*.svg），描边动画写在文件自己里（stroke-dashoffset）。
//   · 不支持把画布交给 Worker：同一份绘制在主线程上跑；连 WebGL 都没有：150 ms 淡出。
//   · 任何点击、按键、滚轮、触摸都直接到终态（摘掉浮层），事件照常落到真实页面上，不吞。
//   · 新的一次切换直接打断上一次：上一次先到终态，新的一次从那里开始。
//   · 系统开了「减少动态效果」：两边都换成 150 ms 的淡出。
import '../styles/modeTransition.css'
import { rng, tearClipPoints } from './modeTransitionGeom'
import type { PaintInit, Rgb } from './modeTransitionPaint'

export type TransitionDir = 'toCreate' | 'toDevelop'

/** 时间表（毫秒）。数字写死在，判据 K-C16 按它断言。 */
export const MODE_TRANSITION = {
  toCreate: { tear: 0, tearPause: 450, tearResume: 600, crumple: 1000, throw: 1450, ballGone: 2000, sketch: 1600, sketchDone: 3300, reveal: 300, total: 3600 },
  toDevelop: { tug: 0, lift: 500, gather: 1550, total: 1800 },
  reduced: 150,
} as const

type Run = {
  dir: TransitionDir
  root: HTMLElement
  anims: Animation[]
  timers: number[]
  t0: number
  revealing: boolean
  paint?: PaintHandle
}

let cur: Run | null = null
let createReady = true
let crAllowed = true
const crQueue: Array<() => void> = []
let runNo = 0

/** 浮层根上的 data-phase 记下现在在哪一段（视觉门读它）。 */
function log(phase: string) {
  if (cur) cur.root.dataset.phase = phase
}

function reducedMotion(): boolean {
  return typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

/** 把 #app 克隆一份：去掉 id 与 data-testid（不和真实页面撞），不可聚焦、读屏不读；输入框里写了一半的字照抄。 */
function cloneApp(): { node: HTMLElement; scrollY: number; bg: string } {
  const app = document.getElementById('app') as HTMLElement
  const node = app.cloneNode(true) as HTMLElement
  const srcFields = app.querySelectorAll('textarea, input')
  const dstFields = node.querySelectorAll('textarea, input')
  srcFields.forEach((f, i) => {
    const d = dstFields[i] as HTMLTextAreaElement | HTMLInputElement | undefined
    if (d) d.value = (f as HTMLTextAreaElement).value
  })
  node.removeAttribute('id')
  node.querySelectorAll('[id]').forEach((e) => e.removeAttribute('id'))
  node.querySelectorAll('[data-testid]').forEach((e) => e.removeAttribute('data-testid'))
  node.querySelectorAll('iframe, video, audio, canvas').forEach((e) => e.remove())
  node.setAttribute('inert', '')
  node.setAttribute('aria-hidden', 'true')
  const bg = getComputedStyle(document.body).backgroundColor
  return { node, scrollY: window.scrollY, bg: bg && bg !== 'rgba(0, 0, 0, 0)' ? bg : getComputedStyle(document.documentElement).backgroundColor }
}

/** 一张「纸」：外层负责变换（也是里面 fixed 元素的包含块），内层负责滚到原来的位置（吸顶元素照常吸顶）。 */
function sheetOf(clone: ReturnType<typeof cloneApp>, cls: string): { sheet: HTMLElement; scroller: HTMLElement } {
  const sheet = document.createElement('div')
  sheet.className = `mt-sheet ${cls}`
  sheet.style.backgroundColor = clone.bg
  const scroller = document.createElement('div')
  scroller.className = 'mt-scroller'
  scroller.appendChild(clone.node)
  sheet.appendChild(scroller)
  return { sheet, scroller }
}

const onSkip = () => finishModeTransition()
function listen(on: boolean) {
  const f = on ? window.addEventListener : window.removeEventListener
  for (const t of ['pointerdown', 'keydown', 'wheel', 'touchstart'] as const) f.call(window, t, onSkip, { capture: true })
}

function animate(el: HTMLElement, frames: Keyframe[], opts: KeyframeAnimationOptions): void {
  if (!cur || typeof el.animate !== 'function') return
  cur.anims.push(el.animate(frames, { fill: 'forwards', ...opts }))
}
function at(ms: number, fn: () => void) {
  if (!cur) return
  cur.timers.push(window.setTimeout(fn, ms))
}

// ── 绘制：撕口、卷边、团纸折面、纸团、布褶都画在画布上（modeTransitionPaint.ts）。
//    能交给 Worker 就在 Worker 里画（新页面挂载时主线程忙，画面不跟着卡）；不能就在主线程画；
//    浏览器连 WebGL 都没有，就退回 150 ms 淡出。
type Canvases = Record<string, HTMLCanvasElement>
type PaintHandle = { stop: () => void }

let glOk: boolean | null = null
function canPaint(): boolean {
  if (glOk === null) {
    try {
      const c = document.createElement('canvas')
      const gl = c.getContext('webgl')
      glOk = !!(gl && document.createElement('canvas').getContext('2d'))
      // 只是探一下能不能画，探完就还回去，不占一个名额。
      try {
        gl?.getExtension('WEBGL_lose_context')?.loseContext()
      } catch {
        // 已经丢了就不用再丢
      }
    } catch {
      glOk = false
    }
  }
  return glOk
}

function canvas(cls: string, w: number, h: number, scale: number, css: Partial<CSSStyleDeclaration> = {}): HTMLCanvasElement {
  const c = document.createElement('canvas')
  c.className = `mt-cv ${cls}`
  c.width = Math.max(1, Math.round(w * scale))
  c.height = Math.max(1, Math.round(h * scale))
  c.style.width = `${w}px`
  c.style.height = `${h}px`
  Object.assign(c.style, css)
  return c
}

/** 页面在某一点看上去的底色：从那一点最上层的元素往外找第一个不透明的背景（手机应用页这类自带深色底的页面，纸背跟着它） */
function pageColorAt(x: number, y: number, fallback: string): string {
  let el = typeof document.elementFromPoint === 'function' ? document.elementFromPoint(x, y) : null
  while (el && el !== document.documentElement) {
    const c = getComputedStyle(el).backgroundColor
    const m = c.match(/[\d.]+/g)
    if (m && (m.length < 4 || Number(m[3]) > 0.6)) return c
    el = el.parentElement
  }
  return fallback
}

const rgbOf = (s: string): Rgb => {
  const m = s.match(/[\d.]+/g)
  return m && m.length >= 3 ? [Number(m[0]) / 255, Number(m[1]) / 255, Number(m[2]) / 255] : [1, 1, 1]
}

// 绘制线程预热：页面空闲时先起两个线程、把着色器编译好；点切换时直接拿来用，用掉了再在空闲时补上。
// 这样点下那一刻不用现加载线程脚本、不用现编译着色器（实测现做会让撕纸晚 0.3 秒才动）。
const spare: Worker[] = []
let warmTimer = 0
const offscreenOk = () => typeof Worker === 'function' && typeof HTMLCanvasElement !== 'undefined' && 'transferControlToOffscreen' in HTMLCanvasElement.prototype
function newWorker(): Worker {
  const w = new Worker(new URL('./modeTransition.worker.ts', import.meta.url), { type: 'module' })
  w.postMessage({ type: 'warm' })
  return w
}
function prewarm(): void {
  window.clearTimeout(warmTimer)
  const go = () => {
    try {
      if (!offscreenOk() || reducedMotion() || !canPaint()) return
      while (spare.length < 2) spare.push(newWorker())
    } catch {
      // 起不来就到时候现起
    }
  }
  const ric = (window as unknown as { requestIdleCallback?: (cb: () => void, o?: { timeout: number }) => number }).requestIdleCallback
  warmTimer = window.setTimeout(() => (ric ? ric(go, { timeout: 1500 }) : go()), 300)
}
if (typeof window !== 'undefined' && typeof document !== 'undefined') {
  if (document.readyState === 'complete') prewarm()
  else window.addEventListener('load', () => prewarm(), { once: true })
}

function startPainter(init: Omit<PaintInit, 'canvases' | 'elapsed'>, groups: Canvases[], run: Run): PaintHandle {
  const base = init
  // 离点下过了多少毫秒，在交出去的那一刻现量（单调时钟）
  const elapsed = () => performance.now() - run.t0
  const fail = () => {
    if (cur === run) finishModeTransition()
  }
  const cvs: Canvases = Object.assign({}, ...groups)
  if (offscreenOk()) {
    try {
      // 每组画布一个线程：撕口（2D）与团纸 / 纸团（WebGL）分开，编译着色器、画 WebGL 时撕口照常走
      const workers = groups.map(() => spare.shift() ?? newWorker())
      workers.forEach((worker, gi) => {
        const off: Record<string, OffscreenCanvas> = {}
        for (const [k, c] of Object.entries(groups[gi])) off[k] = c.transferControlToOffscreen()
        worker.onmessage = (e: MessageEvent<{ type: string; t?: number }>) => {
          if (e.data.type === 'ready') {
            // 对时：线程回报自己算的时刻，比主线程此刻落后（它收到 init 时正忙）就补上；只补落后，不往回拨
            const lag = elapsed() - e.data.t!
            if (lag > 8) worker.postMessage({ type: 'adjust', ms: lag })
          }
          if (e.data.type === 'error') fail()
        }
        worker.onerror = fail
        worker.postMessage({ type: 'init', init: { ...base, elapsed: elapsed(), canvases: off } }, Object.values(off))
      })
      return {
        stop: () => {
          workers.forEach((w) => w.postMessage({ type: 'stop' }))
          window.setTimeout(() => workers.forEach((w) => w.terminate()), 60)
          prewarm()
        },
      }
    } catch {
      // 落到主线程
    }
  }
  let painter: import('./modeTransitionPaint').Painter | null = null
  let stopped = false
  const loop = () => {
    if (!painter || stopped) return
    if (painter.frame(painter.now())) requestAnimationFrame(loop)
  }
  void import('./modeTransitionPaint')
    .then(({ Painter }) => {
      if (stopped) return
      painter = new Painter({ ...base, elapsed: elapsed(), canvases: cvs })
      requestAnimationFrame(loop)
    })
    .catch(fail)
  return {
    stop: () => {
      stopped = true
      painter?.dispose()
      painter = null
    },
  }
}

// ── 撕完之后副本的轮廓：撕开的那块裁掉；团的时候同一组点收成一个圆滑的、低频起伏的团（不是尖刺多边形）──
const poly = (pts: [number, number][]) => `polygon(${pts.map(([x, y]) => `${x.toFixed(1)}px ${y.toFixed(1)}px`).join(', ')})`
function blobPoints(src: [number, number][], W: number, H: number, R: number, k: number, dent: number): [number, number][] {
  const r = rng(41)
  return src.map(([x, y]) => {
    const a = Math.atan2(y - H / 2, x - W / 2)
    const rr = R * (1 + 0.05 * Math.sin(3 * a + 0.4) + 0.03 * Math.sin(5 * a + 1.9)) * (1 - dent * r())
    const bx = W / 2 + rr * Math.cos(a)
    const by = H / 2 + rr * Math.sin(a)
    return [x + (bx - x) * k, y + (by - y) * k]
  })
}

function startToCreate(root: HTMLElement, clone: ReturnType<typeof cloneApp>, run: Run) {
  const T = MODE_TRANSITION.toCreate
  const W = window.innerWidth
  const H = window.innerHeight
  const dpr = Math.min(window.devicePixelRatio || 1, 2)
  const dark = document.documentElement.getAttribute('data-theme') === 'dark'

  // 被撕那页的底色（纸背、本子上留下的那道、纸团都用它）：取页面顶部中间实际看到的底色
  const pageBack = pageColorAt(W / 2, Math.min(H * 0.35, 260), clone.bg)
  // 撕、团、抛这两秒里新页面被纸完全挡住：先不显示（照常挂载、取数据、能点），省下这段时间的栅格化，纸团丢出画面时再显示
  document.documentElement.classList.add('mt-hold')

  // 底下那张空白纸与线稿：线稿在图片插入时就开始计时，文件里前 1.6 s 是空的（那时纸还在撕）
  const paper = document.createElement('div')
  paper.className = 'mt-paper'
  const sketch = document.createElement('img')
  sketch.className = 'mt-sketch'
  sketch.alt = ''
  const sketchSrc = `/create/sketch-create-${W < 768 ? 'phone' : 'wide'}.svg?run=${++runNo}`
  sketch.src = sketchSrc
  paper.append(sketch)
  // 本子上留下的那道毛边（副本 1.0 s 起裁开后从缝里看到）
  const pad = canvas('mt-pad', W, 40, dpr)
  root.append(paper, pad)

  const { sheet } = sheetOf(clone, 'mt-tear')
  const tear = canvas('mt-tear-cv', W, Math.round(H * 0.5), dpr)
  const crumple = canvas('mt-crumple', W, H, 0.4)
  sheet.append(tear, crumple)
  const ground = document.createElement('div')
  ground.className = 'mt-ground'
  ground.style.left = `${W / 2 - 60}px`
  ground.style.top = `${H - 23}px`
  const ballBox = document.createElement('div')
  ballBox.className = 'mt-ball'
  ballBox.style.left = `${W / 2 - 80}px`
  ballBox.style.top = `${H / 2 - 80}px`
  const ball = canvas('mt-ball-cv', 160, 160, dpr)
  ballBox.append(ball)
  root.append(sheet, ground, ballBox)
  ;(sheet.querySelector('.mt-scroller') as HTMLElement).scrollTop = clone.scrollY

  run.paint = startPainter(
    // 撕开处露出的就是底下那张线稿纸：颜色直接取它（.mt-paper）实际算出来的底色，不另写一份
    { dir: 'toCreate', W, H, dpr, dark, pageBg: rgbOf(pageBack), paper: rgbOf(getComputedStyle(paper).backgroundColor) },
    [{ tear, pad }, { crumple, ball }],
    run,
  )

  // 0–1.0 s 撕：画布上画，副本不动。1.0 s 起副本裁掉撕开的那块，整张提起、一把一把团紧（1.0–1.45 s）
  const R = Math.min(W, H) * 0.42
  const BALL_R = 59
  const s = BALL_R / R
  const cut = tearClipPoints(W, H)
  const quad = blobPoints(cut, W, H, R * 1.25, 0.55, 0.05)
  const blob = blobPoints(cut, W, H, R, 1, 0)
  const tf = (y: number, sc: number, r: number, rx = 0) => `perspective(1600px) translateY(${y.toFixed(0)}px) rotateX(${rx}deg) rotate(${r}deg) scale(${sc.toFixed(4)})`
  // 三条动画都从点下那一刻就挂上（0–1.0 s 保持原样不变，step-end），合成器那边的层与遮罩在开头就建好，
  // 1.0 s 换形状时只是换遮罩，不在那一刻现建（实测现建要卡 0.2–0.3 秒）
  const G = (ms: number) => ms / 2000
  const full = cut.map(([x, y], i) => [x, i <= 28 ? -2 : y] as [number, number])
  animate(sheet, [
    { offset: 0, clipPath: poly(full), easing: 'step-end' },
    { offset: G(1000), clipPath: poly(cut), easing: 'cubic-bezier(.4,0,.6,1)' },
    { offset: G(1200), clipPath: poly(quad), easing: 'cubic-bezier(.3,0,.3,1)' },
    { offset: G(1450), clipPath: poly(blob) },
    { offset: 1, clipPath: poly(blob) },
  ], { duration: 2000 })
  animate(sheet, [
    { offset: 0, transform: tf(0, 1, 0), easing: 'step-end' },
    { offset: G(1000), transform: tf(0, 1, 0), easing: 'cubic-bezier(.3,.6,.4,1)' },
    { offset: G(1080), transform: tf(-4, 1.015, 0, -6), easing: 'cubic-bezier(.5,0,.3,1)' },
    { offset: G(1130), transform: tf(-H * 0.02, 0.56, -38, -3), easing: 'ease-out' },
    { offset: G(1180), transform: tf(-H * 0.02, 0.54, -44), easing: 'cubic-bezier(.5,0,.3,1)' },
    { offset: G(1300), transform: tf(-H * 0.035, s * 1.75, -110), easing: 'ease-out' },
    { offset: G(1340), transform: tf(-H * 0.035, s * 1.62, -118), easing: 'cubic-bezier(.5,0,.3,1)' },
    { offset: G(1450), transform: tf(-H * 0.04, s, -160) },
    { offset: 1, transform: tf(-H * 0.04, s, -160) },
  ], { duration: 2000 })
  animate(sheet, [{ offset: 0, opacity: 1 }, { offset: G(1400), opacity: 1 }, { offset: G(1470), opacity: 0 }, { offset: 1, opacity: 0 }], { duration: 2000 })
  // 团纸折痕的画布 1.0 s 前是空的：先不显示，合成时少一层全屏的透明画布
  animate(crumple, [{ offset: 0, opacity: 0, easing: 'step-end' }, { offset: G(1000), opacity: 1 }, { offset: 1, opacity: 1 }], { duration: 2000 })
  animate(pad, [{ offset: 0, opacity: 1 }, { offset: 1300 / 2000, opacity: 1 }, { offset: 1600 / 2000, opacity: 0 }, { offset: 1, opacity: 0 }], { duration: 2000 })

  // 纸团（WebGL，自转在画布里）：1.35–1.47 s 与团好的纸交叉淡入，抛物线丢出，落地压扁、回弹、再落、滚出去
  const total = T.ballGone
  const o = (ms: number) => ms / total
  const floor = H / 2 - BALL_R - 14
  const bt = (x: number, y: number, sx: number, sy = sx) => `translate(${x.toFixed(0)}px, ${y.toFixed(0)}px) scale(${sx}, ${sy})`
  const y0 = -H * 0.04
  animate(ballBox, [
    { offset: 0, transform: bt(0, y0, 1.62), easing: 'linear' },
    { offset: o(1340), transform: bt(0, y0, 1.62), easing: 'cubic-bezier(.5,0,.3,1)' },
    { offset: o(1450), transform: bt(0, y0, 1), easing: 'cubic-bezier(.2,.6,.4,1)' },
    { offset: o(1640), transform: bt(W * 0.2, -H * 0.24, 0.97, 1.03), easing: 'cubic-bezier(.6,0,.9,.6)' },
    { offset: o(1800), transform: bt(W * 0.32, floor - 4, 0.95, 1.06), easing: 'linear' },
    { offset: o(1820), transform: bt(W * 0.33, floor, 1.18, 0.82), easing: 'cubic-bezier(.3,.7,.4,1)' },
    { offset: o(1860), transform: bt(W * 0.35, floor - H * 0.035, 0.94, 1.08), easing: 'cubic-bezier(.2,.6,.4,1)' },
    { offset: o(1890), transform: bt(W * 0.37, floor - H * 0.06, 1), easing: 'cubic-bezier(.6,0,.9,.6)' },
    { offset: o(1950), transform: bt(W * 0.41, floor, 1.08, 0.93), easing: 'ease-out' },
    { offset: o(1975), transform: bt(W * 0.44, floor, 1), easing: 'cubic-bezier(.4,0,.8,.6)' },
    { offset: 1, transform: bt(W * 0.6, floor, 1) },
  ], { duration: total })
  animate(ballBox, [{ offset: 0, opacity: 0 }, { offset: o(1350), opacity: 0 }, { offset: o(1470), opacity: 1 }, { offset: 1, opacity: 1 }], { duration: total })
  // 地上的影子：纸团越低越实、越大
  const gt = (x: number, sc: number) => `translateX(${x.toFixed(0)}px) scale(${sc})`
  animate(ground, [
    { offset: 0, transform: gt(0, 0.55), opacity: 0 },
    { offset: o(1350), transform: gt(0, 0.55), opacity: 0 },
    { offset: o(1450), transform: gt(0, 0.55), opacity: 0.12, easing: 'cubic-bezier(.2,.6,.4,1)' },
    { offset: o(1640), transform: gt(W * 0.2, 0.45), opacity: 0.08, easing: 'cubic-bezier(.6,0,.9,.6)' },
    { offset: o(1820), transform: gt(W * 0.33, 1.1), opacity: 0.5, easing: 'cubic-bezier(.2,.6,.4,1)' },
    { offset: o(1890), transform: gt(W * 0.37, 0.8), opacity: 0.3, easing: 'cubic-bezier(.6,0,.9,.6)' },
    { offset: o(1950), transform: gt(W * 0.41, 1.05), opacity: 0.5, easing: 'ease-out' },
    { offset: o(1975), transform: gt(W * 0.44, 1), opacity: 0.45, easing: 'cubic-bezier(.4,0,.8,.6)' },
    { offset: 1, transform: gt(W * 0.6, 1), opacity: 0.45 },
  ], { duration: total })

  log('tear')
  at(T.tearPause, () => log('tear-pause'))
  at(T.tearResume, () => log('tear'))
  at(T.crumple, () => log('crumple'))
  at(T.throw, () => log('throw'))
  at(T.sketch, () => log('sketch'))
  at(T.ballGone, () => {
    sheet.remove()
    ballBox.remove()
    ground.remove()
    pad.remove()
    run.paint?.stop()
    document.documentElement.classList.remove('mt-hold')
    allowCrMode()
  })
  at(T.sketchDone, () => {
    if (createReady) reveal()
    else {
      log('wait')
      sketch.classList.add('breathe')
    }
  })

  function reveal() {
    if (!cur || cur.revealing) return
    cur.revealing = true
    log('reveal')
    sketch.classList.remove('breathe')
    const a = typeof paper.animate === 'function' ? paper.animate([{ opacity: 1 }, { opacity: 0 }], { duration: T.reveal, easing: 'ease-out', fill: 'forwards' }) : null
    if (!a) return finishModeTransition()
    cur.anims.push(a)
    a.onfinish = () => finishModeTransition()
  }
  revealHook = reveal
}

function startToDevelop(root: HTMLElement, clone: ReturnType<typeof cloneApp>, run: Run) {
  const T = MODE_TRANSITION.toDevelop
  const W = window.innerWidth
  const H = window.innerHeight
  const theme = document.documentElement.getAttribute('data-theme') ?? 'light'
  // 幕布整体（外层）只做 transform；页面副本自己不动、不裁、不重绘。布褶、织物噪点、带重量的下摆都画在一张 WebGL 画布上
  //（Worker 里画），叠在副本上、连着挂到幕布下沿外面。
  const curtain = document.createElement('div')
  curtain.className = 'mt-curtain-wrap cr-mode'
  curtain.setAttribute('data-theme', theme)
  const { sheet } = sheetOf(clone, 'mt-curtain')
  sheet.style.backgroundColor = ''
  const HEM = 80
  const cloth = canvas('mt-cloth', W, H + HEM, 0.5)
  curtain.append(sheet, cloth)
  const gather = canvas('mt-gather', W, 72, 1)
  root.append(curtain, gather)
  ;(sheet.querySelector('.mt-scroller') as HTMLElement).scrollTop = clone.scrollY
  const pageBg = rgbOf(getComputedStyle(sheet).backgroundColor)

  run.paint = startPainter({ dir: 'toDevelop', W, H, dpr: 1, dark: theme === 'dark', pageBg, paper: pageBg }, [{ cloth, gather }], run)

  const total = T.total
  const o = (ms: number) => ms / total
  // 先往下轻拽（0–0.2 s）、回弹（0.2–0.5 s），再往上收（0.5–1.55 s），褶在顶上堆起、收走（1.55–1.8 s）
  // 收到顶要连下摆一起出画面：多走下摆那一截
  animate(curtain, [
    { offset: 0, transform: 'translateY(0px)', easing: 'cubic-bezier(.2,.7,.3,1)' },
    { offset: o(200), transform: 'translateY(18px)', easing: 'cubic-bezier(.4,0,.6,1)' },
    { offset: o(360), transform: 'translateY(-5px)', easing: 'ease-in-out' },
    { offset: o(500), transform: 'translateY(0px)', easing: 'cubic-bezier(.55,0,.25,1)' },
    { offset: o(1550), transform: `translateY(calc(-100% - ${HEM}px))` },
    { offset: 1, transform: `translateY(calc(-100% - ${HEM}px))` },
  ], { duration: total })
  // 堆在顶上的那一条：只用 transform（scaleY 长出来、translateY 收走）
  animate(gather, [
    { offset: 0, transform: 'translateY(0) scaleY(0)', opacity: 1 },
    { offset: o(600), transform: 'translateY(0) scaleY(0)', opacity: 1, easing: 'ease-in-out' },
    { offset: o(1450), transform: 'translateY(0) scaleY(0.9)', opacity: 1, easing: 'ease-out' },
    { offset: o(1550), transform: 'translateY(0) scaleY(1)', opacity: 1, easing: 'cubic-bezier(.5,0,.8,.6)' },
    { offset: o(1700), transform: 'translateY(-35%) scaleY(1)', opacity: 1, easing: 'ease-in' },
    { offset: 1, transform: 'translateY(-110%) scaleY(1)', opacity: 0 },
  ], { duration: total })
  log('tug')
  at(T.lift, () => log('lift'))
  at(T.gather, () => log('gather'))
  at(T.total, () => finishModeTransition())
}

let revealHook: (() => void) | null = null

function allowCrMode() {
  crAllowed = true
  while (crQueue.length) crQueue.shift()!()
}

/** 点了切换：先把当前页面克隆进浮层，再由调用方照常写偏好、切路由。 */
export function beginModeTransition(dir: TransitionDir): void {
  if (cur) finishModeTransition()
  if (typeof document === 'undefined' || !document.getElementById('app')) return
  const clone = cloneApp()
  const root = document.createElement('div')
  root.className = 'mt-root'
  root.dataset.testid = 'mode-transition'
  root.dataset.dir = dir
  root.setAttribute('aria-hidden', 'true')
  document.body.appendChild(root)
  cur = { dir, root, anims: [], timers: [], t0: performance.now(), revealing: false }
  createReady = dir !== 'toCreate'
  crAllowed = dir !== 'toCreate'
  revealHook = null
  listen(true)

  // 减少动态效果，或浏览器画不了（没有 WebGL）：150 ms 淡出
  if (reducedMotion() || !canPaint()) {
    const { sheet } = sheetOf(clone, dir === 'toDevelop' ? 'cr-mode' : '')
    if (dir === 'toDevelop') {
      sheet.setAttribute('data-theme', document.documentElement.getAttribute('data-theme') ?? 'light')
      sheet.style.backgroundColor = ''
    }
    root.appendChild(sheet)
    ;(sheet.querySelector('.mt-scroller') as HTMLElement).scrollTop = clone.scrollY
    log('fade')
    animate(sheet, [{ opacity: 1 }, { opacity: 0 }], { duration: MODE_TRANSITION.reduced, easing: 'linear' })
    at(MODE_TRANSITION.reduced, () => finishModeTransition())
    return
  }
  if (dir === 'toCreate') startToCreate(root, clone, cur)
  else startToDevelop(root, clone, cur)
}

/** 直接到终态：摘掉浮层，真实页面本来就在下面。 */
export function finishModeTransition(): void {
  if (!cur) return
  const run = cur
  log('done')
  cur = null
  revealHook = null
  listen(false)
  run.timers.forEach((t) => clearTimeout(t))
  run.anims.forEach((a) => a.cancel())
  run.paint?.stop()
  run.root.remove()
  document.documentElement.classList.remove('mt-hold')
  createReady = true
  allowCrMode()
}

/** 创作台的作品墙取回来了（或确定是空墙 / 取失败）。线稿已画完在等它，就开始露出真实页面。 */
export function markCreateReady(): void {
  createReady = true
  if (cur && cur.root.dataset.phase === 'wait') revealHook?.()
}

/**
 * 创作台换上自己的颜色（给 <html> 加 .cr-mode）要等纸团丢出画面：
 * 撕的那张纸还是开发页的副本，令牌一换它就变色了。没有过场时立即执行。
 */
export function whenCrModeAllowed(fn: () => void): void {
  if (crAllowed) fn()
  else crQueue.push(fn)
}

export function modeTransitionActive(): boolean {
  return cur !== null
}
