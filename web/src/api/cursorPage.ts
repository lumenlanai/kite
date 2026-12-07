// 长列表的游标分页约定（网页一侧）。服务端对应 apps/kite-relay/cursor_page.go，改一处要改两处。
//
// 请求：GET <list>?limit=<n>&after=<cursor>
//   - after 缺省 = 第一页；其余必须是上一页响应里的 next，原样带回，不解析它。
// 响应：{ items: [...], next?: string }
//   - next 缺省 = 到底了；有值 = 还有下一页。
//
// 配套：composables/useCursorPager.ts（滚动按需加载）与 components/PagerFooter.vue（加载中 / 失败重试 / 到底）。

export interface CursorPage<T> {
  items: T[]
  next?: string
}

/** 拼分页查询串（不含 ?）。extra 里是列表自己的筛选参数，空值会被丢掉。 */
export function cursorQuery(
  opts: { limit?: number; after?: string },
  extra: Record<string, string | undefined> = {},
): string {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(extra)) if (v) q.set(k, v)
  if (opts.limit) q.set('limit', String(opts.limit))
  if (opts.after) q.set('after', opts.after)
  return q.toString()
}
