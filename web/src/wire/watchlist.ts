// ── 观察与定时器清单：relay → web 的 session.watchlist，也是 Session.watchlist。字段与 contracts/watchlist-wire-v1.json 逐一对应（dsrContract.test.ts 比对）。──
export interface WatchlistStep { k: number; n: number; label: string }
export interface WatchlistWatch {
  id: string
  label: string
  state: string
  deadlineAt: number
  startedAt?: number
  step?: WatchlistStep
  progress?: string
  paused?: boolean
}
export interface WatchlistTimer { id: string; note: string; nextAt: number; maxWakes: number; fired: number }
export interface SessionWatchlist {
  sessionId: string
  rev: number
  watches: WatchlistWatch[]
  timers: WatchlistTimer[]
  pendingWakes: number
}
