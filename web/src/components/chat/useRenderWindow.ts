// 渲染窗：只把视口上下各 1.5 屏内的行（加上钉住的行）挂到 DOM 上，其余连续的行合成一个占位块。
//   · 高度账本：挂着的行用一个共享 ResizeObserver 记实测高度；没测过的行按导航长度估（px/单位取已测行的中位数）。
//   · 锚定（I3.4 的唯一实现处）：随时记着视口里第一条可见行与它离视口顶的距离；补页、卸载、行高变化、渲染窗移动之后
//     把 scrollTop 修正回去，那一行在屏幕上不动。停在底部（following）时改为贴底。
//   · 几何只经 getBoundingClientRect / offsetHeight 读，单测里桩出来即可。
//   · 读几何的次数有上限（XKW6 性能优化 1）：行高优先用 ResizeObserver 回调里已给出的尺寸；找视口里第一条可见行
//     在挂着的行里二分（行的纵向位置单调），不逐行读；视口顶边一轮只读一次。写（挂载、改 scrollTop）都在读之前做完，
//     一次窗口变化只在 DOM 更新后读一轮。
//   · 视口外分批挂（XKW6 性能优化 2）：视口里的行当帧挂完；视口外预渲染的部分每帧最多新挂 MOUNT_BATCH 行，
//     没挂完的下一帧接着挂，一帧里要排版、绘制的新行不至于多到卡一下。
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, watch, type Ref } from 'vue'

export const MAX_MOUNTED_ROWS = 160
export const OVERSCAN_SCREENS = 1.5
/** 尾部恒挂多少行（贴底与流式增长）。 */
export const TAIL_ROWS = 30
/** 贴底时滑出尾部的行最多再留这么多行，攒满才一并卸。 */
const TAIL_SLACK = 20
/** 行间距：与 .chv-rows 的 gap 一致。 */
export const ROW_GAP = 6
const MIN_ROW_PX = 28
const PX_PER_UNIT = 0.45
const MEDIAN_AFTER = 20
/** 视口外每帧最多新挂几行（视口里的、钉住的、尾部的不受限）。按生产构建 4× 降速实测选定，见报告。 */
export const MOUNT_BATCH = 3

export type RenderBlock<R> = { type: 'row'; key: string; row: R } | { type: 'gap'; key: string; px: number; from: string; to: string }

export interface RenderWindowOptions<R extends { key: string }> {
  rows: () => readonly R[]
  /** 一行的导航长度（估高用）。 */
  weight: (r: R) => number
  scroller: Ref<HTMLElement | null>
  /** 行的容器（.chv-rows）：行的纵向位置从它的顶边算起。 */
  list: Ref<HTMLElement | null>
  /** 钉住、不卸的行。 */
  pinned: (r: R) => boolean
  /** 末尾 TAIL_ROWS 行恒挂（缓存在尾部且停在底部）。 */
  stickTail: () => boolean
  /** 停在底部：内容变化时贴底，不做锚定。 */
  following: () => boolean
  toBottom: () => void
  /** 渲染窗自己改了 scrollTop（锚定补偿、定位到某行）之后告诉宿主落在了哪，宿主据此把随后那个滚动事件认成程序滚动、不当成用户滚的。 */
  wrote?: (top: number) => void
  /** 每次重算后：视口与保护段里的行（下标），给上报视口、刻度高亮与预取用。 */
  onView?: (v: RenderView) => void
}

export interface RenderView {
  /** 视口里的行下标 [first, last]（没有行时为 -1）。 */
  first: number
  last: number
  /** 视口上下各 4 屏内的行下标。 */
  guardFirst: number
  guardLast: number
  /** 视口上沿离第一行顶边、视口下沿离最后一行底边的距离（像素，可为负）。 */
  aboveTop: number
  belowBottom: number
  height: number
}

export function useRenderWindow<R extends { key: string }>(o: RenderWindowOptions<R>) {
  // 高度账本：行键 → 实测像素高。
  const ledger = new Map<string, number>()
  const els = new Map<string, HTMLElement>()
  const byEl = new WeakMap<Element, string>()
  const mounted = shallowRef<Set<string>>(new Set())
  const gapsVersion = ref(0)
  let pxPerUnit = PX_PER_UNIT
  let anchor: { key: string; off: number } | null = null
  let raf = 0
  let disposed = false

  const ro: ResizeObserver | null =
    typeof ResizeObserver !== 'undefined'
      ? new ResizeObserver((list) => {
          let changed = false
          for (const en of list) {
            const key = byEl.get(en.target)
            if (!key) continue
            // 回调里已给出边框盒的高度，就不再读 offsetHeight（那一读会要求布局是新的）。
            const box = en.borderBoxSize?.[0]
            const h = box ? Math.round(box.blockSize) : (en.target as HTMLElement).offsetHeight
            if (ledger.get(key) !== h) {
              ledger.set(key, h)
              changed = true
            }
          }
          if (changed) {
            restore()
            schedule()
          }
        })
      : null

  function est(r: R): number {
    return Math.max(MIN_ROW_PX, Math.round(o.weight(r) * pxPerUnit))
  }
  function heightOf(r: R): number {
    return ledger.get(r.key) ?? est(r)
  }

  /** 已测行 px/单位 的中位数（≥ 20 行后启用）。 */
  function retune(rows: readonly R[]) {
    const ratios: number[] = []
    for (const r of rows) {
      const h = ledger.get(r.key)
      const w = o.weight(r)
      if (h && w > 0) ratios.push(h / w)
    }
    if (ratios.length < MEDIAN_AFTER) return
    ratios.sort((a, b) => a - b)
    const mid = ratios[Math.floor(ratios.length / 2)]!
    if (Math.abs(mid - pxPerUnit) / pxPerUnit > 0.05) {
      pxPerUnit = mid
      gapsVersion.value++
    }
  }

  /** 行的容器在滚动内容里的顶边（像素）。 */
  function base(): number {
    const sc = o.scroller.value
    const li = o.list.value
    if (!sc || !li) return 0
    return li.getBoundingClientRect().top - sc.getBoundingClientRect().top + sc.scrollTop
  }

  /** 每一行在滚动内容里的顶边（按账本 + 估高累加）。 */
  function tops(rows: readonly R[]): number[] {
    const out = new Array<number>(rows.length)
    let y = base()
    for (let i = 0; i < rows.length; i++) {
      out[i] = y
      y += heightOf(rows[i]!) + ROW_GAP
    }
    return out
  }

  function compute() {
    raf = 0
    if (disposed) return
    const rows = o.rows()
    const sc = o.scroller.value
    const keep = new Set<string>()
    const H = sc?.clientHeight ?? 0
    retune(rows)
    if (!sc || H <= 0) {
      // 还没有布局（隐藏 / 单测里没有排版）：先挂钉住的行，再从末尾往前补到 MAX_MOUNTED_ROWS 行。
      for (const r of rows) if (o.pinned(r)) keep.add(r.key)
      for (let i = rows.length - 1; i >= 0 && keep.size < MAX_MOUNTED_ROWS; i--) keep.add(rows[i]!.key)
      commit(keep, rows)
      o.onView?.({ first: rows.length ? Math.max(0, rows.length - 1) : -1, last: rows.length - 1, guardFirst: 0, guardLast: rows.length - 1, aboveTop: Infinity, belowBottom: 0, height: 0 })
      return
    }
    const st = sc.scrollTop
    const t = tops(rows)
    const lo = st - OVERSCAN_SCREENS * H
    const hi = st + H + OVERSCAN_SCREENS * H
    const view: RenderView = { first: -1, last: -1, guardFirst: -1, guardLast: -1, aboveTop: 0, belowBottom: 0, height: H }
    const inWin: number[] = []
    for (let i = 0; i < rows.length; i++) {
      const top = t[i]!
      const bottom = top + heightOf(rows[i]!)
      if (bottom >= lo && top <= hi) inWin.push(i)
      if (bottom > st && top < st + H) {
        if (view.first < 0) view.first = i
        view.last = i
      }
      if (bottom > st - 4 * H && top < st + 5 * H) {
        if (view.guardFirst < 0) view.guardFirst = i
        view.guardLast = i
      }
    }
    if (rows.length) {
      view.aboveTop = st - t[0]!
      const n = rows.length - 1
      view.belowBottom = t[n]! + heightOf(rows[n]!) - (st + H)
    }
    // 必须挂的：尾部（贴底时）、钉住的、含焦点的、锚定行（卸了它就没法把视线放回原处）、视口里的行（当帧挂完）。
    if (o.stickTail()) for (const r of rows.slice(-TAIL_ROWS)) keep.add(r.key)
    for (const r of rows) if (o.pinned(r) || containsFocus(r.key)) keep.add(r.key)
    if (anchor && els.has(anchor.key)) keep.add(anchor.key)
    for (let i = view.first; i >= 0 && i <= view.last; i++) keep.add(rows[i]!.key)
    // 其余在窗内的按离视口中心由近到远补到上限（总数含上面那些）；其中原来没挂着的，每帧最多新挂 MOUNT_BATCH 行。
    const c = view.first >= 0 ? (view.first + view.last) / 2 : (inWin[Math.floor(inWin.length / 2)] ?? 0)
    const rest = inWin.filter((i) => !keep.has(rows[i]!.key)).sort((a, b) => Math.abs(a - c) - Math.abs(b - c))
    const room = Math.max(0, MAX_MOUNTED_ROWS - keep.size)
    const prev = mounted.value
    let fresh = 0
    let deferred = false
    for (const i of rest.slice(0, room)) {
      const k = rows[i]!.key
      if (!prev.has(k)) {
        if (fresh >= MOUNT_BATCH) {
          deferred = true
          continue
        }
        fresh++
      }
      keep.add(k)
    }
    commit(keep, rows)
    o.onView?.(view)
    // 视口外还有没挂上的：下一帧接着挂。
    if (deferred) schedule()
  }

  function containsFocus(key: string): boolean {
    const el = els.get(key)
    const a = typeof document !== 'undefined' ? document.activeElement : null
    return !!el && !!a && a !== document.body && el.contains(a)
  }

  function commit(keep: Set<string>, rows: readonly R[]) {
    const cur = mounted.value
    // 贴底时尾部每来一行就有一行滑出尾部：刚滑出的行先留着、攒满 TAIL_SLACK 行再一并卸，
    // 这样每条新消息 ChatView 只渲染一次（逐条卸会让每条新消息多渲染一遍）。有行滑到更远处或已不存在时照常卸。
    if (o.stickTail()) {
      const edge = rows.length - TAIL_ROWS - TAIL_SLACK
      const at = new Map(rows.map((r, i) => [r.key, i]))
      const hold: string[] = []
      let far = false
      for (const k of cur) if (!keep.has(k)) (at.get(k) ?? -1) >= edge ? hold.push(k) : (far = true)
      if (!far) for (const k of hold) keep.add(k)
    }
    if (cur.size === keep.size && [...keep].every((k) => cur.has(k))) return
    mounted.value = keep
  }

  /** 滚动 / 尺寸变化后重算渲染窗（rAF 节流）。 */
  function schedule() {
    if (raf || disposed) return
    raf = typeof requestAnimationFrame !== 'undefined' ? requestAnimationFrame(compute) : (setTimeout(compute, 16) as unknown as number)
  }
  /** 立刻重算（不等下一帧）。 */
  function refresh() {
    if (raf && typeof cancelAnimationFrame !== 'undefined') cancelAnimationFrame(raf)
    compute()
  }

  // 停在底部时，末尾 TAIL_ROWS 行在这里直接按「已挂载」算：新行第一遍渲染就是真行，不先画成占位块（I5）；
  // 随后 compute 提交的 mounted 也包含它们，结果与这里逐块相同，沿用上一次的数组，ChatView 不再渲染第二遍。
  let lastBlocks: RenderBlock<R>[] = []
  const sameBlocks = (a: RenderBlock<R>[], b: RenderBlock<R>[]) =>
    a.length === b.length &&
    a.every((x, i) => {
      const y = b[i]!
      if (x.type === 'row') return y.type === 'row' && x.key === y.key && x.row === y.row
      return y.type === 'gap' && x.key === y.key && x.px === y.px && x.from === y.from && x.to === y.to
    })
  const blocks = computed<RenderBlock<R>[]>(() => {
    void gapsVersion.value
    const rows = o.rows()
    const keep = mounted.value
    const tailFrom = o.stickTail() ? rows.length - TAIL_ROWS : Infinity
    const out: RenderBlock<R>[] = []
    let gap: { px: number; from: string; to: string; n: number } | null = null
    const flush = () => {
      if (!gap) return
      // 占位块代表 n 行：n 个行高 + 中间 n−1 个行间距（与这些行挂着时排出来的总高一致）。
      out.push({ type: 'gap', key: `gap:${gap.from}`, px: gap.px + (gap.n - 1) * ROW_GAP, from: gap.from, to: gap.to })
      gap = null
    }
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i]!
      if (i >= tailFrom || keep.has(r.key)) {
        flush()
        out.push({ type: 'row', key: r.key, row: r })
        continue
      }
      if (gap) {
        gap.px += heightOf(r)
        gap.to = r.key
        gap.n++
      } else gap = { px: heightOf(r), from: r.key, to: r.key, n: 1 }
    }
    flush()
    if (sameBlocks(lastBlocks, out)) return lastBlocks
    lastBlocks = out
    return out
  })

  /** 行挂上 / 卸下时登记（模板里的函数 ref）。 */
  function track(key: string, el: Element | null) {
    const prev = els.get(key)
    if (prev === el) return
    if (prev) {
      ro?.unobserve(prev)
      els.delete(key)
    }
    if (!el) return
    const h = el as HTMLElement
    els.set(key, h)
    byEl.set(h, key)
    ro?.observe(h)
  }

  /** 手动量一遍挂着的行（没有 ResizeObserver 的环境用）。 */
  function measure() {
    let changed = false
    for (const [key, el] of els) {
      const h = el.offsetHeight
      if (h > 0 && ledger.get(key) !== h) {
        ledger.set(key, h)
        changed = true
      }
    }
    if (changed) {
      restore()
      schedule()
    }
  }

  function scrollerTop(): number {
    return o.scroller.value?.getBoundingClientRect().top ?? 0
  }

  /**
   * 记下视口里第一条可见行与它离视口顶的距离。挂着的行自上而下排，按底边在挂着的行里二分，读几何的次数是 log 级。
   * 挂着的行没有一条落在视口里（一下跳到了还没挂的地方）就不记锚点：拿视口外的行当锚，重算估高之后会把视口推离用户滚到的位置。
   */
  function capture() {
    const sc = o.scroller.value
    if (!sc) return
    const box = sc.getBoundingClientRect()
    const top = box.top
    const live: HTMLElement[] = []
    const keys: string[] = []
    for (const r of o.rows()) {
      const el = els.get(r.key)
      if (el) {
        live.push(el)
        keys.push(r.key)
      }
    }
    let lo = 0
    let hi = live.length
    let hit: DOMRect | null = null
    while (lo < hi) {
      const mid = (lo + hi) >> 1
      const b = live[mid]!.getBoundingClientRect()
      if (b.bottom > top + 1) {
        hi = mid
        hit = b
      } else lo = mid + 1
    }
    // hit 一直是下标 hi 那一行的几何；循环结束 lo = hi。一行都不可见时 hit 为空。
    anchor = hit && hit.top < box.bottom - 1 ? { key: keys[lo]!, off: hit.top - top } : null
  }

  /** 把锚定行放回原来的位置；停在底部时贴底。 */
  function restore() {
    const sc = o.scroller.value
    if (!sc) return
    if (o.following()) {
      o.toBottom()
      return
    }
    if (!anchor) return
    const el = els.get(anchor.key)
    if (!el) return
    const d = el.getBoundingClientRect().top - scrollerTop() - anchor.off
    if (Math.abs(d) >= 0.5) {
      sc.scrollTop += d
      o.wrote?.(sc.scrollTop)
    }
  }

  /** 把某一行放到视口顶边 + offset（行必须已挂上）；返回是否找到。 */
  function scrollToKey(key: string, offset: number, smooth: boolean): boolean {
    const sc = o.scroller.value
    const el = els.get(key)
    if (!sc || !el) return false
    const target = sc.scrollTop + (el.getBoundingClientRect().top - scrollerTop()) - offset
    if (smooth && typeof sc.scrollTo === 'function') sc.scrollTo({ top: target, behavior: 'smooth' })
    else {
      sc.scrollTop = target
      o.wrote?.(sc.scrollTop)
    }
    anchor = { key, off: offset }
    return true
  }

  /** 行键整体换了（跳到不相交的一窗）：账本清空。 */
  function reset() {
    ledger.clear()
    anchor = null
    gapsVersion.value++
  }

  /** 某一行在滚动内容里的顶边（按账本估）；不在 rows 里返回 null。 */
  function rowTop(key: string): number | null {
    const rows = o.rows()
    const i = rows.findIndex((r) => r.key === key)
    if (i < 0) return null
    return tops(rows)[i]!
  }

  // 行变了（补页、卸载、新内容）/ 渲染窗变了：DOM 更新之后先锚定，再当场重算（新行这一帧就挂上，不先画成占位）。
  watch(
    () => o.rows(),
    () => {
      restore()
      if (raf && typeof cancelAnimationFrame !== 'undefined') cancelAnimationFrame(raf)
      compute()
    },
    { flush: 'post' },
  )
  // 渲染窗换了一批挂载的行 / 占位高度变了：等这一轮渲染真正落到 DOM 之后（nextTick）按锚点放回，再重新记锚。
  // 不能在 post 观察者里当场做：重算本身可能在 post 阶段改了占位高度，那次渲染排在观察者之后。
  let settling = false
  function afterRender() {
    if (settling || disposed) return
    settling = true
    void nextTick(() => {
      settling = false
      if (disposed) return
      restore()
      capture()
    })
  }
  watch(blocks, afterRender, { flush: 'post' })

  // 首帧：还没有布局时按「钉住的行 + 末尾若干行，合计不超过 MAX_MOUNTED_ROWS」先画出来。
  compute()

  onBeforeUnmount(() => {
    disposed = true
    ro?.disconnect()
    if (raf && typeof cancelAnimationFrame !== 'undefined') cancelAnimationFrame(raf)
  })

  return { blocks, mounted, track, schedule, refresh, measure, capture, restore, scrollToKey, reset, rowTop, heightOf: (r: R) => heightOf(r) }
}
