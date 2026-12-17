// 文件面板目录监听与旧对话转写进度：与 Go wire/file_tree.go、wire/history.go 逐字段对齐（改一处改两处）。
import type { FileEntry } from './events'

/** 被监听目录的增量。不带 watchId：同一目录的所有订阅共用一份，按机器 + 根 + 相对路径逐字匹配，再用 baseVersion 把关。 */
export interface FileTreeDelta {
  machineId: string
  root: string
  relPath: string
  baseVersion: string
  version: string
  added: FileEntry[]
  changed: FileEntry[]
  removed: string[]
  dropped: boolean
}

/** 退订：网页单方面通知，不回包。 */
export interface FileTreeUnwatch {
  machineId: string
  root: string
  relPath: string
  watchId: string
}

/** kite_list_history 的旧对话转写进度。 */
export interface LegacyRecordProgress {
  remaining: number
  failed: number
}
