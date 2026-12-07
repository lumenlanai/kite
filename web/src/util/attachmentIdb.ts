// 对话页输入框里「还没发送的附件」的本机暂存（IndexedDB）：刷新页面后还在。
// 与 draftIdb 同一条纪律——读写全部包在 try/catch 里，隐私窗口、清过站点数据、存储被禁或配额满时只是少了一层保险，
// 附件照常留在页面内存里，所以这里的函数永远不抛错。
export interface StoredAttachment {
  sessionId: string
  id: string
  /** 同一会话内的先后顺序。 */
  order: number
  /** 存下的时刻（毫秒）：超过保留期的记录在下次打开时清掉。 */
  savedAt: number
  /** 本机有文件的条目；撤回放回来的已上传条目没有，只有 remote。 */
  file?: File
  /** 撤回放回输入框的已上传条目：文件已经在会话里，本机只记它的位置与展示信息（绝对路径与对话气泡里的附件同一个）。 */
  remote?: { path: string; name: string; mime: string; size: number }
}

export interface AttachmentBackend {
  /** 有暂存附件的对话（去重）。 */
  sessions(): Promise<string[]>
  list(sessionId: string): Promise<StoredAttachment[]>
  put(rec: StoredAttachment): Promise<void>
  remove(sessionId: string, id: string): Promise<void>
  removeSession(sessionId: string): Promise<void>
  /** 删掉所有存得比这个时刻早的记录（不分会话）。 */
  purgeBefore(savedAt: number): Promise<void>
}

/** 单个文件存进本机的上限：再大的图只在本页里留着，刷新后不保留（会给出提示）。 */
export const PERSIST_MAX_FILE_BYTES = 10 * 1024 * 1024
/** 一个会话的输入框里最多替用户存多少字节。 */
export const PERSIST_MAX_SESSION_BYTES = 30 * 1024 * 1024
/** 本机暂存的保留期：会话结束、用户再也没回来的草稿不会永远占着浏览器的空间。 */
const PERSIST_TTL_MS = 7 * 24 * 60 * 60 * 1000

const DB_NAME = 'kite-conv-attachments'
const STORE = 'files'

function openDb(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined' || !indexedDB) {
      reject(new Error('no indexedDB'))
      return
    }
    const req = indexedDB.open(DB_NAME, 1)
    req.onupgradeneeded = () => {
      const store = req.result.createObjectStore(STORE, { keyPath: ['sessionId', 'id'] })
      store.createIndex('bySession', 'sessionId')
    }
    req.onsuccess = () => resolve(req.result)
    req.onerror = () => reject(req.error ?? new Error('indexedDB open failed'))
  })
}

function tx<T>(mode: IDBTransactionMode, fn: (store: IDBObjectStore) => IDBRequest<T> | void): Promise<T | undefined> {
  return openDb().then(
    (db) =>
      new Promise<T | undefined>((resolve, reject) => {
        const t = db.transaction(STORE, mode)
        const req = fn(t.objectStore(STORE))
        let out: T | undefined
        if (req) req.onsuccess = () => (out = req.result)
        t.oncomplete = () => {
          db.close()
          resolve(out)
        }
        t.onerror = () => reject(t.error ?? new Error('indexedDB request failed'))
        t.onabort = () => {
          db.close()
          reject(t.error ?? new Error('indexedDB aborted'))
        }
      }),
  )
}

const idbBackend: AttachmentBackend = {
  async sessions() {
    const keys = await tx<IDBValidKey[]>('readonly', (s) => s.index('bySession').getAllKeys())
    return [...new Set((keys ?? []).map(String))]
  },
  async list(sessionId) {
    const rows = await tx<StoredAttachment[]>('readonly', (s) => s.index('bySession').getAll(sessionId))
    return rows ?? []
  },
  async put(rec) {
    await tx('readwrite', (s) => s.put(rec))
  },
  async remove(sessionId, id) {
    await tx('readwrite', (s) => s.delete([sessionId, id]))
  },
  async removeSession(sessionId) {
    await tx('readwrite', (s) => {
      const cur = s.index('bySession').openKeyCursor(IDBKeyRange.only(sessionId))
      cur.onsuccess = () => {
        const c = cur.result
        if (!c) return
        s.delete(c.primaryKey)
        c.continue()
      }
    })
  },
  async purgeBefore(savedAt) {
    await tx('readwrite', (s) => {
      const cur = s.openCursor()
      cur.onsuccess = () => {
        const c = cur.result
        if (!c) return
        // 没有存档时刻的记录当作刚存的，不误删。
        if (typeof c.value.savedAt === 'number' && c.value.savedAt < savedAt) c.delete()
        c.continue()
      }
    })
  },
}

let backend: AttachmentBackend = idbBackend
// 每次页面打开只清一次过期记录。
let purged = false

export async function listStoredAttachments(sessionId: string): Promise<StoredAttachment[]> {
  if (!purged) {
    purged = true
    try {
      await backend.purgeBefore(Date.now() - PERSIST_TTL_MS)
    } catch {
      // 清不掉不影响读：下次打开页面再清。
    }
  }
  try {
    return (await backend.list(sessionId)).sort((a, b) => a.order - b.order)
  } catch {
    return []
  }
}

/** 输入框里还有没发出的附件的对话（本机暂存，只在这个浏览器里有）；读不出来就是空。 */
export async function listStoredAttachmentSessions(): Promise<string[]> {
  try {
    return await backend.sessions()
  } catch {
    return []
  }
}

export async function saveStoredAttachment(rec: StoredAttachment): Promise<boolean> {
  try {
    await backend.put(rec)
    return true
  } catch {
    return false
  }
}

export async function removeStoredAttachment(sessionId: string, id: string): Promise<void> {
  try {
    await backend.remove(sessionId, id)
  } catch {
    // 删不掉就留着：下次打开时用户再移除一次即可，不影响使用。
  }
}

export async function clearStoredAttachments(sessionId: string): Promise<void> {
  try {
    await backend.removeSession(sessionId)
  } catch {
    // 同上。
  }
}
