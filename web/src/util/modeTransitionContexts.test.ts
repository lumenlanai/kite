import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// 用真的 Painter、真的过场代码，只把浏览器的画布换成会计数的假画布：
// 每开一个 WebGL 上下文 +1，被 loseContext 释放 −1。来回切换 30 次后，活着的上下文数必须回到 0，不能一路涨。
let active = 0
let peak = 0
const owner = new WeakMap<object, Record<string, unknown>>()

function fakeGl() {
  let lost = false
  const lose = { loseContext: () => { if (!lost) { lost = true; active-- } } }
  return new Proxy({}, {
    get: (_t, prop) => {
      if (prop === 'getExtension') return (name: string) => (name === 'WEBGL_lose_context' ? lose : null)
      if (prop === 'getShaderParameter' || prop === 'getProgramParameter') return () => true
      return () => ({})
    },
  })
}
function getContext(this: object, kind: string) {
  const mine = owner.get(this) ?? {}
  owner.set(this, mine)
  if (!mine[kind]) {
    mine[kind] = kind === 'webgl' ? fakeGl() : new Proxy({}, { get: () => () => ({}) })
    if (kind === 'webgl') peak = Math.max(peak, ++active)
  }
  return mine[kind]
}
class FakeOffscreen { constructor(public width = 1, public height = 1) {} getContext = getContext }

beforeEach(() => {
  active = 0
  peak = 0
  vi.useFakeTimers()
  vi.resetModules()
  document.body.innerHTML = '<div id="app"><textarea>一只猫</textarea></div>'
  window.matchMedia = ((q: string) => ({ matches: false, media: q })) as never
  // 过场的动画对象换成空壳：真的 Animation 被取消时 finished 会拒绝，成了未处理的错误。
  Element.prototype.animate = (() => ({ cancel: () => undefined, onfinish: null })) as never
  HTMLCanvasElement.prototype.getContext = getContext as never
  vi.stubGlobal('OffscreenCanvas', FakeOffscreen)
  vi.spyOn(window, 'postMessage').mockImplementation(() => undefined)
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('模式切换过场的 WebGL 上下文', () => {
  it('来回切换 30 次（主线程画与线程里画两条路），活着的上下文数每次回到 0、不增长', async () => {
    // 主线程画：开始 → 画笔建好（动态加载后才建）→ 结束
    const m = await import('./modeTransition')
    await import('./modeTransitionPaint') // 先加载好，过场里的动态加载就只差一个微任务
    for (let i = 0; i < 30; i++) {
      m.beginModeTransition(i % 2 ? 'toDevelop' : 'toCreate')
      await vi.advanceTimersByTimeAsync(0) // 让动态加载的 Painter 建起来
      expect(active, `第 ${i + 1} 次过场中`).toBeGreaterThan(0)
      m.finishModeTransition()
      expect(active, `第 ${i + 1} 次结束后`).toBe(0)
    }
    expect(peak).toBeLessThanOrEqual(5) // 一次过场最多：撕口之外的 4 张 WebGL 画布 + 探测

    // 线程里画：预热（三段着色器）→ 开播（两组画布）→ 停止。线程脚本直接装进当前上下文，按它收的消息驱动。
    await import('./modeTransition.worker')
    const send = (data: unknown) => (self as unknown as { onmessage: (e: { data: unknown }) => void }).onmessage({ data })
    const canvases = () => ({ crumple: new FakeOffscreen(40, 40), ball: new FakeOffscreen(160, 160), cloth: new FakeOffscreen(40, 40), gather: new FakeOffscreen(40, 40) })
    const init = { dir: 'toCreate', W: 100, H: 100, dpr: 1, dark: false, pageBg: [1, 1, 1], paper: [1, 1, 1], elapsed: 0 }
    active = 0
    for (let i = 0; i < 30; i++) {
      send({ type: 'warm' })
      expect(active, `第 ${i + 1} 次预热后`).toBe(0)
      send({ type: 'init', init: { ...init, canvases: canvases() } })
      expect(active, `第 ${i + 1} 次开播后`).toBeGreaterThan(0)
      send({ type: 'stop' })
      expect(active, `第 ${i + 1} 次停止后`).toBe(0)
    }
  })
})
