import { defineStore } from 'pinia'
import { reactive } from 'vue'
import { cancelMessage, discardMessage, QueueWithdrawRefusedError, WithdrawTooLateError, listMessages, sendMessage, forceQueue as forceQueueRequest, type DeliveryAttachment, type ForceQueueResult } from '../api/convApi'
import { DeliveryAlreadyResentError } from '../api/deliveryErrors'
import { absolutePathOf, uploadSessionAttachment } from '../api/attachments'
import { SessionMessageError, type SessionDelivery } from '../api/session'
import type { TermDelivered } from '../wire/events'
import { expandWireText, hasWireToken } from '../components/chat/mention/mentionText'
import { isCommandText } from '../util/shellCommand'
import { canWithdraw, isInNativeQueue, deliveryRank, deliveryUi, isQueued, isUnreadAwaitingWithdraw, isWithdrawableWait, isWrittenAwaitingWithdraw, needsReadback, mergeServerRecord, noticeRows, queuedOf, settleCancel, type DeliveryRecord, responseDeliveryState } from '../util/deliveryModel'

// 一个会话里「发出去的消息」的送达状态。
//   · 发送 → 先有一条「正在送达」的本机记录 → 服务端回执 / 送达回执帧 / 轮询把它推到 已送达 / 排队 / 没送到。
//   · 重试：请求没到服务端（结果未知）时沿用同一个 deliveryId——第一次其实已经到了、只是回包丢了，重试也只会送达一次；
//     服务端已经给出「没送到」的终态，重试就是一次新的发送，换新的 deliveryId（服务端对同一编号只会还回那条失败记录）。
//   · 取消只是「提交取消」：记录仍在排队就算没取消成，以服务端最终状态为准。
//   · 刷新后从服务端取回排队项；已送达的由对话里的用户消息接手。
const POLL_MS = 4000
const CANCEL_POLLS_MS = [800, 1600, 3200, 6400]

export const useDeliveriesStore = defineStore('deliveries', () => {
  const bySession = reactive<Record<string, DeliveryRecord[]>>({})
  const watchers = new Map<string, number>()
  const timers = new Map<string, ReturnType<typeof setInterval>>()
  // 服务端判了没送到、已由重试换成新编号的旧记录：之后取回列表时不再画回来（一句话一个气泡）。
  const superseded = new Set<string>()
  // 新建对话时随首条消息带上的图片 / 文件：首条是在对话还没起来时暂存、由服务端代为送进去的，
  // 没送到的那条记录里只有正文、没有附件。本机还留着原文件，重试就靠它们重新传给对话、随消息一起发（编号 = 起会话的请求编号）。
  const firstFiles = new Map<string, File[]>()
  const firstKey = (sessionId: string, deliveryId: string) => `${sessionId}\0${deliveryId}`
  function holdFirstFiles(sessionId: string, deliveryId: string, files: File[]) {
    if (files.length) firstFiles.set(firstKey(sessionId, deliveryId), files)
  }
  /** 本机留着的首条原文件（只读）：本地气泡在记录里还没有附件时用它画图片卡。 */
  function firstFilesOf(sessionId: string, deliveryId: string): File[] | undefined {
    return firstFiles.get(firstKey(sessionId, deliveryId))
  }

  function list(sessionId: string): DeliveryRecord[] {
    // 第一次访问时要把响应式代理读回来：`??=` 的值是刚塞进去的原始数组，往里追加不会通知任何监听。
    if (!bySession[sessionId]) bySession[sessionId] = []
    return bySession[sessionId]!
  }

  function find(sessionId: string, deliveryId: string): DeliveryRecord | undefined {
    return bySession[sessionId]?.find((d) => d.deliveryId === deliveryId)
  }

  function upsert(sessionId: string, rec: DeliveryRecord) {
    const arr = list(sessionId)
    const at = arr.findIndex((d) => d.deliveryId === rec.deliveryId)
    if (at >= 0) arr.splice(at, 1, rec)
    else arr.push(rec)
  }

  function applyServer(server: SessionDelivery) {
    if (superseded.has(`${server.sessionId}\0${server.deliveryId}`)) return
    const local = find(server.sessionId, server.deliveryId)
    upsert(server.sessionId, mergeServerRecord(local, server))
  }

  /** 发送回包里带着的送达记录：先记进本机（正文与附件之后即使服务端行不带，气泡也有得画）。 */
  function adopt(sessionId: string, server: SessionDelivery) {
    applyServer({ ...server, sessionId })
  }

  /** 发一条消息；sessionId 内第一次点发送时由调用方生成 deliveryId，重试沿用（正文与附件都不变）。 */
  async function send(sessionId: string, text: string, deliveryId: string, draftRev?: number, attachments?: DeliveryAttachment[], replaces?: string): Promise<boolean> {
    const now = new Date().toISOString()
    const existing = find(sessionId, deliveryId)
    if (existing) {
      existing.localError = false
      if (replaces) existing.replaces = replaces
    } else {
      upsert(sessionId, {
        sessionId,
        deliveryId,
        text: expandWireText(text),
        ...(hasWireToken(text) ? { mentionText: text } : {}),
        source: 'web',
        state: 'pending',
        outcome: '',
        attempts: 0,
        createdAt: now,
        updatedAt: now,
        draftRev,
        ...(attachments?.length ? { attachments } : {}),
        ...(replaces ? { replaces } : {}),
      })
    }
    try {
      applyServer(await sendMessage(sessionId, text, deliveryId, draftRev, attachments, replaces ?? find(sessionId, deliveryId)?.replaces))
      // 服务端受理的同一刻已让那条旧的失败记录让位：本机这边同步不再画它、也不能再点重试。
      if (replaces) supersede(sessionId, replaces)
      return true
    } catch (e) {
      // 同一条失败记录已经被另一次发送接走（另一个标签页 / 设备，或刚才的重试）：这句话已经在送，不能再送第二遍。
      // 本机这条新记录服务端没有，删掉；旧编号照常让位。对调用方来说结果等同于「已经发出」：不留气泡、输入框里放回的那份该清。
      if (e instanceof DeliveryAlreadyResentError && replaces) {
        const arr = list(sessionId)
        const at = arr.findIndex((d) => d.deliveryId === deliveryId)
        if (at >= 0) arr.splice(at, 1)
        superseded.add(`${sessionId}\0${deliveryId}`)
        supersede(sessionId, replaces)
        return true
      }
      const rec = find(sessionId, deliveryId)
      if (rec) {
        rec.localError = true
        // 电脑上的接入程序太旧：如实说「更新后即可收到」，每次重试按这次的结果重新判断。
        rec.needsUpdate = e instanceof SessionMessageError && e.code === 'delivery_unsupported'
      }
      return false
    }
  }

  /**
   * 重试一条没送到的消息。请求没到服务端（localError）：同一个 deliveryId、同一份正文，relay 幂等不会重复；
   * 服务端已经判了没送到：换新的 deliveryId 重新发一次，并带上 replaces=旧编号——服务端在受理的同一事务里让旧记录让位，
   * 刷新后也不会再冒出来；本机这边先把旧气泡收起，免得一句话两个气泡。没有正文（到期清掉的）可发的不重试。
   */
  async function retry(sessionId: string, deliveryId: string): Promise<boolean> {
    const rec = find(sessionId, deliveryId)
    if (!rec) return false
    // 命令类（!命令 / 斜杠形正文）没能确认：它可能已经执行，再发一次会再执行一遍；按钮已不出现，这里兜底不发。
    if (rec.outcome === 'not_confirmed' && rec.source === 'web' && isCommandText(rec.text)) return false
    const body = rec.mentionText ?? rec.text // 带提到的话重发时仍用发送时的形态，名字与高亮都不丢
    if (rec.localError || (deliveryUi(rec) !== 'failed' && rec.outcome !== 'not_confirmed')) return send(sessionId, body, rec.deliveryId, rec.draftRev, rec.attachments, rec.replaces)
    if (!rec.text && !rec.attachments?.length) return false
    let attachments = rec.attachments
    // 首条消息的附件没能送到这台电脑：记录里只有正文。用本机留着的原文件重新传给对话，随这次重发一起带上；
    // 本机已经没有原文件了（刷新过页面）就不重发——只发正文等于悄悄把图丢掉。
    if (rec.reason === 'attachment_failed' && !attachments?.length) {
      const files = firstFiles.get(firstKey(sessionId, deliveryId))
      if (!files?.length) return false
      try {
        attachments = await Promise.all(
          files.map(async (file): Promise<DeliveryAttachment> => {
            const up = await uploadSessionAttachment(sessionId, file)
            return { kind: file.type.startsWith('image/') ? 'image' : 'file', path: absolutePathOf(up), name: up.name, ...(file.type ? { mime: file.type } : {}), size: file.size }
          }),
        )
      } catch {
        return false // 传不上去：原记录原样留着，还能再点重试
      }
    }
    // 服务端已经判了没送到、或没能确认（原文保留着）：换新编号重发。
    const fresh = crypto.randomUUID()
    supersede(sessionId, deliveryId)
    const ok = await send(sessionId, body, fresh, undefined, attachments, deliveryId)
    if (ok) firstFiles.delete(firstKey(sessionId, deliveryId))
    return ok
  }

  /** 丢弃一条没送到的话：服务端清掉正文，本机不再画它。 */
  async function discard(sessionId: string, deliveryId: string): Promise<boolean> {
    try {
      await discardMessage(sessionId, deliveryId)
    } catch {
      return false
    }
    supersede(sessionId, deliveryId)
    return true
  }

  /** 让一条记录让位：同一句话已经由另一个编号重发，这条之后不再画、也不再能重试。 */
  function supersede(sessionId: string, deliveryId: string) {
    superseded.add(`${sessionId}\0${deliveryId}`)
    const arr = list(sessionId)
    const at = arr.findIndex((d) => d.deliveryId === deliveryId)
    if (at >= 0) arr.splice(at, 1)
  }

  async function load(sessionId: string) {
    let page
    try {
      page = await listMessages(sessionId)
    } catch {
      return // 取不到就保留现状，下一轮再取
    }
    const seen = new Set<string>()
    for (const item of page.items) {
      seen.add(item.deliveryId)
      applyServer(item)
    }
    // 服务端已经没有的记录不必留（取消成功的也在这里消失）；本机才有的失败项和刚发出、回包还没到的要留着。
    const arr = list(sessionId)
    for (let i = arr.length - 1; i >= 0; i--) {
      const d = arr[i]
      if (!seen.has(d.deliveryId) && !d.localError && d.state !== 'pending') arr.splice(i, 1)
    }
  }

  /** 送达回执（term.delivered）。回执可能比 202 回包先到，也可能乱序：较早的状态不覆盖较晚的。 */
  function applyDelivered(p: TermDelivered) {
    const rec = find(p.sessionId, p.deliveryId)
    if (!rec) {
      // 别处发的（比如另一台设备）：取一次完整列表。
      void load(p.sessionId)
      return
    }
    const state: DeliveryRecord['state'] =
      p.outcome === 'delivered' || p.outcome === 'written' || p.outcome === 'not_confirmed' ? 'done' : p.outcome === 'failed' ? 'failed' : 'inflight'
    const next = { state, outcome: p.outcome as DeliveryRecord['outcome'], reason: p.reason }
    if (!rec.localError && deliveryRank(next) < deliveryRank(rec)) return
    rec.outcome = next.outcome
    rec.reason = p.reason
    rec.receipt = p.receipt
    if (p.returnedToStaged) rec.returnedToStaged = true
    rec.state = state
    rec.updatedAt = new Date().toISOString()
    rec.localError = false
    settleCancel(rec)
    // 回执帧不带 writtenAt：DeepSeek 的「已交给智能体、等回应」只有服务端记录里才看得出来。马上读回一次，
    // 读到之前也一直轮询（needsReadback），不拿本机收到回执的时刻充当服务端时间。
    if (p.outcome === 'written' && !rec.writtenAt) {
      rec.writtenUnread = true
      void load(p.sessionId)
    }
    // 最终回执（已送达、失败、已撤回）过了上面的先后检查，就是这条的结论：不必再等读回，停止轮询，
    // 气泡按这一态原有的规则收起。旧回执到不了这里，不会把它重新打开。
    if (p.outcome === 'delivered' || deliveryUi(rec) === 'failed' || deliveryUi(rec) === 'canceled') delete rec.writtenUnread
  }

  /**
   * 取消 / 撤回一条还没送到智能体手里的消息。结果以读回的服务端记录为准：
   *   · withdrawn：读回该条已撤回（或服务端已没有这条）——调用方可以把正文与附件放回输入框；
   *   · too_late：服务端明说来不及（409），或读回它已经送到；
   *   · denied：请求没被接受，或读了几次它仍在原处；
   *   · skipped：这条现在不能撤回，什么也没发。
   */
  /**
   * 撤回一条消息。停在 Claude 自己排队里的那种：排队里的全部退回待发送（用户 2026-11-07 定），回 returned，
   * 调用方不往输入框里放任何东西（话在待发送里）；没成时回 refused 与原因码，排队留在原处。
   */
  async function cancel(sessionId: string, deliveryId: string): Promise<'withdrawn' | 'returned' | 'too_late' | 'denied' | 'skipped' | { refused: string }> {
    const rec = find(sessionId, deliveryId)
    // DeepSeek 的「等这一轮结束后发送」也还没写出去，能撤回（与提问卡的撤回同一条撤回）。
    if (!rec || !(canWithdraw(rec, Date.now()) || isInNativeQueue(rec) || responseDeliveryState(rec, Date.now()) === 'waiting_turn')) return 'skipped'
    rec.cancelRequested = true
    rec.cancelDenied = false
    let out: { returnedToStaged?: number } | undefined
    try {
      out = await cancelMessage(sessionId, deliveryId)
    } catch (e) {
      rec.cancelRequested = false
      // 服务端明说已经交到智能体手里：气泡改说「已经送到，撤不回了」，不再给撤回，也不当成一次普通的失败。
      if (e instanceof WithdrawTooLateError) {
        rec.withdrawTooLate = true
        return 'too_late'
      }
      if (e instanceof QueueWithdrawRefusedError) return { refused: e.code }
      rec.cancelDenied = true
      return 'denied'
    }
    if (out?.returnedToStaged !== undefined) {
      rec.cancelRequested = false
      await load(sessionId)
      return 'returned'
    }
    // 提交成功不等于取消成功：隔一会儿读几次最终状态。
    const open = (d: DeliveryRecord) => isQueued(d) || isWithdrawableWait(d) || isWrittenAwaitingWithdraw(d) || isUnreadAwaitingWithdraw(d)
    for (const wait of CANCEL_POLLS_MS) {
      await new Promise((r) => setTimeout(r, wait))
      await load(sessionId)
      const cur = find(sessionId, deliveryId)
      if (!cur || deliveryUi(cur) === 'canceled') return 'withdrawn'
      if (!open(cur)) return 'too_late'
    }
    const cur = find(sessionId, deliveryId)
    if (!cur) return 'withdrawn'
    if (deliveryUi(cur) === 'canceled') return 'withdrawn'
    if (isQueued(cur) || isWithdrawableWait(cur) || isUnreadAwaitingWithdraw(cur)) {
      cur.cancelRequested = false
      cur.cancelDenied = true
      return 'denied'
    }
    if (isWrittenAwaitingWithdraw(cur)) {
      // 读了几次它仍是「已写入」：已经交到智能体手里，如实说撤不回了。
      cur.cancelRequested = false
      cur.withdrawTooLate = true
    }
    return 'too_late'
  }

  /**
   * 强制送达（对话级，不是某一条）：触发终端强制送达（Claude 使用立即发送键），智能体收下后马上处理它排队里的消息。每次点击生成一个幂等键；
   * 只有请求没到服务端（网络失败）时才用原键重试一次。送达记录不在这里改——记录照常由原生配对改成已送达。
   */
  async function forceQueue(sessionId: string): Promise<ForceQueueResult> {
    const key = crypto.randomUUID()
    try {
      return await forceQueueRequest(sessionId, key)
    } catch {
      try {
        return await forceQueueRequest(sessionId, key)
      } catch {
        return { ok: false, code: 'network' }
      }
    }
  }

  function tick(sessionId: string) {
    const now = Date.now()
    if (list(sessionId).some((d) => needsReadback(d, now))) void load(sessionId)
  }

  /** 视图挂载时开始关注某会话：先取一次排队项，之后有未完成的就定期读（回执帧漏了也能追上）。返回释放函数。 */
  function track(sessionId: string): () => void {
    watchers.set(sessionId, (watchers.get(sessionId) ?? 0) + 1)
    void load(sessionId)
    if (!timers.has(sessionId)) timers.set(sessionId, setInterval(() => tick(sessionId), POLL_MS))
    let released = false
    return () => {
      if (released) return
      released = true
      const n = (watchers.get(sessionId) ?? 1) - 1
      if (n > 0) {
        watchers.set(sessionId, n)
        return
      }
      watchers.delete(sessionId)
      const t = timers.get(sessionId)
      if (t) clearInterval(t)
      timers.delete(sessionId)
    }
  }

  function queued(sessionId: string): DeliveryRecord[] {
    return queuedOf(bySession[sessionId] ?? [])
  }

  /** 提示条里的行（排队的 + 取消来不及的）。 */
  function waiting(sessionId: string): DeliveryRecord[] {
    return noticeRows(bySession[sessionId] ?? [])
  }

  return { bySession, list, find, adopt, send, retry, holdFirstFiles, firstFilesOf, discard, supersede, load, cancel, forceQueue, applyDelivered, track, queued, waiting }
})
