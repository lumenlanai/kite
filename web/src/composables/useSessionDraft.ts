import { onScopeDispose, ref, toValue, watch, type MaybeRefOrGetter } from 'vue'
import { DraftConflictError, getDraft, putDraft } from '../api/convApi'
import { clearLocalDraft, loadLocalDraft, saveLocalDraft } from '../util/draftIdb'
import { validRefs, type MentionRef } from '../components/chat/mention/mentionText'

// 轻松模式输入框的草稿：按会话存在服务端，换设备、刷新都能接着写。
//   · 停顿 800ms 保存一次（带 expectedRev 做并发保护）；服务端回 409 说明别处改过 → 让用户二选一，不静默覆盖。
//   · 保存失败（断网等）先落本机 IndexedDB 并标「未同步」，恢复后自动补传；本机暂存失败也不影响打字。
//   · 草稿第一次点「发送」时生成 deliveryId 并随草稿存下，发送失败后的重试一律复用它，所以不会送达两次。
const DRAFT_SAVE_DELAY_MS = 800
const DRAFT_RETRY_MS = 8000
/** 服务端草稿正文上限（UTF-8 字节）。 */
export const DRAFT_MAX_BYTES = 65536

export type DraftSyncState = 'synced' | 'saving' | 'unsynced'
/** 没同步上去的原因：网络 / 云端读写不通、两台设备改出了冲突、太长存不上云。 */
export type DraftUnsyncedReason = 'offline' | 'conflict' | 'tooLong'

export interface DraftConflict {
  mine: string
  other: string
  otherRev: number
  /** 两份各自的「@电脑」；选哪一份就连它的提到一起用。 */
  mineMentions?: MentionRef[]
  otherMentions?: MentionRef[]
}

export interface DraftDeps {
  /** 草稿里记着的 deliveryId 对应的那条消息现在怎么样；null = 查无此条。 */
  deliveryStatus?: (deliveryId: string) => 'open' | 'delivered' | 'failed' | null
}

/** 冲突的两份：带「@电脑」的才附上各自的引用，没有就保持只有三项。 */
function conflictOf(mine: string, other: string, otherRev: number, mineMentions: MentionRef[], otherMentions: MentionRef[]): DraftConflict {
  return {
    mine,
    other,
    otherRev,
    ...(mineMentions.length ? { mineMentions } : {}),
    ...(otherMentions.length ? { otherMentions } : {}),
  }
}

export function utf8Bytes(s: string): number {
  return new TextEncoder().encode(s).length
}

function newId(): string {
  return globalThis.crypto?.randomUUID?.() ?? `d_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}

const CLIENT_KEY = 'kite.conv.clientId'
function clientId(): string {
  try {
    const cur = sessionStorage.getItem(CLIENT_KEY)
    if (cur) return cur
    const next = newId()
    sessionStorage.setItem(CLIENT_KEY, next)
    return next
  } catch {
    return 'tab'
  }
}

export function useSessionDraft(sessionId: MaybeRefOrGetter<string>, deps: DraftDeps = {}) {
  const text = ref('')
  // 正文里每一处「@电脑」（按位置记）：与正文一起存到服务端，换设备、刷新都还在。
  const mentions = ref<MentionRef[]>([])
  const syncState = ref<DraftSyncState>('synced')
  const unsyncedReason = ref<DraftUnsyncedReason>('offline')
  const conflict = ref<DraftConflict | null>(null)
  const loaded = ref(false)
  // 输入框里的话是从哪条没送到的记录放回来的（送达编号）。随草稿存在服务端：刷新、换设备后再发，仍能让那条旧记录让位。
  const restoredFrom = ref('')

  const cid = clientId()
  let rev = 0
  // 与服务端（或本机暂存）对过的那一份正文：跟它不一样才需要保存。
  let baseline = ''
  let saveTimer: ReturnType<typeof setTimeout> | null = null
  let retryTimer: ReturnType<typeof setTimeout> | null = null
  let inflight: Promise<void> | null = null
  let again = false
  let disposed = false
  // 发送前要把 deliveryId 存上去：正文没变也得写一次。
  let force = false
  // 同一段正文的发送沿用同一个 deliveryId，直到这次发送被接受。
  const sendIds = new Map<string, string>()
  let sentId = ''

  function sid(): string {
    return toValue(sessionId)
  }

  function markUnsynced(reason: DraftUnsyncedReason) {
    unsyncedReason.value = reason
    syncState.value = 'unsynced'
  }

  function clearTimers() {
    if (saveTimer) clearTimeout(saveTimer)
    if (retryTimer) clearTimeout(retryTimer)
    saveTimer = retryTimer = null
  }

  function scheduleRetry() {
    if (retryTimer || disposed) return
    retryTimer = setTimeout(() => {
      retryTimer = null
      void save()
    }, DRAFT_RETRY_MS)
  }

  async function persistLocal(body: string, id = sid()) {
    await saveLocalDraft({ sessionId: id, text: body, baseRev: rev, updatedAt: Date.now(), mentions: validRefs(body, mentions.value) })
  }

  async function doSave(): Promise<void> {
    // 保存途中用户可能已经切到别的会话：后面的清理都按开始保存时的这个会话。
    const id = sid()
    const body = text.value
    const forced = force
    force = false
    if (body === baseline && !forced) {
      syncState.value = 'synced'
      return
    }
    if (utf8Bytes(body) > DRAFT_MAX_BYTES) {
      // 太长存不上云：只留在这台设备上（发送时会作为文件附上）。
      markUnsynced('tooLong')
      await persistLocal(body, id)
      return
    }
    syncState.value = 'saving'
    try {
      const r = await putDraft(id, { text: body, expectedRev: rev, deliveryId: sentId, clientId: cid, restoredFrom: restoredFrom.value, mentions: validRefs(body, mentions.value) })
      if (id !== sid()) {
        // 存上去了，但用户已经切走：版本号和基线属于新的会话，别写进去。
        await clearLocalDraft(id)
        return
      }
      rev = r.rev
      baseline = body
      await clearLocalDraft(id)
      syncState.value = text.value === baseline ? 'synced' : 'saving'
    } catch (e) {
      if (e instanceof DraftConflictError) {
        // 对方跟我写的一样，或对方是空草稿（消息送达后服务端把草稿清了）：不是真冲突，认下新版本继续。
        if (e.draft.text === body) {
          rev = e.draft.rev
          baseline = body
          await clearLocalDraft(id)
          syncState.value = text.value === baseline ? 'synced' : 'saving'
          return
        }
        if (e.draft.text === '') {
          rev = e.draft.rev
          again = true
          syncState.value = 'saving'
          return
        }
        conflict.value = conflictOf(body, e.draft.text, e.draft.rev, validRefs(body, mentions.value), validRefs(e.draft.text, e.draft.mentions ?? []))
        markUnsynced('conflict')
        await persistLocal(body, id)
        return
      }
      markUnsynced('offline')
      await persistLocal(body, id)
      scheduleRetry()
    }
  }

  /** 立刻保存（有保存在途就排在它后面）。 */
  function save(): Promise<void> {
    if (disposed || conflict.value) return Promise.resolve()
    if (inflight) {
      again = true
      return inflight
    }
    inflight = doSave().finally(() => {
      inflight = null
      if (again && !disposed && !conflict.value) {
        again = false
        if (text.value !== baseline) void save()
      } else {
        again = false
      }
    })
    return inflight
  }

  /** 现在就存：有还没存上去的内容时不等 800ms（对话结束、页面卸载前用）；没有就什么都不做。 */
  function flush(): Promise<void> {
    if (saveTimer) {
      clearTimeout(saveTimer)
      saveTimer = null
    }
    if (disposed || conflict.value || text.value === baseline) return inflight ?? Promise.resolve()
    return save()
  }

  /** 输入框内容变了：停顿后保存。 */
  function onInput() {
    if (disposed) return
    if (saveTimer) clearTimeout(saveTimer)
    if (text.value === baseline) {
      syncState.value = 'synced'
      return
    }
    saveTimer = setTimeout(() => {
      saveTimer = null
      void save()
    }, DRAFT_SAVE_DELAY_MS)
  }

  /** 打开会话时恢复草稿：服务端的为准，本机有没同步的就按版本判断是接着用还是让用户选。 */
  async function load(): Promise<void> {
    const id = sid()
    loaded.value = false
    const local = await loadLocalDraft(id)
    let server: Awaited<ReturnType<typeof getDraft>> | null = null
    try {
      server = await getDraft(id)
    } catch {
      server = null
    }
    if (disposed || id !== sid()) return
    if (!server) {
      // 读不到云端：用本机暂存的（如果有），并标未同步。
      if (local) {
        rev = local.baseRev
        baseline = ''
        text.value = local.text
        mentions.value = validRefs(local.text, local.mentions ?? [])
        markUnsynced('offline')
        scheduleRetry()
      }
      loaded.value = true
      return
    }
    rev = server.rev
    restoredFrom.value = server.text ? (server.restoredFrom ?? '') : ''
    let shown = server.text
    // 草稿里记着的 deliveryId 已经在送了（或已送达）：这段话已经发出去，不再放回输入框；没送到的才放回来重试。
    if (server.deliveryId) {
      const st = deps.deliveryStatus?.(server.deliveryId) ?? null
      if (st === 'open' || st === 'delivered') {
        shown = ''
        restoredFrom.value = ''
        // 这段话已经发出去了：把云端还留着的这份也清掉，免得之后记录不在了又冒出来。
        if (server.text) {
          baseline = server.text
          text.value = ''
          mentions.value = []
          syncState.value = 'saving'
          loaded.value = true
          void save()
          return
        }
      } else if (server.text && st !== 'failed') sendIds.set(server.text, server.deliveryId) // 服务端已判没送到的编号不沿用：再发是新的一次
    }
    if (local && local.text !== server.text) {
      restoredFrom.value = '' // 本机另有没同步的内容：服务端记的来源不一定还对得上这段话
      if (local.baseRev === server.rev) {
        // 别处没动过，只是这台设备上有没来得及同步的新内容：接着用并补传。
        baseline = server.text
        text.value = local.text
        mentions.value = validRefs(local.text, local.mentions ?? [])
        markUnsynced('offline')
        loaded.value = true
        void save()
        return
      }
      conflict.value = conflictOf(local.text, server.text, server.rev, validRefs(local.text, local.mentions ?? []), validRefs(server.text, server.mentions ?? []))
      baseline = server.text
      text.value = server.text
      mentions.value = validRefs(server.text, server.mentions ?? [])
      markUnsynced('conflict')
      loaded.value = true
      return
    }
    if (local) void clearLocalDraft(id)
    baseline = shown
    text.value = shown
    mentions.value = shown ? validRefs(shown, server.mentions ?? []) : []
    syncState.value = 'synced'
    loaded.value = true
  }

  /** 二选一的结果。用这份 = 覆盖服务端；用另一台的 = 丢掉本机这份。 */
  async function resolveConflict(choice: 'mine' | 'other'): Promise<void> {
    const c = conflict.value
    if (!c) return
    conflict.value = null
    rev = c.otherRev
    if (choice === 'other') {
      baseline = c.other
      text.value = c.other
      mentions.value = c.otherMentions ?? []
      syncState.value = 'synced'
      await clearLocalDraft(sid())
      return
    }
    baseline = c.other
    // 打开会话时的冲突，输入框里放的是对方那份：换成这份。运行中的冲突输入框里本来就是这份（可能又多打了几个字），不动它。
    if (text.value === c.other) {
      text.value = c.mine
      mentions.value = c.mineMentions ?? []
    }
    await save()
  }

  /**
   * 点「发送」：返回这次要用的 deliveryId（同一段草稿重试沿用）。同时把它连同正文存进草稿，
   * 这样刷新后还能认出「这段话正在送」。保存失败不拦发送。
   */
  async function beginSend(): Promise<{ deliveryId: string; rev: number }> {
    const key = text.value
    let id = sendIds.get(key)
    if (!id) {
      id = newId()
      sendIds.set(key, id)
    }
    sentId = id
    if (saveTimer) {
      clearTimeout(saveTimer)
      saveTimer = null
    }
    if (inflight) await inflight.catch(() => {})
    force = true
    await save()
    return { deliveryId: id, rev }
  }

  /** 这次发送被服务端接受：清空输入框，下次发送换新的 deliveryId。 */
  function sendAccepted(deliveryId: string) {
    let key: string | null = null
    for (const [k, v] of sendIds) if (v === deliveryId) key = k
    if (key === null) return
    sendIds.delete(key)
    if (sentId === deliveryId) sentId = ''
    if (text.value === key) {
      text.value = ''
      mentions.value = []
      onInput()
    }
    restoredFrom.value = ''
  }

  /**
   * 服务端确认这段话没送到：把它放回输入框（输入框是空的才放）。已经终态失败的编号不再沿用——
   * 服务端对同一编号只会还回那条失败记录，再发要当作一次新的发送。
   */
  function sendFailed(key: string, from = '', keyMentions: MentionRef[] = []) {
    if (!text.value) {
      restoredFrom.value = from
      text.value = key
      mentions.value = validRefs(key, keyMentions)
      onInput()
    }
  }

  // 输入框清空了：之后写的是新的话，不再对应那条失败记录。
  watch(text, (v) => {
    if (!v) {
      restoredFrom.value = ''
      mentions.value = []
    }
  })

  watch(
    () => toValue(sessionId),
    (_now, was) => {
      // 刚打完、还没来得及保存的话属于离开的那个会话：先落到本机暂存，回来时 load 会接上。
      if (was && text.value !== baseline && !conflict.value) void persistLocal(text.value, was)
      clearTimers()
      conflict.value = null
      sendIds.clear()
      sentId = ''
      rev = 0
      baseline = ''
      text.value = ''
      mentions.value = []
      restoredFrom.value = ''
      syncState.value = 'synced'
      void load()
    },
  )

  function onOnline() {
    if (syncState.value === 'unsynced' && !conflict.value) void save()
  }
  if (typeof window !== 'undefined') window.addEventListener('online', onOnline)

  onScopeDispose(() => {
    // 先立刻存一次再标记卸载：对话一结束页面就换成记录版，没发出去的字要已经在服务端，记录页才读得到。
    void flush()
    disposed = true
    clearTimers()
    if (typeof window !== 'undefined') window.removeEventListener('online', onOnline)
    // 离开前还没存的内容尽力存一下（页面卸载后这一步不保证完成）。
    if (text.value !== baseline && !conflict.value) void persistLocal(text.value)
  })

  return { text, mentions, restoredFrom, syncState, unsyncedReason, conflict, loaded, load, onInput, save, flush, resolveConflict, beginSend, sendAccepted, sendFailed }
}
