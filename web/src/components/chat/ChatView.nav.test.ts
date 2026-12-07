// @vitest-environment jsdom
// 覆盖对话页刻度条的悬停、跳转、显隐和右侧空白区滚轮转发。
// jsdom 没有排版：滚动元素、行高、对话页与刻度条的宽高由 test/fakeLayout 桩出来。
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import ChatView from './ChatView.vue'
import ChatNavRail from './ChatNavRail.vue'
import type { ChatEntry } from './chatTypes'
import type { NavIndex } from '../../util/chatNav'

type User = Extract<ChatEntry, { kind: 'user' }>
const user = (seq: number, text: string): User => ({ kind: 'user', id: `u${seq}`, seq, turn: seq, text, attachments: [], source: 'terminal', sender: { kind: 'user', name: '' } })
const reply = (seq: number): ChatEntry => ({ kind: 'text', id: `x${seq}`, seq, turn: seq - 1, text: `第 ${seq} 段回复` }) as ChatEntry

/** 100 轮：每轮一句用户发言 + 一段回复；seq 从 first 起。 */
function conversation(first = 1, turns = 100): ChatEntry[] {
  const out: ChatEntry[] = []
  for (let i = 0; i < turns; i++) {
    const s = first + i * 2
    out.push(user(s, `第 ${i + 1} 个问题`), reply(s + 1))
  }
  return out
}
function navOf(entries: ChatEntry[], extra: NavIndex['entries'] = []): NavIndex {
  const own = entries.filter((e): e is User => e.kind === 'user').map((e, i) => ({ seq: e.seq, id: e.id, off: 1000 + i * 100, head: e.text }))
  const all = [...extra, ...own].sort((a, b) => a.seq - b.seq)
  return { entries: all, total: 1000 + own.length * 100, complete: true, at: 0 }
}

let layout: ReturnType<typeof installFakeLayout> | null = null
function view(props: { entries: ChatEntry[] } & Record<string, unknown>, width = 1280) {
  layout = installFakeLayout({ height: 600, width, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  return mount(ChatView, {
    attachTo: document.body,
    props: { agent: 'Claude Code', load: 'ready', loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: async (id: string) => ({ sessionId: 's', actionId: id, ok: false, reason: 'ended' }), ...props },
    global: { stubs: { RouterLink: true } },
  })
}
beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  vi.useRealTimers()
  layout?.restore()
  layout = null
  document.body.innerHTML = ''
})

/** 浮层里每条标签的中线与它那根刻度的中线（.cnr 坐标），以及引线两端的纵坐标。 */
function geometry(w: ReturnType<typeof mount>) {
  return w.findAll('[data-testid="chat-nav-label"]').map((l) => {
    const id = l.attributes('data-id')!
    const label = parseFloat((l.element as HTMLElement).style.top) + 12
    const tick = parseFloat((w.get(`[data-testid="chat-nav-tick"][data-id="${id}"]`).element as HTMLElement).style.top) + 5
    const lead = w.find(`[data-testid="chat-nav-leader"][data-id="${id}"]`)
    let ends: [number, number] | null = null
    if (lead.exists()) {
      const st = (lead.element as HTMLElement).style
      const deg = parseFloat(/rotate\(([-\d.e]+)deg\)/.exec(st.transform)![1]!)
      const y1 = parseFloat(st.top)
      ends = [y1, y1 + parseFloat(st.width) * Math.sin((deg * Math.PI) / 180)]
    }
    return { id, text: l.text(), label, tick, ends }
  })
}

describe('F-V1 悬停', () => {
  it('移上刻度 120ms 内展开，只放指针附近一段（8 行），移开 150ms 后收回', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    expect(w.find('[data-testid="chat-nav-rail"]').exists()).toBe(true)
    expect(w.find('[data-testid="chat-nav-panel"]').exists()).toBe(false)
    expect(w.findAll('[data-testid="chat-nav-tick"]')).toHaveLength(100)

    // 指针停在第 50 根刻度上。
    const y = parseFloat((w.get('[data-testid="chat-nav-tick"][data-id="u99"]').element as HTMLElement).style.top) + 5
    await w.find('.cnr-track').trigger('mouseenter', { clientY: y })
    await vi.advanceTimersByTimeAsync(120)
    const g = geometry(w)
    expect(g).toHaveLength(8)
    expect(g.map((x) => x.id)).toContain('u99')
    expect(g.find((x) => x.id === 'u99')!.text).toBe('第 50 个问题')
    // 指着的那一行正对它的刻度。
    expect(Math.abs(g.find((x) => x.id === 'u99')!.label - y)).toBeLessThanOrEqual(2)
    // 行与行之间至少一行高（30）。
    for (let i = 1; i < g.length; i++) expect(g[i]!.label - g[i - 1]!.label).toBeGreaterThanOrEqual(30 - 1e-6)
    // 指针下那根刻度和它的标签一起高亮。
    expect(w.get('[data-testid="chat-nav-tick"][data-id="u99"]').classes()).toContain('hot')
    expect(w.get('[data-testid="chat-nav-label"][data-id="u99"]').classes()).toContain('hot')

    await w.find('[data-testid="chat-nav-rail"]').trigger('mouseleave')
    await vi.advanceTimersByTimeAsync(149)
    expect(w.get('[data-testid="chat-nav-rail"]').attributes('data-open')).toBe('true')
    await vi.advanceTimersByTimeAsync(1)
    expect(w.get('[data-testid="chat-nav-rail"]').attributes('data-open')).toBe('false')
    expect(w.findAll('[data-testid="chat-nav-label"]')).toHaveLength(0)
  })

  it('每条标签的中线对着它的刻度（≤ 2px），被挤开的有引线从刻度连到标签', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    await w.find('.cnr-track').trigger('mouseenter', { clientY: 300 })
    await vi.advanceTimersByTimeAsync(120)
    const g = geometry(w)
    expect(g.length).toBeGreaterThan(1)
    for (const x of g) {
      if (Math.abs(x.label - x.tick) <= 2) continue
      expect(x.ends, x.id).not.toBeNull()
      expect(Math.abs(x.ends![0] - x.tick)).toBeLessThanOrEqual(1)
      expect(Math.abs(x.ends![1] - x.label)).toBeLessThanOrEqual(1)
    }
  })

  it.each([1, 2, 5, 20, 50, 80, 95, 98])('指着第 %i 根刻度时那一行正对它（离刻度条上下边不到 31px 的除外），靠近顶端 / 底端也一样', async (i) => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    const id = w.findAll('[data-testid="chat-nav-tick"]')[i]!.attributes('data-id')!
    const y = parseFloat((w.get(`[data-testid="chat-nav-tick"][data-id="${id}"]`).element as HTMLElement).style.top) + 5
    await w.find('.cnr-track').trigger('mouseenter', { clientY: y })
    await vi.advanceTimersByTimeAsync(120)
    // 已经展开后再在刻度条上移到同一根（走「已展开」的分支）。
    await w.find('.cnr-track').trigger('mousemove', { clientY: y })
    const g = geometry(w)
    const row = g.find((x) => x.id === id)
    expect(row, id).toBeDefined()
    expect(g.length).toBeGreaterThanOrEqual(7)
    if (y >= 31 && y <= 600 - 31) expect(Math.abs(row!.label - y), `${id} y=${y}`).toBeLessThanOrEqual(2)
  })

  it('稀疏时每条都正对刻度', async () => {
    const entries = conversation(1, 4)
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    await w.find('.cnr-track').trigger('mouseenter', { clientY: 300 })
    await vi.advanceTimersByTimeAsync(120)
    const g = geometry(w)
    expect(g).toHaveLength(4)
    for (const x of g) expect(Math.abs(x.label - x.tick)).toBeLessThanOrEqual(2)
  })

  it('浮层上滚轮挪动这一段、不滚对话流；上面 / 下面还有时出对应的小箭头', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    const sc = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    // 指针在最上面：这一段从第 1 条起，上面没有了。
    await w.find('.cnr-track').trigger('mouseenter', { clientY: 0 })
    await vi.advanceTimersByTimeAsync(120)
    const panel = () => w.get('[data-testid="chat-nav-panel"]')
    expect(panel().attributes('data-start')).toBe('0')
    expect(w.find('[data-testid="chat-nav-more-up"]').exists()).toBe(false)
    expect(w.find('[data-testid="chat-nav-more-down"]').exists()).toBe(true)
    const st = sc.scrollTop
    panel().element.dispatchEvent(new WheelEvent('wheel', { deltaY: 90, bubbles: true, cancelable: true }))
    await flushPromises()
    expect(panel().attributes('data-start')).toBe('3')
    expect(sc.scrollTop).toBe(st)
    expect(w.find('[data-testid="chat-nav-more-up"]').exists()).toBe(true)
    // 滚到底：下面没有了。
    panel().element.dispatchEvent(new WheelEvent('wheel', { deltaY: 100, deltaMode: 2, bubbles: true, cancelable: true }))
    await flushPromises()
    expect(panel().attributes('data-end')).toBe('100')
    expect(w.find('[data-testid="chat-nav-more-down"]').exists()).toBe(false)
  })

  it('键盘：聚焦刻度即展开，上下键在刻度间移动，这一段跟着走', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    const first = w.get('[data-testid="chat-nav-tick"][data-id="u1"]')
    ;(first.element as HTMLElement).focus()
    await flushPromises()
    expect(w.get('[data-testid="chat-nav-rail"]').attributes('data-open')).toBe('true')
    for (let i = 0; i < 9; i++) await first.trigger('keydown', { key: 'ArrowDown' })
    expect((document.activeElement as HTMLElement).dataset.id).toBe('u19')
    expect(w.get('[data-testid="chat-nav-label"][data-id="u19"]').classes()).toContain('hot')
  })
})

describe('F-V1 浮层几何', () => {
  // 右侧空白宽窄不一（宽屏 300、刚过 1280 的 210、最窄 48）：浮层都向左（朝正文）弹出——标签整条在轨道左边、宽度 ≥ 120，
  // 浮层右边缘离轨道左边缘不到 8px、不压轨道（返工 2：向右展开时会压到右侧的文件面板）。
  it.each([300, 210, 48])('右侧空白 %ipx：浮层在轨道左边、紧靠轨道，标签宽度 ≥ 120', async (gw) => {
    layout = installFakeLayout({ height: 600, gutterWidth: gw })
    const ticks = [1, 2, 3].map((i) => ({ seq: i, id: `u${i}`, text: `第 ${i} 句`, off: i * 100 }))
    const w = mount(ChatNavRail, { attachTo: document.body, props: { ticks, total: 400, active: new Set<string>() } })
    await flushPromises()
    ;(w.get('[data-testid="chat-nav-tick"]').element as HTMLElement).focus()
    await flushPromises()
    const label = w.get('[data-testid="chat-nav-label"]').element as HTMLElement
    const ll = parseFloat(label.style.left)
    const lw = parseFloat(label.style.width)
    expect(lw).toBeGreaterThanOrEqual(120)
    // 轨道在 .cnr 里的横向区间 [6, 26]：标签整条在它左边。
    expect(ll + lw).toBeLessThanOrEqual(6)
    const card = w.get('[data-testid="chat-nav-panel"]').element as HTMLElement
    const cardRight = parseFloat(card.style.left) + parseFloat(card.style.width)
    expect(cardRight).toBeLessThanOrEqual(6)
    expect(6 - cardRight).toBeLessThanOrEqual(8)
    // 引线从刻度左端（11）往左连到标签右端。
    const lead = (w.get('[data-testid="chat-nav-leader"]').element as HTMLElement).style
    const x0 = parseFloat(lead.left)
    const deg = parseFloat(/rotate\(([-\d.e]+)deg\)/.exec(lead.transform)![1]!)
    const x1 = x0 + parseFloat(lead.width) * Math.cos((deg * Math.PI) / 180)
    expect(x0).toBeLessThanOrEqual(11)
    expect(x0).toBeGreaterThan(6)
    expect(Math.abs(x1 - (ll + lw))).toBeLessThanOrEqual(2)
  })
})

describe('F-V2 点击', () => {
  it('目标在缓存里：滚到它的顶边 − 16（离得远时直接到位）', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    const sc = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    expect(sc.scrollTop).toBeGreaterThan(0) // 打开时贴底
    await w.get('[data-testid="chat-nav-tick"][data-id="u21"]').trigger('click')
    await flushPromises()
    const row = w.get('[data-row-key="u21"]').element as HTMLElement
    const top = row.getBoundingClientRect().top - sc.getBoundingClientRect().top
    expect(top).toBe(16)
    expect(w.emitted('jump')).toBeUndefined()
  })
  it('目标不在缓存里：交给宿主按 seq 取一窗（emit jump）', async () => {
    const entries = conversation(1001)
    const w = view({ entries, nav: navOf(entries, [{ seq: 7, id: 'u7', off: 0, head: '最早那句' }]) })
    await flushPromises()
    await w.get('[data-testid="chat-nav-tick"][data-id="u7"]').trigger('click')
    expect(w.emitted('jump')).toEqual([[7]])
  })
})

describe('F-V3 显隐', () => {
  it('没有用户本人的发言：不渲染刻度条', async () => {
    const entries = conversation()
    const w = view({ entries, nav: { entries: [], total: 5000, complete: true, at: 0 } })
    await flushPromises()
    expect(w.find('[data-testid="chat-nav-rail"]').exists()).toBe(false)
  })
  it('不到 780 宽（对话栏占满）：不渲染刻度条', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) }, 740)
    await flushPromises()
    expect(w.get('[data-testid="chat-view"]').attributes('data-layout')).toBe('full')
    expect(w.find('[data-testid="chat-nav-rail"]').exists()).toBe(false)
  })
})

describe('F-V4 右侧空白的滚轮', () => {
  it('在右侧空白滚轮：对话流跟着滚；按行的滚动换算成像素；缩放手势不转发', async () => {
    const entries = conversation()
    const w = view({ entries, nav: navOf(entries) })
    await flushPromises()
    const sc = w.get('[data-testid="chat-scroll"]').element as HTMLElement
    const gutter = w.get('[data-testid="chat-gutter"]').element
    const start = sc.scrollTop
    gutter.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true, cancelable: true }))
    expect(sc.scrollTop).toBe(start - 120)
    gutter.dispatchEvent(new WheelEvent('wheel', { deltaY: -3, deltaMode: 1, bubbles: true, cancelable: true }))
    expect(sc.scrollTop).toBe(start - 120 - 48)
    gutter.dispatchEvent(new WheelEvent('wheel', { deltaY: -100, ctrlKey: true, bubbles: true, cancelable: true }))
    expect(sc.scrollTop).toBe(start - 168)
  })
})
