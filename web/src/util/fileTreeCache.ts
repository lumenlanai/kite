// 文件面板的目录缓存与订阅编号：跨面板实例共用。缓存让关掉再打开同一目录先显示上次的内容（按最近使用保留 64 个目录）；
// 订阅编号在整页内递增，几个面板同时开着也不会撞号。
import type { FileEntry } from '../wire/events'

const TREE_CACHE_MAX = 64

export const treeCache = new Map<string, { entries: FileEntry[]; version?: string }>()

export function cachePut(key: string, value: { entries: FileEntry[]; version?: string }) {
  treeCache.delete(key)
  treeCache.set(key, value)
  while (treeCache.size > TREE_CACHE_MAX) treeCache.delete(treeCache.keys().next().value as string)
}

let watchSeq = 0
export function nextTreeWatchSeq(): number {
  return ++watchSeq
}
