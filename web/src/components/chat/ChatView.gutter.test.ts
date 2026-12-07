// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import ChatView from './ChatView.vue'
import type { ChatEntry } from './chatTypes'

// 滚动条贴正文：滚动元素只到正文栏右边缘，右侧空白不在滚动元素里。
// 鼠标停在右侧空白滚轮时，滚的仍是对话流；缩放手势不转；按行 / 按页的滚轮换算成像素。
const text = (id: string, seq: number): ChatEntry => ({ kind: 'text', id, seq, turn: 1, text: `第 ${seq} 段` }) as ChatEntry
const view = (extra: Record<string, unknown> = {}) => {
  setActivePinia(createPinia())
  return mount(ChatView, {
    props: { entries: [text('a', 1), text('b', 2)], agent: 'Codex', load: 'ready', loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: async (id: string) => ({ sessionId: 's', actionId: id, ok: true, epoch: 'e', rev: 1, items: [] }), ...extra },
    global: { stubs: { RouterLink: true } },
  })
}
const wheel = (init: WheelEventInit) => new WheelEvent('wheel', { bubbles: true, cancelable: true, ...init })

describe('右侧空白滚轮转给对话流', () => {
  it('右侧空白在滚动元素外，滚轮滚的是对话流', () => {
    const w = view()
    const scroller = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    const gutter = w.get('[data-testid="chat-gutter"]').element as HTMLElement
    expect(scroller.contains(gutter)).toBe(false)
    scroller.scrollTop = 100
    const e = wheel({ deltaY: 120 })
    gutter.dispatchEvent(e)
    expect(scroller.scrollTop).toBe(220)
    expect(e.defaultPrevented).toBe(true)
    const up = wheel({ deltaY: -60 })
    gutter.dispatchEvent(up)
    expect(scroller.scrollTop).toBe(160)
  })
  it('按住 Ctrl 的滚轮（缩放手势）不转', () => {
    const w = view()
    const scroller = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    scroller.scrollTop = 100
    const e = wheel({ deltaY: 120, ctrlKey: true })
    w.get('[data-testid="chat-gutter"]').element.dispatchEvent(e)
    expect(scroller.scrollTop).toBe(100)
    expect(e.defaultPrevented).toBe(false)
  })
  it('按行滚动每行 16px，按页滚动每页一屏高', () => {
    const w = view()
    const scroller = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    const gutter = w.get('[data-testid="chat-gutter"]').element
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, value: 500 })
    scroller.scrollTop = 0
    gutter.dispatchEvent(wheel({ deltaY: 3, deltaMode: 1 }))
    expect(scroller.scrollTop).toBe(48)
    gutter.dispatchEvent(wheel({ deltaY: 1, deltaMode: 2 }))
    expect(scroller.scrollTop).toBe(548)
  })
  it('只有横向滚动时不拦', () => {
    const w = view()
    const scroller = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    scroller.scrollTop = 10
    const e = wheel({ deltaX: 40 })
    w.get('[data-testid="chat-gutter"]').element.dispatchEvent(e)
    expect(scroller.scrollTop).toBe(10)
    expect(e.defaultPrevented).toBe(false)
  })
})

// 跟随与「回到最新」分开判（用户实报「跟我抢进度」）：正在输出时往上滚，头一两下就要松手，内容再变高不能拉回底部；
// 停在真正的底部时内容变高照旧跟到底。走真实组件：几何用 defineProperty 喂，列的尺寸变化用能手动触发的 ResizeObserver。
describe('输出时往上滚不被拉回', () => {
  const resizeCbs: Array<(l: unknown[]) => void> = []
  afterEach(() => {
    vi.unstubAllGlobals()
    resizeCbs.length = 0
  })
  async function streaming(extra: Record<string, unknown> = {}) {
    vi.stubGlobal(
      'ResizeObserver',
      class {
        constructor(cb: (l: unknown[]) => void) {
          resizeCbs.push(cb)
        }
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    )
    const w = view(extra)
    await nextTick()
    const scroller = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    let height = 2000
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, value: 500 })
    Object.defineProperty(scroller, 'scrollHeight', { configurable: true, get: () => height })
    const scrollTo = async (top: number) => {
      scroller.scrollTop = top
      scroller.dispatchEvent(new Event('scroll'))
      await nextTick()
    }
    const grow = async (to: number) => {
      const before = scroller.scrollTop
      height = to
      for (const cb of resizeCbs) cb([])
      await nextTick()
      // 真实浏览器里程序改 scrollTop 之后会补一个滚动事件。
      if (scroller.scrollTop !== before) scroller.dispatchEvent(new Event('scroll'))
    }
    // 内容变矮（渲染窗把行换成估高占位）：浏览器把 scrollTop 夹到新的最大值，并发一个滚动事件。
    const shrink = async (to: number) => {
      height = to
      scroller.scrollTop = Math.min(scroller.scrollTop, to - 500)
      scroller.dispatchEvent(new Event('scroll'))
      for (const cb of resizeCbs) cb([])
      await nextTick()
    }
    await scrollTo(1500) // 距底 0：在跟随
    return { w, scroller, scrollTo, grow, shrink }
  }
  it('小幅往上滚（还没到「回到最新」出现的距离）后内容变高，scrollTop 不动', async () => {
    const { scroller, scrollTo, grow, shrink } = await streaming()
    await scrollTo(1440) // 往上 60px：距底 60，刚过按钮阈值之内的一小步
    await grow(2300)
    expect(scroller.scrollTop).toBe(1440)
    await grow(2600)
    expect(scroller.scrollTop).toBe(1440)
    // 内容变矮、scrollTop 被浏览器夹到最底：这不是用户滚到底，不能因此恢复跟随；之后变高仍不拉回。
    await shrink(1900)
    expect(scroller.scrollTop).toBe(1400)
    await grow(2300)
    expect(scroller.scrollTop).toBe(1400)
  })
  it('停在真正的底部时内容变高仍跟到底；往上滚过又回到底部后恢复跟随', async () => {
    const { scroller, scrollTo, grow } = await streaming()
    await grow(2300)
    expect(scroller.scrollTop).toBe(2300)
    await scrollTo(1700) // 往上滚，松手
    await grow(2600)
    expect(scroller.scrollTop).toBe(1700)
    await scrollTo(2100) // 回到距底 0（2600 - 2100 - 500）
    await grow(2900)
    expect(scroller.scrollTop).toBe(2900)
  })
  it('用户翻上去之后重新载入（读取中 → 就绪）不被拉到底；首次就绪与停在底部时照常到底', async () => {
    const { w, scroller, scrollTo } = await streaming()
    await scrollTo(1400) // 往上翻 100px，松手
    await w.setProps({ load: 'loading' })
    await w.setProps({ load: 'ready' })
    await nextTick()
    expect(scroller.scrollTop).toBe(1400)
    await scrollTo(1500) // 回到最底
    await w.setProps({ load: 'loading' })
    await w.setProps({ load: 'ready' })
    await nextTick()
    expect(scroller.scrollTop).toBe(2000)
  })
  // 子任务弹窗开着：正文不跟随，新内容只记「有新消息」；关上时若已不在最底，记为松手，位置不动（KQ3 I2 / I3）。
  it('子任务弹窗开着时内容变高，正文不动；关上后位置不变并提示有新消息', async () => {
    const sub = { kind: 'action', id: 'sa', seq: 3, turn: 1, tool: 'Agent', actionKind: 'agent', summary: {}, status: 'done', subtask: { title: '整理发布说明', state: 'running', startedAt: Date.now() } } as ChatEntry
    const entries = [text('a', 1), text('b', 2), sub]
    const { w, scroller, grow } = await streaming({ entries })
    await w.get('[data-testid="chat-subtask-bar"]').trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="subtask-dialog-panel"]')).not.toBeNull()
    await w.setProps({ entries: [...entries, text('c', 4)] })
    await grow(2300)
    expect(scroller.scrollTop).toBe(1500)
    ;(document.querySelector('[data-testid="viewer-close"]') as HTMLElement).click()
    await nextTick()
    expect(scroller.scrollTop).toBe(1500)
    const latest = w.get('[data-testid="chat-to-latest"]')
    expect(latest.attributes('data-fresh')).toBe('true')
    w.unmount()
  })
})
