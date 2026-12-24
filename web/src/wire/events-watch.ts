export interface BackgroundTask {
  type?: string
  status?: string
  description?: string
}

export type { SessionWatchlist, WatchlistStep, WatchlistTimer, WatchlistWatch } from './watchlist' // 观察与定时器清单
