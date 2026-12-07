// 游标分页 + 滚动到底自动拉下一页（长列表通用，流量面板是第一个用户）。
//
// 用法：
//   const pager = useCursorPager<Row>((after) => fetchRows({ after }))   // fetchRows 返回 CursorPage<Row>
//   onMounted(() => pager.reset())                                       // 首屏：拉第一页（再次调用 = 清空重来）
//   <div class="list" :ref="pager.setScroller" @scroll.passive="pager.onScroll">   // 列表自己的滚动容器
//     <Row v-for="r in pager.items.value" … />
//     <PagerFooter :loading="pager.loading.value" :failed="pager.failed.value" :done="pager.done.value"
//                  :count="pager.items.value.length" @retry="pager.retry" />
//   </div>
//
// 约定（服务端约定见 api/cursorPage.ts）：
//   - 一次只有一个请求在飞；done（服务端不再给 next）后不再请求。
//   - 失败不清掉已显示的行；failed 之后不会自动重试（免得断网时滚动一下就连环请求），点「重试」才再拉同一页。
//   - 内容不够一屏（没有滚动条）时，拉完一页会自动补拉，直到铺满或到底。
//   - reset() 之后，上一轮还在路上的响应会被丢掉，不会串进新列表。
//   - refresh() 是「数据可能变了」时的静默刷新：从头重拉，直到覆盖原来已显示的行数（或到底），以新数据为准；
//     期间已显示的行不动，拉失败就保持原样（不出错误态），在路上的 loadMore 作废。
import { nextTick, ref, shallowRef, type Ref } from 'vue'
import type { CursorPage } from '../api/cursorPage'

export interface CursorPager<T> {
  items: Ref<T[]>
  /** 正在拉页（首页或后续页）。 */
  loading: Ref<boolean>
  /** 最近一次拉页失败了；已显示的行还在。 */
  failed: Ref<boolean>
  /** 到底了：服务端没有下一页。 */
  done: Ref<boolean>
  /** 清空并拉第一页。 */
  reset: () => Promise<void>
  /** 保留已显示的行静默刷新：从头重拉到至少覆盖原来的行数，换成新数据；失败什么也不改。 */
  refresh: () => Promise<void>
  /** 拉下一页（滚动触发；正在拉 / 已到底 / 上次失败时什么也不做）。 */
  loadMore: () => Promise<void>
  /** 失败后重拉同一页。 */
  retry: () => Promise<void>
  /** 绑到滚动容器上，接近底部时自动 loadMore。 */
  setScroller: (el: unknown) => void
  onScroll: () => void
}

/** 离底部还有多少像素就开始拉下一页。 */
const NEAR_BOTTOM_PX = 120

export function useCursorPager<T>(fetchPage: (after: string | undefined) => Promise<CursorPage<T>>): CursorPager<T> {
  const items = shallowRef<T[]>([]) as Ref<T[]>
  const loading = ref(false)
  const failed = ref(false)
  const done = ref(false)
  let next: string | undefined
  let generation = 0
  let scroller: HTMLElement | null = null

  function nearBottom(): boolean {
    const el = scroller
    // 没有版面（尚未挂载 / 测试环境）时不判断，免得空容器把所有页一口气拉完。
    if (!el || el.clientHeight <= 0) return false
    return el.scrollHeight - el.scrollTop - el.clientHeight <= NEAR_BOTTOM_PX
  }

  async function fetchNext(): Promise<void> {
    if (loading.value || done.value) return
    const gen = generation
    loading.value = true
    failed.value = false
    try {
      const page = await fetchPage(next)
      if (gen !== generation) return
      items.value = items.value.concat(page.items)
      next = page.next || undefined
      done.value = !next
    } catch {
      if (gen !== generation) return
      failed.value = true
    } finally {
      if (gen === generation) loading.value = false
    }
    if (gen !== generation || failed.value || done.value) return
    await nextTick()
    if (gen === generation && nearBottom()) await fetchNext() // 不够一屏：接着补
  }

  async function reset(): Promise<void> {
    generation++
    items.value = []
    next = undefined
    loading.value = false
    failed.value = false
    done.value = false
    await fetchNext()
  }

  async function refresh(): Promise<void> {
    const gen = ++generation
    const want = items.value.length
    loading.value = true
    try {
      let got: T[] = []
      let cursor: string | undefined
      do {
        const page = await fetchPage(cursor)
        if (gen !== generation) return
        got = got.concat(page.items)
        cursor = page.next || undefined
      } while (cursor && got.length < want)
      items.value = got
      next = cursor
      done.value = !cursor
      failed.value = false
    } catch {
      // 静默：保持现状，下次滚动 / 再次刷新时自然重来。
    } finally {
      if (gen === generation) loading.value = false
    }
  }

  async function loadMore(): Promise<void> {
    if (failed.value) return
    await fetchNext()
  }

  async function retry(): Promise<void> {
    failed.value = false
    await fetchNext()
  }

  function setScroller(el: unknown): void {
    scroller = el instanceof HTMLElement ? el : null
  }

  function onScroll(): void {
    if (nearBottom()) void loadMore()
  }

  return { items, loading, failed, done, reset, refresh, loadMore, retry, setScroller, onScroll }
}
