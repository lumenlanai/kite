// @vitest-environment jsdom
// 验证渲染窗的锚定、挂载上限、固定行和跨卸载的展开状态。
// 用一个最小宿主驱动 useRenderWindow；行高由 test/fakeLayout 按 data-h 排出来。
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, h, provide, reactive, ref, shallowRef } from 'vue'
import { installFakeLayout } from '../../test/fakeLayout'
import { MAX_MOUNTED_ROWS, MOUNT_BATCH, useRenderWindow } from './useRenderWindow'
import { chatExpandKey } from './chatExpand'
import ChatThought from './ChatThought.vue'

interface Row {
  key: string
}
const rowsOf = (from: number, n: number): Row[] => Array.from({ length: n }, (_, i) => ({ key: `r${from + i}` }))

function harness(init: Row[], o: { pinned?: (r: Row) => boolean; thoughts?: boolean } = {}) {
  const rows = shallowRef<Row[]>(init)
  const heights = reactive(new Map<string, number>())
  const expand = reactive(new Map<string, boolean>())
  let api!: ReturnType<typeof useRenderWindow<Row>>
  const Host = defineComponent({
    setup() {
      const scroller = ref<HTMLElement | null>(null)
      const list = ref<HTMLElement | null>(null)
      provide(chatExpandKey, { get: (k) => expand.get(k) ?? false, set: (k, v) => (v ? expand.set(k, true) : expand.delete(k)) })
      api = useRenderWindow<Row>({
        rows: () => rows.value,
        weight: () => 100,
        scroller,
        list,
        pinned: (r) => o.pinned?.(r) ?? false,
        stickTail: () => false,
        following: () => false,
        toBottom: () => {},
      })
      return () =>
        h('div', { ref: scroller, 'data-fake-scroller': '' }, [
          h(
            'div',
            { ref: list, 'data-fake-list': '' },
            api.blocks.value.map((b) =>
              b.type === 'gap'
                ? h('div', { key: b.key, class: 'chv-gap', style: { height: `${b.px}px` } })
                : h(
                    'div',
                    { key: b.key, ref: (el) => api.track(b.key, el as Element | null), 'data-fake-row': '', 'data-key': b.key, 'data-h': String(heights.get(b.key) ?? 50) },
                    o.thoughts ? [h(ChatThought, { text: b.key, expandKey: `th:${b.key}` })] : [b.key],
                  ),
            ),
          ),
        ])
    },
  })
  const w = mount(Host, { attachTo: document.body })
  const sc = () => w.get('[data-fake-scroller]').element as HTMLElement
  const el = (key: string) => w.find(`[data-key="${key}"]`)
  /** 用户滚到某处：记锚点、重算渲染窗（与 ChatView 的 onScroll 同一顺序）。 */
  async function scrollTo(top: number) {
    sc().scrollTop = top
    api.capture()
    api.refresh()
    await flushPromises()
    api.measure()
    await flushPromises()
  }
  /** 视口里第一条可见的行与它离视口顶的距离。 */
  function firstVisible(): { key: string; top: number } {
    for (const n of w.findAll('[data-fake-row]')) {
      const r = n.element.getBoundingClientRect()
      if (r.bottom > 1) return { key: n.attributes('data-key')!, top: r.top }
    }
    throw new Error('no visible row')
  }
  return { w, rows, heights, expand, api: () => api, sc, el, scrollTo, firstVisible }
}

let layout: ReturnType<typeof installFakeLayout> | null = null
afterEach(() => {
  layout?.restore()
  layout = null
  document.body.innerHTML = ''
})

describe('F-V5 锚定', () => {
  it('往上补 200 条：视口首条可见行的屏幕位置变化 ≤ 1px', async () => {
    layout = installFakeLayout({ height: 600 })
    const t = harness(rowsOf(1000, 300))
    await flushPromises()
    await t.scrollTo(5000)
    const before = t.firstVisible()
    t.rows.value = [...rowsOf(800, 200), ...t.rows.value]
    await flushPromises()
    const r = t.el(before.key)
    expect(r.exists()).toBe(true)
    expect(Math.abs(r.element.getBoundingClientRect().top - before.top)).toBeLessThanOrEqual(1)
    expect(t.sc().scrollTop).toBeGreaterThan(5000 + 200 * 28) // 视口上方确实多了 200 行
  })
  it('视口上方一行变高 300px：视口首条可见行的屏幕位置变化 ≤ 1px', async () => {
    layout = installFakeLayout({ height: 600 })
    const t = harness(rowsOf(0, 300))
    await flushPromises()
    await t.scrollTo(5000)
    const before = t.firstVisible()
    const above = t.w.findAll('[data-fake-row]').map((n) => n.attributes('data-key')!).find((k) => t.el(k).element.getBoundingClientRect().bottom < 0)!
    expect(above).toBeTruthy()
    t.heights.set(above, 350)
    await flushPromises()
    // 行高变化由 ResizeObserver 报上来；测试环境里手动量一遍。
    t.api().measure()
    await flushPromises()
    expect(Math.abs(t.el(before.key).element.getBoundingClientRect().top - before.top)).toBeLessThanOrEqual(1)
  })
})

describe('一下跳到还没挂的地方', () => {
  it('从远处直接回到顶部：停在顶部，不被视口外的行拽走（重算估高之后也一样）', async () => {
    layout = installFakeLayout({ height: 600 })
    const t = harness(rowsOf(0, 400))
    await flushPromises()
    await t.scrollTo(0)
    await t.scrollTo(15000)
    await t.scrollTo(0)
    expect(t.sc().scrollTop).toBeLessThanOrEqual(1)
    expect(t.el('r0').exists()).toBe(true)
    await settle(t, 20)
    expect(t.sc().scrollTop).toBeLessThanOrEqual(1)
    expect(t.firstVisible().key).toBe('r0')
  })
})

describe('F-V6 渲染窗', () => {
  it('挂载的行不超过 160；钉住的行不论在哪都挂着', async () => {
    // 视口很高（3000px）、行很矮：上下各 1.5 屏内的行远多于 160。
    layout = installFakeLayout({ height: 3000 })
    const t = harness(rowsOf(0, 2000), { pinned: (r) => r.key === 'r3' })
    t.heights.clear()
    for (let i = 0; i < 2000; i++) t.heights.set(`r${i}`, 20)
    vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame'] })
    try {
      await flushPromises()
      await t.scrollTo(20000)
      // 视口外的行会分批挂载，等动画帧队列排空、DOM 更新完再数行。
      await vi.runAllTimersAsync()
      await flushPromises()
      const mounted = t.w.findAll('[data-fake-row]').map((n) => n.attributes('data-key'))
      expect(mounted.length).toBeLessThanOrEqual(MAX_MOUNTED_ROWS)
      expect(mounted.length).toBeGreaterThan(100)
      expect(mounted).toContain('r3')
      expect(t.api().mounted.value.size).toBe(mounted.length)
    } finally {
      t.w.unmount()
      vi.useRealTimers()
    }
  })
  it('展开状态：行被卸下再挂回来，照旧展开', async () => {
    layout = installFakeLayout({ height: 600 })
    const t = harness(rowsOf(0, 400), { thoughts: true })
    await flushPromises()
    await t.scrollTo(0)
    expect(t.el('r2').exists()).toBe(true)
    // 展开 r2 的说明（对话页那一份状态）。
    t.expand.set('th:r2', true)
    await flushPromises()
    expect(t.el('r2').get('[data-testid="chat-thought"]').attributes('data-open')).toBe('true')
    // 滚远：r2 卸下。
    await t.scrollTo(15000)
    expect(t.el('r2').exists()).toBe(false)
    // 滚回来：r2 挂回，仍是展开的；别的行没被连带展开。
    await t.scrollTo(0)
    expect(t.el('r2').get('[data-testid="chat-thought"]').attributes('data-open')).toBe('true')
    expect(t.el('r3').get('[data-testid="chat-thought"]').attributes('data-open')).toBe('false')
  })
})

/** 数一段操作里读了几次几何（getBoundingClientRect；排版桩之上再包一层计数）。 */
function countRects() {
  const real = Element.prototype.getBoundingClientRect
  const box = { n: 0 }
  Element.prototype.getBoundingClientRect = function (this: Element) {
    box.n++
    return real.call(this)
  }
  return { box, restore: () => (Element.prototype.getBoundingClientRect = real) }
}
/** 连走几帧，直到渲染窗不再变（分批挂载要几帧才补满）。 */
async function settle(t: ReturnType<typeof harness>, frames = 60) {
  for (let i = 0; i < frames; i++) {
    t.api().refresh()
    await flushPromises()
    t.api().measure()
    await flushPromises()
  }
}

describe('读几何的次数', () => {
  it('一次窗口变化里读几何的次数有固定上限，不随挂着的行数增长', async () => {
    // 行很矮、挂满 160 行：视口上方挂着几十行。逐行读的写法要读几十次，二分只要十来次。
    layout = installFakeLayout({ height: 1200 })
    const t = harness(rowsOf(0, 3000))
    for (let i = 0; i < 3000; i++) t.heights.set(`r${i}`, 10)
    await flushPromises()
    await t.scrollTo(16000)
    await settle(t)
    expect(t.api().mounted.value.size).toBe(MAX_MOUNTED_ROWS)
    const c = countRects()
    try {
      await t.scrollTo(16300)
    } finally {
      c.restore()
    }
    expect(c.box.n).toBeLessThanOrEqual(32)
    // 视口顶上照旧是挂着的行（行高 10、行距 6：第一条可见行的顶边离视口顶不到一个行距加行高）。
    const f = t.firstVisible()
    expect(f.top).toBeGreaterThan(-10)
    expect(f.top).toBeLessThanOrEqual(16)
  })
})

describe('视口外分批挂载', () => {
  it('跳到远处：视口里的行当帧挂完、视口里不露占位；视口外每帧最多新挂 MOUNT_BATCH 行，几帧后补满', async () => {
    layout = installFakeLayout({ height: 600 })
    const t = harness(rowsOf(0, 400))
    await flushPromises()
    await settle(t, 10)
    const before = new Set(t.api().mounted.value)
    // 一帧：滚到远处、重算一次。
    t.sc().scrollTop = 15000
    t.api().capture()
    t.api().refresh()
    // 这一帧挂了哪些：重算是同步的，当场取（等下去下一帧的 requestAnimationFrame 可能已经接着挂了一批）。
    const thisFrame = new Set(t.api().mounted.value)
    await flushPromises()
    const rows = t.w.findAll('[data-fake-row]')
    const inView = rows.filter((n) => {
      const r = n.element.getBoundingClientRect()
      return r.bottom > 0 && r.top < 600
    })
    expect(inView.length).toBeGreaterThan(5)
    const gapsInView = t.w.findAll('.chv-gap').filter((n) => {
      const r = n.element.getBoundingClientRect()
      return r.bottom > 1 && r.top < 599 && r.height > 0
    })
    expect(gapsInView.length).toBe(0)
    const viewKeys = new Set(inView.map((n) => n.attributes('data-key')!))
    for (const k of viewKeys) expect(thisFrame.has(k), k).toBe(true)
    const freshOutside = [...thisFrame].filter((k) => !before.has(k) && !viewKeys.has(k))
    expect(freshOutside.length).toBeGreaterThan(0)
    expect(freshOutside.length).toBeLessThanOrEqual(MOUNT_BATCH)
    // 再走几帧：上下各 1.5 屏都补上了。
    await settle(t, 20)
    const sc = t.sc()
    const covered = t.w.findAll('[data-fake-row]').map((n) => n.element.getBoundingClientRect())
    const top = Math.min(...covered.map((r) => r.top))
    const bottom = Math.max(...covered.map((r) => r.bottom))
    expect(top).toBeLessThanOrEqual(-1.5 * 600 + 56)
    expect(bottom).toBeGreaterThanOrEqual(600 + 1.5 * 600 - 56)
    expect(sc.scrollTop).toBeGreaterThan(14000)
  })
})
