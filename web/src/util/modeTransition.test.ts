import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// 过场的绘制线程与着色器不在单测里跑：Painter 换成空壳，时间表、跳过、叠层、退路这些逻辑照真的走。
vi.mock('./modeTransitionPaint', () => ({
  warmShaders: () => undefined,
  Painter: class {
    now = () => 0
    adjust = () => undefined
    dispose = () => undefined
    frame = () => false
  },
}))

type Call = { el: Element; frames: Record<string, unknown>[]; duration: number; cancel: ReturnType<typeof vi.fn> }
let calls: Call[] = []
let reduced = false
let webgl = true

beforeEach(() => {
  vi.useFakeTimers()
  vi.resetModules()
  calls = []
  reduced = false
  webgl = true
  document.body.innerHTML = '<div id="app"><textarea>一只猫</textarea></div>'
  document.documentElement.className = ''
  // Element.prototype.animate 用记录调用的桩：duration 一到就触发 onfinish，和浏览器一样。
  Element.prototype.animate = function (this: Element, frames: Keyframe[], o: KeyframeAnimationOptions) {
    const a = { onfinish: null as null | (() => void), cancel: vi.fn() }
    calls.push({ el: this, frames: frames as Record<string, unknown>[], duration: Number(o.duration), cancel: a.cancel })
    setTimeout(() => a.onfinish?.(), Number(o.duration))
    return a as unknown as Animation
  } as never
  window.matchMedia = ((q: string) => ({ matches: reduced && q.includes('reduce') })) as never
  HTMLCanvasElement.prototype.getContext = ((kind: string) => (kind === 'webgl' && !webgl ? null : {})) as never
})
afterEach(() => {
  vi.useRealTimers()
  document.body.innerHTML = ''
})

const load = () => import('./modeTransition')
const roots = () => document.querySelectorAll('[data-testid="mode-transition"]')
const phase = () => (roots()[0] as HTMLElement | undefined)?.dataset.phase
const ADVANCE = (ms: number) => vi.advanceTimersByTimeAsync(ms)

const GROUPS: Array<[string, () => Promise<void>]> = [
  ['① 校验过场动画的时间常量', async () => {
    const { MODE_TRANSITION: T } = await load()
    expect(T.toCreate).toMatchObject({ total: 3600, sketchDone: 3300, reveal: 300, ballGone: 2000, tear: 0, tearPause: 450, tearResume: 600, crumple: 1000, throw: 1450, sketch: 1600 })
    expect([T.toDevelop.total, T.toDevelop.lift, T.toDevelop.gather, T.reduced]).toEqual([1800, 500, 1550, 150])
  }],
  ['② 开发 → 创作：作品墙没回来就等，回来才露出，其后 300 毫秒结束', async () => {
    const m = await load()
    m.beginModeTransition('toCreate')
    await ADVANCE(3299)
    expect(phase()).not.toBe('wait')
    await ADVANCE(1)
    expect(phase()).toBe('wait')
    m.markCreateReady()
    expect(phase()).toBe('reveal')
    await ADVANCE(299)
    expect(roots()).toHaveLength(1)
    await ADVANCE(1)
    expect(roots()).toHaveLength(0)
  }],
  ['③ 创作台换颜色（.cr-mode）要等纸团出画面：2000 毫秒前不执行', async () => {
    const m = await load()
    const fn = vi.fn()
    m.beginModeTransition('toCreate')
    m.whenCrModeAllowed(fn)
    await ADVANCE(1999)
    expect(fn).not.toHaveBeenCalled()
    await ADVANCE(1)
    expect(fn).toHaveBeenCalledTimes(1)
  }],
  ['④ 点击 / 按键 / 滚轮 / 触摸：同一次派发内浮层摘掉、动画取消、不吞操作', async () => {
    const m = await load()
    for (const type of ['keydown', 'pointerdown', 'wheel', 'touchstart']) {
      calls = []
      m.beginModeTransition('toDevelop')
      expect(roots()).toHaveLength(1)
      const ev = new Event(type, { bubbles: true, cancelable: true })
      window.dispatchEvent(ev)
      expect(roots(), type).toHaveLength(0)
      expect(calls.length).toBeGreaterThan(0)
      calls.forEach((c) => expect(c.cancel, type).toHaveBeenCalled())
      expect(ev.defaultPrevented, type).toBe(false)
    }
  }],
  ['⑤ 过场中再开一次：只有一个浮层，方向是新的', async () => {
    const m = await load()
    m.beginModeTransition('toCreate')
    m.beginModeTransition('toDevelop')
    expect(roots()).toHaveLength(1)
    expect((roots()[0] as HTMLElement).dataset.dir).toBe('toDevelop')
  }],
  ['⑥ 减少动态效果 / 浏览器没有 WebGL：只淡出 150 毫秒，不撕不画', async () => {
    for (const dir of ['toCreate', 'toDevelop'] as const) {
      for (const why of ['reduced', 'noWebgl']) {
        vi.resetModules()
        reduced = why === 'reduced'
        webgl = why !== 'noWebgl'
        calls = []
        const m = await load()
        m.beginModeTransition(dir)
        expect(phase(), `${dir}/${why}`).toBe('fade')
        expect(calls.map((c) => c.duration)).toEqual([150])
        expect(document.querySelector('.mt-tear, canvas')).toBeNull()
        await ADVANCE(150)
        expect(roots(), `${dir}/${why}`).toHaveLength(0)
        expect(document.documentElement.classList.contains('mt-hold')).toBe(false)
      }
    }
  }],
  ['⑦ 浮层动画只动 transform / opacity 这几项；clipPath 只在撕纸那张纸上', async () => {
    const m = await load()
    const ALLOWED = new Set(['transform', 'transformOrigin', 'opacity', 'offset', 'easing'])
    for (const dir of ['toCreate', 'toDevelop'] as const) {
      calls = []
      m.beginModeTransition(dir)
      expect(calls.length).toBeGreaterThan(0)
      for (const c of calls) {
        for (const f of c.frames) {
          for (const k of Object.keys(f)) {
            if (k === 'clipPath') expect(c.el.classList.contains('mt-tear'), `${dir} clipPath 所在元素`).toBe(true)
            else expect(ALLOWED.has(k), `${dir} 关键帧属性 ${k}`).toBe(true)
          }
        }
      }
      m.finishModeTransition()
    }
  }],
]

describe('模式切换过场', () => {
  it.each(GROUPS)('%s', async (_name, run) => {
    await run()
  })
})
