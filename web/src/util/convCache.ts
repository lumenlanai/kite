// 对话的浏览器本地缓存（IndexedDB）：再次打开同一段对话时先显示上次看到的，再只向服务端要「此后变过的」。
// 读写全部包在 try/catch 里——隐私窗口、清过站点数据、存储被禁时 IndexedDB 不可用，这时整个缓存层停用，
// 行为与没有缓存时完全相同，所以这里的函数永远不抛错。
import type { ConvItem, ConvLive, ConvRecordMeta, ConvSupport } from '../wire/events'
import { itemTextBytes } from './convWeight'

/** 缓存值的格式版本；对不上的一律当作损坏，删掉后整份重取。 */
// 1 版缓存的 rev 可能已越过漏补的条目，整份丢掉重取一次。
const CACHE_VERSION = 2
// 单段对话缓存的上限：按文本字段长度估算的字符数（itemTextBytes），不做序列化。
const MAX_ENTRY_BYTES = 2_000_000
const MAX_TOTAL_BYTES = 64 * 1024 * 1024
/** 超过总量后淘汰到这个大小。 */
const EVICT_TO_BYTES = 48 * 1024 * 1024
/** 单条超限时只留最新的这么多条（与服务端一窗的条数上限一致）。 */
const KEEP_ITEMS = 300
// 写入：内容停止变化 2 秒后写；持续变化时最迟 10 秒写一次；到点后放进浏览器空闲回调。
const WRITE_DEBOUNCE_MS = 2000
const WRITE_MAX_WAIT_MS = 10_000
const IDLE_TIMEOUT_MS = 2000

export type CacheSource = 'live' | 'record'

export interface CachedConv {
  v: number
  epoch: string
  rev: number
  lastSeq: number
  olderSeq: number
  stored?: boolean
  storedThrough?: number
  invalidated?: boolean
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

// 新库：值与「大小 / 最近使用时间」分两个仓放，淘汰清单只读 meta，不碰别人的值。旧库 kite-conv-cache 首次打开新库时删掉（不读内容）。
const DB_NAME = 'kite-conv-cache-v2'
const OLD_DB_NAME = 'kite-conv-cache'
const STORE = 'entries'
const META = 'meta'
let oldDbDropped = false

function openDb(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined') {
      reject(new Error('no indexedDB'))
      return
    }
    const req = indexedDB.open(DB_NAME, 1)
    req.onupgradeneeded = () => {
      req.result.createObjectStore(STORE)
      req.result.createObjectStore(META)
    }
    req.onsuccess = () => {
      if (!oldDbDropped) {
        oldDbDropped = true
        try {
          indexedDB.deleteDatabase(OLD_DB_NAME)
        } catch {
          // 删不掉就留着，缓存可丢弃
        }
      }
      resolve(req.result)
    }
    req.onerror = () => reject(req.error ?? new Error('indexedDB open failed'))
  })
}

/** 在一个事务里（两个仓）做一件事；事务提交后才算完成。 */
function run<T>(mode: IDBTransactionMode, fn: (tx: IDBTransaction) => IDBRequest<T>): Promise<T> {
  return openDb().then(
    (db) =>
      new Promise<T>((resolve, reject) => {
        const tx = db.transaction([STORE, META], mode)
        let result: T
        const req = fn(tx)
        req.onsuccess = () => {
          result = req.result
        }
        req.onerror = () => reject(req.error ?? new Error('indexedDB request failed'))
        tx.oncomplete = () => {
          db.close()
          resolve(result)
        }
        tx.onabort = () => {
          db.close()
          reject(tx.error ?? new Error('indexedDB aborted'))
        }
      }),
  )
}

const idbBackend: ConvCacheBackend = {
  get: (key) => run<unknown>('readonly', (tx) => tx.objectStore(STORE).get(key)),
  async put(key, value) {
    await run('readwrite', (tx) => {
      tx.objectStore(STORE).put(value, key)
      return tx.objectStore(META).put({ bytes: value.bytes, usedAt: value.usedAt }, key)
    })
  },
  async remove(key) {
    await run('readwrite', (tx) => {
      tx.objectStore(STORE).delete(key)
      return tx.objectStore(META).delete(key)
    })
  },
  async list() {
    const db = await openDb()
    return new Promise<CacheMeta[]>((resolve, reject) => {
      const out: CacheMeta[] = []
      const tx = db.transaction(META, 'readonly')
      const req = tx.objectStore(META).openCursor()
      req.onsuccess = () => {
        const cur = req.result
        if (!cur) return
        const v = cur.value as Partial<CacheMeta> | null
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
let accountEpoch = 0
let writes = Promise.resolve()

function queueWrite(operation: () => Promise<void>): Promise<void> {
  writes = writes.then(operation, operation)
  return writes
}

/** 测试里换成内存后端；传 null 还原。 */
export function setConvCacheBackendForTest(next: ConvCacheBackend | null): void {
  backend = next ?? idbBackend
  disabled = false
  account = ''
  accountEpoch++
  writes = Promise.resolve()
  for (const p of pending.values()) clearTimeout(p.timer)
  pending.clear()
  blocked.clear()
}

const keyOf = (sessionId: string, source: CacheSource) => `${account}:${sessionId}:${source}`

/** 当前登录的账号：换账号或退出登录时，上一个账号的缓存整体清掉（缓存不跨账号、不留在公用电脑上）。 */
export function setConvCacheAccount(next: string): void {
  const prev = account
  if (prev === next) return
  for (const p of pending.values()) clearTimeout(p.timer)
  pending.clear()
  blocked.clear()
  disabled = false
  accountEpoch++
  account = next
  if (prev) void queueWrite(() => purgeAccount(prev))
}

async function purgeAccount(id: string): Promise<void> {
  try {
    const prefix = `${id}:`
    for (const m of await backend.list()) if (m.key.startsWith(prefix)) await backend.remove(m.key)
  } catch {
    // A retired account's storage failure does not affect the current one.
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
  const epoch = accountEpoch
  try {
    await writes
    if (epoch !== accountEpoch || disabled) return null
    const v = await backend.get(key)
    if (epoch !== accountEpoch) return null
    if (v === undefined || v === null) return null
    if (!valid(v)) {
      await backend.remove(key).catch(() => {})
      return null
    }
    return v.invalidated ? null : v
  } catch {
    if (epoch === accountEpoch) disabled = true
    return null
  }
}

export interface CacheSnapshot {
  epoch: string
  rev: number
  lastSeq: number
  olderSeq: number
  stored?: boolean
  storedThrough?: number
  invalidated?: boolean
  support: ConvSupport | null
  items: ConvItem[]
  record?: ConvRecordMeta | null
  /** 进行中层不缓存（它随直播变化，打开时由快照重新带来）。 */
  live?: ConvLive | null
}

const pending = new Map<string, { timer: ReturnType<typeof setTimeout>; firstAt: number; read: () => CacheSnapshot | null }>()
// 已结束的对话：之后的写入一律忽略，直到它重新开始。
const blocked = new Set<string>()

const sizeOf = (items: readonly ConvItem[]) => items.reduce((n, it) => n + itemTextBytes(it), 0)

function pack(s: CacheSnapshot): CachedConv {
  let items = s.items
  let olderSeq = s.olderSeq
  let bytes = sizeOf(items)
  if (bytes > MAX_ENTRY_BYTES && items.length > KEEP_ITEMS) {
    items = items.slice(-KEEP_ITEMS)
    olderSeq = items[0]!.seq
    bytes = sizeOf(items)
  }
  return { v: CACHE_VERSION, epoch: s.epoch, rev: s.rev, lastSeq: s.lastSeq, olderSeq, support: s.support, items,
    stored: s.stored, storedThrough: s.storedThrough, invalidated: s.invalidated, record: s.record ?? null, bytes, usedAt: Date.now() }
}

function writeNow(key: string, read: () => CacheSnapshot | null): Promise<void> {
  const epoch = accountEpoch
  const snap = read()
  if (!snap || (!snap.items.length && !snap.invalidated)) return Promise.resolve()
  return queueWrite(async () => {
    if (epoch !== accountEpoch || blocked.has(key) || disabled) return
    try {
      await backend.put(key, pack(snap))
      if (epoch !== accountEpoch) return
      const all = await backend.list()
      let total = all.reduce((n, m) => n + m.bytes, 0)
      if (total <= MAX_TOTAL_BYTES) return
      for (const m of all.filter((x) => x.key !== key).sort((a, b) => a.usedAt - b.usedAt)) {
        if (total <= EVICT_TO_BYTES || epoch !== accountEpoch) break
        await backend.remove(m.key)
        total -= m.bytes
      }
    } catch {
      if (epoch === accountEpoch) disabled = true
    }
  })
}

/** 到点后放进浏览器空闲回调（没有该接口时下一个宏任务）；写之前再看一眼它有没有被拦下。 */
function whenIdle(fn: () => void): void {
  if (typeof requestIdleCallback === 'function') requestIdleCallback(fn, { timeout: IDLE_TIMEOUT_MS })
  else setTimeout(fn, 0)
}

/** 登记一次写入：内容停止变化 2 秒后写；持续变化时最迟 10 秒写一次；写的是到点时的最新内容。 */
export function scheduleConvCacheWrite(sessionId: string, source: CacheSource, read: () => CacheSnapshot | null): void {
  if (disabled || !account) return
  const key = keyOf(sessionId, source)
  if (blocked.has(key)) return
  const cur = pending.get(key)
  const firstAt = cur?.firstAt ?? Date.now()
  if (cur) clearTimeout(cur.timer)
  const wait = Math.max(0, Math.min(WRITE_DEBOUNCE_MS, firstAt + WRITE_MAX_WAIT_MS - Date.now()))
  const timer = setTimeout(() => {
    const p = pending.get(key)
    if (!p) return
    whenIdle(() => {
      if (pending.get(key) !== p) return
      pending.delete(key)
      void writeNow(key, p.read)
    })
  }, wait)
  pending.set(key, { timer, firstAt, read })
}

export function invalidateConvCache(sessionId: string, source: CacheSource, snapshot: CacheSnapshot): void {
  if (!account) return
  const key = keyOf(sessionId, source)
  cancelWrite(key)
  void writeNow(key, () => ({ ...snapshot, items: [], invalidated: true }))
}

function cancelWrite(key: string): void {
  const p = pending.get(key)
  if (p) clearTimeout(p.timer)
  pending.delete(key)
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
  cancelWrite(key)
  const epoch = accountEpoch
  await queueWrite(async () => {
    try {
      await backend.remove(key)
    } catch {
      if (epoch === accountEpoch) disabled = true
    }
  })
}

/** 对话重新开始（续接）：允许再次缓存。 */
export function allowLiveConvCache(sessionId: string): void {
  if (account) blocked.delete(keyOf(sessionId, 'live'))
}

if (typeof window !== 'undefined') {
  window.addEventListener('pagehide', flushConvCache)
}
