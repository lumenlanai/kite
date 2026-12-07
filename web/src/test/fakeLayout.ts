// 单测用的极简排版：测试环境没有布局，对话页的渲染窗、锚定、刻度条又只经几何读数工作，这里把那几样桩出来。
//   · 滚动元素（[data-testid=chat-scroll]）：clientHeight = height，scrollTop 可读写（夹在 [0, scrollHeight − height]），scrollBy 生效；
//   · 行的容器（.chv-rows 或带 data-fake-list 的元素）里的子元素自上而下排：行高取 rowHeight(el)，占位块取 style.height，行间距 6；
//   · getBoundingClientRect / offsetHeight 按上面算；对话页根元素与刻度条的宽高按参数给。
import { vi } from 'vitest'

export interface FakeLayoutOptions {
  /** 滚动元素的可视高度。 */
  height: number
  /** 对话页根元素（.chv）宽度：≥ 780 是居中版式。 */
  width?: number
  /** 刻度条所在右侧空白的宽度。 */
  gutterWidth?: number
  /** 行高（.chv-row 或 data-fake-row）。 */
  rowHeight?: (el: HTMLElement) => number
}

const GAP = 6

export function installFakeLayout(o: FakeLayoutOptions) {
  const tops = new WeakMap<Element, number>()
  const isScroller = (el: Element) => el instanceof HTMLElement && (el.dataset.testid === 'chat-scroll' || el.hasAttribute('data-fake-scroller'))
  const isList = (el: Element) => el instanceof HTMLElement && (el.classList.contains('chv-rows') || el.hasAttribute('data-fake-list'))
  const isRow = (el: Element) => el instanceof HTMLElement && (el.classList.contains('chv-row') || el.hasAttribute('data-fake-row'))
  const isGap = (el: Element) => el instanceof HTMLElement && el.classList.contains('chv-gap')
  const rowH = (el: HTMLElement) => (o.rowHeight ? o.rowHeight(el) : Number(el.dataset.h ?? 28))
  const heightOf = (el: Element): number => {
    if (!(el instanceof HTMLElement)) return 0
    if (isRow(el)) return rowH(el)
    if (isGap(el) || el.style.height) return parseFloat(el.style.height) || 0
    return 0
  }
  const listOf = (sc: Element) => sc.querySelector('.chv-rows, [data-fake-list]')
  const listHeight = (list: Element | null) => {
    if (!list) return 0
    const kids = [...list.children]
    return kids.reduce((n, k) => n + heightOf(k), 0) + Math.max(0, kids.length - 1) * GAP
  }
  const scrollerOf = (el: Element): Element | null => {
    let p: Element | null = el
    while (p && !isScroller(p)) p = p.parentElement
    return p
  }
  const scrollHeight = (sc: Element) => listHeight(listOf(sc))
  const clamp = (sc: Element, v: number) => Math.max(0, Math.min(v, Math.max(0, scrollHeight(sc) - o.height)))

  const desc = {
    scrollTop: Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop'),
    scrollHeight: Object.getOwnPropertyDescriptor(Element.prototype, 'scrollHeight'),
    clientHeight: Object.getOwnPropertyDescriptor(Element.prototype, 'clientHeight'),
    clientWidth: Object.getOwnPropertyDescriptor(Element.prototype, 'clientWidth'),
    offsetHeight: Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'offsetHeight'),
    scrollBy: Object.getOwnPropertyDescriptor(Element.prototype, 'scrollBy'),
    scrollTo: Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTo'),
  }
  Object.defineProperty(Element.prototype, 'scrollTop', {
    configurable: true,
    get(this: Element) {
      return isScroller(this) ? clamp(this, tops.get(this) ?? 0) : 0
    },
    set(this: Element, v: number) {
      if (isScroller(this)) tops.set(this, clamp(this, v))
    },
  })
  Object.defineProperty(Element.prototype, 'scrollHeight', {
    configurable: true,
    get(this: Element) {
      return isScroller(this) ? Math.max(o.height, scrollHeight(this)) : 0
    },
  })
  Object.defineProperty(Element.prototype, 'clientHeight', {
    configurable: true,
    get(this: Element) {
      if (isScroller(this)) return o.height
      if (this instanceof HTMLElement && this.classList.contains('cnr')) return o.height
      return 0
    },
  })
  Object.defineProperty(Element.prototype, 'clientWidth', {
    configurable: true,
    get(this: Element) {
      if (this instanceof HTMLElement && this.classList.contains('chv')) return o.width ?? 1280
      if (this instanceof HTMLElement && this.classList.contains('cnr')) return o.gutterWidth ?? 200
      return 0
    },
  })
  Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
    configurable: true,
    get(this: HTMLElement) {
      return heightOf(this)
    },
  })
  Object.defineProperty(Element.prototype, 'scrollBy', {
    configurable: true,
    value(this: Element, opt: ScrollToOptions | number, y?: number) {
      const dy = typeof opt === 'number' ? (y ?? 0) : (opt.top ?? 0)
      this.scrollTop += dy
    },
  })
  Object.defineProperty(Element.prototype, 'scrollTo', {
    configurable: true,
    value(this: Element, opt: ScrollToOptions | number, y?: number) {
      this.scrollTop = typeof opt === 'number' ? (y ?? 0) : (opt.top ?? 0)
    },
  })
  const rect = (top: number, h: number) => ({ top, bottom: top + h, height: h, left: 0, right: 0, width: 0, x: 0, y: top, toJSON() {} }) as DOMRect
  const spy = vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    if (isScroller(this)) return rect(0, o.height)
    const sc = scrollerOf(this)
    const st = sc ? sc.scrollTop : 0
    if (isList(this)) return rect(-st, listHeight(this))
    const list = this.parentElement
    if (list && isList(list)) {
      let y = 0
      for (const k of list.children) {
        if (k === this) break
        y += heightOf(k) + GAP
      }
      return rect(y - st, heightOf(this))
    }
    return rect(0, 0)
  })

  class NoopRO {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  const RO = (globalThis as { ResizeObserver?: unknown }).ResizeObserver
  ;(globalThis as { ResizeObserver?: unknown }).ResizeObserver = NoopRO

  return {
    restore() {
      spy.mockRestore()
      for (const [k, d] of Object.entries(desc)) {
        const proto = k === 'offsetHeight' ? HTMLElement.prototype : Element.prototype
        if (d) Object.defineProperty(proto, k, d)
        else delete (proto as unknown as Record<string, unknown>)[k]
      }
      ;(globalThis as { ResizeObserver?: unknown }).ResizeObserver = RO
    },
  }
}
