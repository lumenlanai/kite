import { computed, ref, watch, type Ref } from 'vue'
import { MAX_ATTACHMENT_BYTES, MAX_ATTACHMENT_COUNT, uploadSessionAttachment, stageAttachments, uploadedOfPath, type UploadedAttachment } from '../api/attachments'
import type { DeliveryAttachment } from '../api/session'
import { t } from '../i18n'
import {
  PERSIST_MAX_FILE_BYTES,
  PERSIST_MAX_SESSION_BYTES,
  clearStoredAttachments,
  listStoredAttachments,
  removeStoredAttachment,
  saveStoredAttachment,
  type StoredAttachment,
} from '../util/attachmentIdb'

// 附件列表：三种加法（「＋」选文件、粘贴、拖入）进同一个列表，逐个移除，上传也在这里——
// 新建页与对话页共用，别再各写一份。文件本体只在浏览器里预览；会话起来之前没有地方可传，
// 所以新建页是「先排着、会话起来后一起传」，对话页是「有会话就传」。
//   · 单个超过 MAX_ATTACHMENT_BYTES、或一次超过 MAX_ATTACHMENT_COUNT 个的不加入，并说明有几个没加。
//   · 上传失败的那几个留在列表里标红，其余照常；重试只重传失败的。
//   · 给了 session（对话页）：文件一加进来就开始传，全部传完才算可发；没给（新建页）：先排着，发送时一起传。
//   · 对话页的附件按会话各存一份（草稿的一部分）：换会话、切到「设备」、切简洁 / 极客、刷新页面再回来都还在，
//     互不串；发送成功或用户自己移除才清掉。刷新后还在靠本机暂存（IndexedDB，有大小上限，超限的只留在本页里并提示一句）；
//     本机存储不可用时照常用，只是刷新后不保留。
export type AttachmentState = 'ready' | 'uploading' | 'failed'
export interface AttachmentItem {
  id: string
  /** 本机的文件。撤回放回输入框的已上传条目没有（文件已在会话里），那种条目有 remotePath。 */
  file?: File
  /** 展示与发送用的信息：有文件时取自文件，没有文件时取自送达记录。 */
  name: string
  mime: string
  size: number
  /** 只有已上传结果、没有本机文件的条目：它在会话里的绝对路径（与对话气泡里同一个附件的 path 相同），预览按它向会话所在电脑取。 */
  remotePath?: string
  state: AttachmentState
  uploaded?: UploadedAttachment
  /** 传到了哪个会话：会话换了，传好的也要重传。 */
  forSession?: string
}

/** 没有本机文件的已上传条目的预览来源：按路径取（取过的同步返回地址，没取过的 want 去取，取不到就是 undefined）。 */
export interface AttachmentRemotePreview {
  urlOf(path: string): string | undefined
  want(paths: string[]): void
}

export interface AttachmentsOptions {
  /** 当前能往哪个会话传；返回空 = 还没有会话，先排着。 */
  session?: () => string | undefined
  /** 这一刻是否不收图片（这个对话发不了图）：为真时 add 把图片挡在附件之外，其余文件照常加入。 */
  rejectImages?: () => boolean
  /** add 挡下了图片：每次 add 至多回调一次，由调用方用浮层说明。 */
  onRejected?: () => void
}

// 每个会话一份：留在页面内存里，组件被卸载（换成「设备」页、极客模式）或按会话重建时也不丢。
interface SessionStore {
  items: Ref<AttachmentItem[]>
  /** 清空一次加一：读本机暂存途中被清空的，读回来的要丢掉。 */
  gen: number
  hydrating: Promise<void> | null
  hydrated: boolean
  /** 用户已经移除的：读本机暂存途中移除的，读回来不能又冒出来。 */
  removed: Set<string>
  /** 已经（或正在）存进本机的附件及其字节数。 */
  persisted: Map<string, number>
  order: number
}
const stores = new Map<string, SessionStore>()
function storeOf(sessionId: string): SessionStore {
  let st = stores.get(sessionId)
  if (!st) {
    st = { items: ref<AttachmentItem[]>([]), gen: 0, hydrating: null, hydrated: false, removed: new Set(), persisted: new Map(), order: 0 }
    stores.set(sessionId, st)
  }
  return st
}
// 编号要跨刷新不撞：本机暂存里留着上一次页面的编号。
const pageTag = `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`
let seq = 0
// 同一个文件同一时刻只有一次上传在飞；编号全局唯一，换会话、重建组件后仍然只传一次。
const inflight = new Map<string, Promise<void>>()

function itemOfStored(r: StoredAttachment, sessionId: string): AttachmentItem | null {
  if (r.file) return { id: r.id, file: r.file, name: r.file.name, mime: r.file.type, size: r.file.size, state: 'ready' }
  if (!r.remote) return null
  return { id: r.id, name: r.remote.name, mime: r.remote.mime, size: r.remote.size, remotePath: r.remote.path, uploaded: uploadedOfPath(r.remote.path, r.remote.name), forSession: sessionId, state: 'ready' }
}

async function hydrate(sessionId: string): Promise<void> {
  const st = storeOf(sessionId)
  if (st.hydrated) return
  if (st.hydrating) return st.hydrating
  const gen = st.gen
  st.hydrating = (async () => {
    const rows = await listStoredAttachments(sessionId)
    st.hydrated = true
    if (st.gen !== gen) return
    const have = new Set(st.items.value.map((x) => x.id))
    const back = rows.filter((r) => !have.has(r.id) && !st.removed.has(r.id))
    for (const r of rows) st.order = Math.max(st.order, r.order)
    if (!back.length) return
    for (const r of back) st.persisted.set(r.id, r.file?.size ?? 0)
    st.items.value = [...back.flatMap((r) => { const it = itemOfStored(r, sessionId); return it ? [it] : [] }), ...st.items.value]
  })()
  return st.hydrating
}

export function useAttachments(opts: AttachmentsOptions = {}) {
  // 有会话：用该会话那一份（换会话时跟着换）；没有会话（新建页）：只在这个组件里。
  const key = () => opts.session?.() || ''
  const own = ref<AttachmentItem[]>([])
  const items = computed<AttachmentItem[]>({
    get: () => (key() ? storeOf(key()).items.value : own.value),
    set: (v) => {
      if (key()) storeOf(key()).items.value = v
      else own.value = v
    },
  })
  const note = ref('')
  // 「刷新后不会保留」是提醒：图还在、还能发，不是失败，所以与真正没加进来的 note 分开放，样式也不同。
  const keepNote = ref('')
  const dragging = ref(false)
  let dragDepth = 0
  watch(
    key,
    (id) => {
      note.value = ''
      keepNote.value = ''
      if (id) void hydrate(id)
    },
    { immediate: true },
  )
  /** 某个会话的那一份（没有会话时就是自己的）；发送途中用户可能已经切走，所以按发送时的会话取。 */
  const listOf = (sessionId?: string): AttachmentItem[] => (opts.session && sessionId ? storeOf(sessionId).items.value : items.value)

  /**
   * 加入文件。
   */
  function add(list: Iterable<File>) {
    let tooBig = 0
    let tooMany = 0
    let notKept = 0
    let notKeptImage = true
    let rejected = false
    const next = [...items.value]
    const fresh: string[] = []
    const sid = key()
    const st = sid ? storeOf(sid) : null
    let kept = st ? [...st.persisted.values()].reduce((a, b) => a + b, 0) : 0
    for (const file of list) {
      if (file.type.startsWith('image/') && opts.rejectImages?.()) rejected = true
      else if (file.size > MAX_ATTACHMENT_BYTES) tooBig++
      else if (next.length >= MAX_ATTACHMENT_COUNT) tooMany++
      else {
        const id = `a${pageTag}-${++seq}`
        next.push({ id, file, name: file.name, mime: file.type, size: file.size, state: 'ready' })
        fresh.push(id)
        if (st) {
          if (file.size > PERSIST_MAX_FILE_BYTES || kept + file.size > PERSIST_MAX_SESSION_BYTES) {
            notKept++
            notKeptImage = notKeptImage && file.type.startsWith('image/')
          } else {
            kept += file.size
            st.persisted.set(id, file.size)
            const gen = st.gen
            void saveStoredAttachment({ sessionId: sid, id, order: ++st.order, savedAt: Date.now(), file }).then((ok) => {
              if (!ok) {
                st.persisted.delete(id)
                return
              }
              // 写入还没完成时附件已经被发送清空 / 被用户移除：这条记录不能留在本机，否则刷新后又冒出来。
              if (st.gen !== gen || st.removed.has(id)) void removeStoredAttachment(sid, id)
            })
          }
        }
      }
    }
    items.value = next
    if (sid) for (const id of fresh) void send(id, sid)
    if (rejected) opts.onRejected?.()
    note.value = [
      tooBig ? t('att.tooBig', { n: tooBig, mb: MAX_ATTACHMENT_BYTES / 1024 / 1024 }) : '',
      tooMany ? t('att.tooMany', { n: tooMany, max: MAX_ATTACHMENT_COUNT }) : '',
    ].filter(Boolean).join('；')
    keepNote.value = notKept === 1 ? t(notKeptImage ? 'att.keepImage' : 'att.keepFile') : notKept > 1 ? t('att.keepMany', { n: notKept }) : ''
  }
  /**
   * 撤回的消息把附件放回来：条目只有送达记录里的信息（路径、名字、类型、大小），文件早已在会话里，
   * 直接算「已上传到本会话」——不重新上传，再发送时按原路径随消息发出。数量沿用「一次最多 MAX_ATTACHMENT_COUNT 个」，多出的不放回。
   * 没有本机文件，所以暂存时只记位置与展示信息，刷新后照样回来。
   */
  function restore(list: readonly DeliveryAttachment[]) {
    const sid = key()
    if (!sid || !list.length) return
    const st = storeOf(sid)
    const next = [...items.value]
    const fresh: AttachmentItem[] = []
    let tooMany = 0
    for (const a of list) {
      if (next.length >= MAX_ATTACHMENT_COUNT) {
        tooMany++
        continue
      }
      const name = a.name || a.path.split('/').pop() || a.path
      const item: AttachmentItem = {
        id: `a${pageTag}-${++seq}`, name, mime: a.mime ?? '', size: a.size ?? 0, remotePath: a.path,
        uploaded: uploadedOfPath(a.path, name), forSession: sid, state: 'ready',
      }
      next.push(item)
      fresh.push(item)
    }
    items.value = next
    for (const it of fresh) {
      st.persisted.set(it.id, 0)
      const gen = st.gen
      void saveStoredAttachment({ sessionId: sid, id: it.id, order: ++st.order, savedAt: Date.now(), remote: { path: it.remotePath!, name: it.name, mime: it.mime, size: it.size } }).then((ok) => {
        if (!ok) st.persisted.delete(it.id)
        else if (st.gen !== gen || st.removed.has(it.id)) void removeStoredAttachment(sid, it.id)
      })
    }
    note.value = tooMany ? t('att.tooMany', { n: tooMany, max: MAX_ATTACHMENT_COUNT }) : ''
  }
  function remove(id: string) {
    items.value = items.value.filter((x) => x.id !== id)
    note.value = ''
    keepNote.value = ''
    const sid = key()
    if (!sid) return
    const st = storeOf(sid)
    st.removed.add(id)
    st.persisted.delete(id)
    void removeStoredAttachment(sid, id)
  }
  /** 清空某个会话的附件（默认当前这个）。发送是异步的，用户可能已经切到别的会话，所以发送那头要传发送时的会话。 */
  function clear(sessionId?: string) {
    const sid = opts.session ? sessionId || key() : ''
    if (!sid) {
      own.value = []
      note.value = ''
      keepNote.value = ''
      return
    }
    const st = storeOf(sid)
    st.items.value = []
    st.gen++
    st.persisted.clear()
    void clearStoredAttachments(sid)
    if (sid === key()) {
      note.value = ''
      keepNote.value = ''
    }
  }

  function onPick(e: Event) {
    const el = e.target as HTMLInputElement
    if (el.files) add(Array.from(el.files))
    el.value = ''
  }
  // 粘贴：只接文件（截图、从文件管理器复制的文件）；纯文字照常是文字，不变成附件。
  function onPaste(e: ClipboardEvent) {
    const files = Array.from(e.clipboardData?.files ?? [])
    if (!files.length) return
    e.preventDefault()
    add(files)
  }
  function onDragEnter(e: DragEvent) {
    if (!e.dataTransfer?.types.includes('Files')) return
    dragDepth++
    dragging.value = true
  }
  function onDragLeave() {
    dragDepth = Math.max(0, dragDepth - 1)
    if (!dragDepth) dragging.value = false
  }
  function onDrop(e: DragEvent) {
    e.preventDefault()
    dragDepth = 0
    dragging.value = false
    add(Array.from(e.dataTransfer?.files ?? []))
  }

  const failed = computed(() => items.value.some((x) => x.state === 'failed'))
  const uploading = computed(() => items.value.some((x) => x.state === 'uploading'))

  // 一个文件的一次上传；同一个文件同一时刻只有一次在飞。拿到的是列表里那一项（响应式代理），状态直接写在它身上。
  function send(id: string, sessionId: string): Promise<void> {
    const running = inflight.get(id)
    if (running) return running
    const x = listOf(sessionId).find((y) => y.id === id)
    // 没有本机文件的条目本来就在会话里，没有可传的。
    if (!x?.file) return Promise.resolve()
    x.state = 'uploading'
    const job = uploadSessionAttachment(sessionId, x.file)
      .then((up) => {
        x.uploaded = up
        x.forSession = sessionId
        x.state = 'ready'
      })
      .catch(() => {
        x.state = 'failed'
      })
      .finally(() => inflight.delete(id))
    inflight.set(id, job)
    return job
  }

  /** 把还没传的都传到会话的工作区；返回全部已传好的（按列表先后）。有失败的返回 null，失败的卡片已标红。 */
  async function uploadAll(sessionId: string): Promise<UploadedAttachment[] | null> {
    // 已经在传的等它传完；传好但传去了别的会话的，要重传。
    const list = listOf(sessionId)
    await Promise.all(list.filter((x) => inflight.has(x.id)).map((x) => inflight.get(x.id)))
    await Promise.all(list.filter((x) => !x.uploaded || x.forSession !== sessionId).map((x) => send(x.id, sessionId)))
    const done = listOf(sessionId)
    if (done.some((x) => x.state === 'failed')) return null
    return done.map((x) => x.uploaded!)
  }
  /** 会话尚未创建时，先暂存整个附件列表。 */
  async function stageAll(): Promise<string[] | null> {
    const ids = new Map<string, string>()
    for (;;) {
      const pending = items.value.filter((item) => !ids.has(item.id))
      if (!pending.length) return items.value.map((item) => ids.get(item.id)!)
      for (const item of pending) item.state = 'uploading'
      try {
        // 会话起来之前的新建页：条目都来自本机文件（撤回放回的已上传条目只出现在对话页）。
        const staged = await stageAttachments(pending.flatMap((item) => (item.file ? [item.file] : [])))
        if (staged.length !== pending.length) throw new Error('attachment_failed')
        pending.forEach((item, i) => { item.state = 'ready'; ids.set(item.id, staged[i]!.stagedId) })
      } catch {
        for (const item of pending) item.state = 'failed'
        return null
      }
    }
  }
  // 太长的话作为文件交给智能体：同一段话重发（送达失败后重试）不重复上传，传失败的不留缓存。
  const textUploads = new Map<string, Promise<UploadedAttachment>>()
  async function uploadText(sessionId: string, name: string, text: string): Promise<UploadedAttachment> {
    let up = textUploads.get(text)
    if (!up) {
      up = uploadSessionAttachment(sessionId, new File([text], name, { type: 'text/plain' }))
      textUploads.set(text, up)
    }
    try {
      return await up
    } catch (e) {
      textUploads.delete(text)
      throw e
    }
  }
  function retry(id: string) {
    const x = items.value.find((y) => y.id === id)
    if (!x || x.state !== 'failed') return
    const sid = opts.session?.()
    if (sid) void send(id, sid)
    else x.state = 'ready'
  }

  return { items, note, keepNote, dragging, failed, uploading, add, restore, remove, clear, retry, uploadAll, stageAll, uploadText, onPick, onPaste, onDragEnter, onDragLeave, onDrop }
}
