// 对话的浏览器本地缓存（IndexedDB）：再次打开同一段对话时先显示上次看到的，再只向服务端要「此后变过的」。
// 读写全部包在 try/catch 里——隐私窗口、清过站点数据、存储被禁时 IndexedDB 不可用，这时整个缓存层停用，
// 行为与没有缓存时完全相同，所以这里的函数永远不抛错。
import type { ConvItem, ConvLive, ConvRecordMeta, ConvSupport } from '../wire/events'

/** 缓存值的格式版本；对不上的一律当作损坏，删掉后整份重取。 */
// 1 版缓存的 rev 可能已越过漏补的条目，整份丢掉重取一次。
const CACHE_VERSION = 2
const MAX_ENTRY_BYTES = 8 * 1024 * 1024
const MAX_TOTAL_BYTES = 64 * 1024 * 1024
/** 超过总量后淘汰到这个大小。 */
const EVICT_TO_BYTES = 48 * 1024 * 1024
/** 单条超限时只留最新的这么多条（与服务端一窗的条数上限一致）。 */
const KEEP_ITEMS = 300
const WRITE_THROTTLE_MS = 2000

export type CacheSource = 'live' | 'record'

export interface CachedConv {
  v: number
  epoch: string
  rev: number
  lastSeq: number
  olderSeq: number
  support: ConvSupport | null
  items: ConvItem[]
  /** 记录视图的元信息（完整性、来源、结局），直播视图没有。 */
  record?: ConvRecordMeta | null
  bytes: number
  usedAt: number
}

interface CacheMeta {
  key: string
  bytes: number
  usedAt: number
}

export interface ConvCacheBackend {
  get(key: string): Promise<unknown>
  put(key: string, value: CachedConv): Promise<void>
  remove(key: string): Promise<void>
  list(): Promise<CacheMeta[]>
}

const DB_NAME = 'kite-conv-cache'
const STORE = 'entries'

function openDb(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined') {
      reject(new Error('no indexedDB'))
      return
    }
    const req = indexedDB.open(DB_NAME, 1)
    req.onupgradeneeded = () => {
      req.result.createObjectStore(STORE)
    }
    req.onsuccess = () => resolve(req.result)
    req.onerror = () => reject(req.error ?? new Error('indexedDB open failed'))
  })
}

function run<T>(mode: IDBTransactionMode, fn: (store: IDBObjectStore) => IDBRequest<T>): Promise<T> {
  return openDb().then(
    (db) =>
      new Promise<T>((resolve, reject) => {
        const tx = db.transaction(STORE, mode)
        const req = fn(tx.objectStore(STORE))
        req.onsuccess = () => resolve(req.result)
        req.onerror = () => reject(req.error ?? new Error('indexedDB request failed'))
        tx.oncomplete = () => db.close()
        tx.onabort = () => db.close()
      }),
  )
}

const idbBackend: ConvCacheBackend = {
  get: (key) => run<unknown>('readonly', (s) => s.get(key)),
  async put(key, value) {
    await run('readwrite', (s) => s.put(value, key))
  },
  async remove(key) {
    await run('readwrite', (s) => s.delete(key))
  },
  async list() {
    const db = await openDb()
    return new Promise<CacheMeta[]>((resolve, reject) => {
      const out: CacheMeta[] = []
      const tx = db.transaction(STORE, 'readonly')
      const req = tx.objectStore(STORE).openCursor()
      req.onsuccess = () => {
        const cur = req.result
        if (!cur) return
        const v = cur.value as Partial<CachedConv> | null
        out.push({ key: String(cur.key), bytes: typeof v?.bytes === 'number' ? v.bytes : 0, usedAt: typeof v?.usedAt === 'number' ? v.usedAt : 0 })
        cur.continue()
      }
      req.onerror = () => reject(req.error ?? new Error('indexedDB cursor failed'))
      tx.oncomplete = () => {
        db.close()
        resolve(out)
      }
      tx.onabort = () => {
        db.close()
        reject(tx.error ?? new Error('indexedDB aborted'))
      }
    })
  },
}

let backend: ConvCacheBackend = idbBackend
let disabled = false
let account = ''

/** 测试里换成内存后端；传 null 还原。 */
export function setConvCacheBackendForTest(next: ConvCacheBackend | null): void {
  backend = next ?? idbBackend
  disabled = false
  account = ''
  for (const p of pending.values()) clearTimeout(p.timer)
  pending.clear()
  blocked.clear()
}

const keyOf = (sessionId: string, source: CacheSource) => `${account}:${sessionId}:${source}`

/** 当前登录的账号：换账号或退出登录时，上一个账号的缓存整体清掉（缓存不跨账号、不留在公用电脑上）。 */
export function setConvCacheAccount(next: string): void {
  const prev = account
  account = next
  if (prev && prev !== next) void purgeAccount(prev)
}

async function purgeAccount(id: string): Promise<void> {
  try {
    const prefix = `${id}:`
    for (const m of await backend.list()) if (m.key.startsWith(prefix)) await backend.remove(m.key)
  } catch {
    disabled = true
  }
}

function valid(v: unknown): v is CachedConv {
  if (!v || typeof v !== 'object') return false
  const c = v as Partial<CachedConv>
  return (
    c.v === CACHE_VERSION &&
    typeof c.epoch === 'string' &&
    typeof c.rev === 'number' &&
    typeof c.lastSeq === 'number' &&
    typeof c.olderSeq === 'number' &&
    Array.isArray(c.items)
  )
}

/** 读上次存下的对话；没有、读不出来或内容损坏都回 null（损坏的同时删掉，下次整份重取）。 */
export async function readConvCache(sessionId: string, source: CacheSource): Promise<CachedConv | null> {
  if (disabled || !account) return null
  const key = keyOf(sessionId, source)
  try {
    const v = await backend.get(key)
    if (v === undefined || v === null) return null
    if (!valid(v)) {
      await backend.remove(key).catch(() => {})
      return null
    }
    return v
  } catch {
    disabled = true
    return null
  }
}

export interface CacheSnapshot {
  epoch: string
  rev: number
  lastSeq: number
  olderSeq: number
  support: ConvSupport | null
  items: ConvItem[]
  record?: ConvRecordMeta | null
  /** 进行中层不缓存（它随直播变化，打开时由快照重新带来）。 */
  live?: ConvLive | null
}

const pending = new Map<string, { timer: ReturnType<typeof setTimeout>; read: () => CacheSnapshot | null }>()
// 已结束的对话：之后的写入一律忽略，直到它重新开始。
const blocked = new Set<string>()

function pack(s: CacheSnapshot): CachedConv {
  let items = s.items
  let olderSeq = s.olderSeq
  let bytes = JSON.stringify(items).length
  if (bytes > MAX_ENTRY_BYTES && items.length > KEEP_ITEMS) {
    items = items.slice(-KEEP_ITEMS)
    olderSeq = items[0]!.seq
    bytes = JSON.stringify(items).length
  }
  return { v: CACHE_VERSION, epoch: s.epoch, rev: s.rev, lastSeq: s.lastSeq, olderSeq, support: s.support, items, record: s.record ?? null, bytes, usedAt: Date.now() }
}

async function writeNow(key: string, read: () => CacheSnapshot | null): Promise<void> {
  const snap = read()
  if (!snap || !snap.items.length) return
  const value = pack(snap)
  try {
    await backend.put(key, value)
    const all = await backend.list()
    let total = all.reduce((n, m) => n + m.bytes, 0)
    if (total <= MAX_TOTAL_BYTES) return
    for (const m of all.filter((x) => x.key !== key).sort((a, b) => a.usedAt - b.usedAt)) {
      if (total <= EVICT_TO_BYTES) break
      await backend.remove(m.key)
      total -= m.bytes
    }
  } catch {
    disabled = true
  }
}

/** 登记一次写入：同一段对话 2 秒内最多写一次，写的是到点时的最新内容。 */
export function scheduleConvCacheWrite(sessionId: string, source: CacheSource, read: () => CacheSnapshot | null): void {
  if (disabled || !account) return
  const key = keyOf(sessionId, source)
  if (blocked.has(key)) return
  const cur = pending.get(key)
  if (cur) {
    cur.read = read
    return
  }
  const timer = setTimeout(() => {
    const p = pending.get(key)
    pending.delete(key)
    if (p) void writeNow(key, p.read)
  }, WRITE_THROTTLE_MS)
  pending.set(key, { timer, read })
}

/** 关页前把排队的写入立刻发出去（尽力而为）。 */
export function flushConvCache(): void {
  for (const [key, p] of [...pending]) {
    clearTimeout(p.timer)
    pending.delete(key)
    void writeNow(key, p.read)
  }
}

/** 进行中的对话结束或被删除：删掉它的缓存，并忽略之后迟到的写入。 */
export async function dropLiveConvCache(sessionId: string): Promise<void> {
  if (!account) return
  const key = keyOf(sessionId, 'live')
  blocked.add(key)
  const p = pending.get(key)
  if (p) {
    clearTimeout(p.timer)
    pending.delete(key)
  }
  if (disabled) return
  try {
    await backend.remove(key)
  } catch {
    disabled = true
  }
}

/** 对话重新开始（续接）：允许再次缓存。 */
export function allowLiveConvCache(sessionId: string): void {
  if (account) blocked.delete(keyOf(sessionId, 'live'))
}

if (typeof window !== 'undefined') {
  window.addEventListener('pagehide', flushConvCache)
}
