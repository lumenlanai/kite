// 文件面板的目录缓存：跨面板实例共用（关掉再打开同一目录，先显示上次的内容），按最近使用保留 64 个目录。
import type { FileEntry } from '../wire/events'

const TREE_CACHE_MAX = 64

export const treeCache = new Map<string, { entries: FileEntry[]; version?: string }>()

export function cachePut(key: string, value: { entries: FileEntry[]; version?: string }) {
  treeCache.delete(key)
  treeCache.set(key, value)
  while (treeCache.size > TREE_CACHE_MAX) treeCache.delete(treeCache.keys().next().value as string)
}
