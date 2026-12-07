// 轻松模式草稿的本机暂存（IndexedDB）：断网或保存失败时先落在这里，恢复后补传。
// 读写全部包在 try/catch 里——隐私窗口、清过站点数据、存储被禁时 IndexedDB 会不可用，这时只是少了一层保险，
// 打字和发送照常，所以这里的函数永远不抛错。
import type { MentionRef } from '../components/chat/mention/mentionText'

export interface LocalDraft {
  sessionId: string
  text: string
  /** 写下这份草稿时已知的服务端版本；恢复补传时用来判断别处有没有改过。 */
  baseRev: number
  updatedAt: number
  /** 正文里每一处「@电脑」（按位置记）；旧暂存没有这一项。 */
  mentions?: MentionRef[]
}

export interface DraftBackend {
  /** 本机暂存里的全部草稿（只用来给会话列表画「草稿」小标）。 */
  all(): Promise<LocalDraft[]>
  get(sessionId: string): Promise<LocalDraft | null>
  put(draft: LocalDraft): Promise<void>
  remove(sessionId: string): Promise<void>
}

const DB_NAME = 'kite-conv-drafts'
const STORE = 'drafts'

function openDb(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined') {
      reject(new Error('no indexedDB'))
      return
    }
    const req = indexedDB.open(DB_NAME, 1)
    req.onupgradeneeded = () => {
      req.result.createObjectStore(STORE, { keyPath: 'sessionId' })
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

const idbBackend: DraftBackend = {
  async all() {
    return (await run<LocalDraft[]>('readonly', (s) => s.getAll())) ?? []
  },
  async get(sessionId) {
    return ((await run<LocalDraft | undefined>('readonly', (s) => s.get(sessionId))) as LocalDraft | undefined) ?? null
  },
  async put(draft) {
    await run('readwrite', (s) => s.put(draft))
  },
  async remove(sessionId) {
    await run('readwrite', (s) => s.delete(sessionId))
  },
}

let backend: DraftBackend = idbBackend

export async function saveLocalDraft(draft: LocalDraft): Promise<boolean> {
  try {
    await backend.put(draft)
    return true
  } catch {
    return false
  }
}

/** 本机暂存里正文非空白的草稿所属的对话；读不出来就是空。 */
export async function listLocalDraftSessions(): Promise<string[]> {
  try {
    return (await backend.all()).filter((d) => d.text.trim() !== '').map((d) => d.sessionId)
  } catch {
    return []
  }
}

export async function loadLocalDraft(sessionId: string): Promise<LocalDraft | null> {
  try {
    return await backend.get(sessionId)
  } catch {
    return null
  }
}

export async function clearLocalDraft(sessionId: string): Promise<void> {
  try {
    await backend.remove(sessionId)
  } catch {
    // 清不掉就留着：下次打开会和服务端对一次，不影响使用。
  }
}
