// 成员此刻在等什么（观察与定时器）：只由 relay 的 session.watchlist 帧和会话快照里的 watchlist 决定，网页只读。
// 帧与快照各带一个单调递增的 rev，谁的 rev 大取谁；迟到的旧帧直接丢弃。
import { defineStore, getActivePinia } from 'pinia'
import { reactive } from 'vue'
import type { SessionWatchlist } from '../wire/watchlist'
import type { Session } from '../wire/view'

export const useSessionWatchlistStore = defineStore('sessionWatchlist', () => {
  const lists = reactive<Record<string, SessionWatchlist>>({})

  /** 清空后 relay 也会推一帧空清单，照常收下：界面据此收起胶囊。 */
  function apply(w: SessionWatchlist): void {
    if (!w?.sessionId || typeof w.rev !== 'number') return
    const cur = lists[w.sessionId]
    if (cur && cur.rev >= w.rev) return
    lists[w.sessionId] = w
  }

  return { lists, apply }
})

/** 读一个对话此刻的等待清单：帧记录和快照字段里取 rev 较大的一份（相等取帧记录）；两边都没有就是 undefined。 */
export function watchlistOf(s: Pick<Session, 'id' | 'watchlist'>): SessionWatchlist | undefined {
  const rec = getActivePinia() ? useSessionWatchlistStore().lists[s.id] : undefined
  const snap = s.watchlist
  if (rec && (!snap || rec.rev >= snap.rev)) return rec
  return snap
}
