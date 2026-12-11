// 消息送达状态的纯逻辑：把服务端的送达记录翻成界面上的几种说法，并决定哪些记录还要画成气泡、哪些能取消。
// 记录里的 reason 是内部原因码，界面从不直接显示（按状态出话）。
import type { SessionDelivery } from '../api/session'
import { DELIVER_REASON_SHELL_RUNNING, type DeliveredOn } from '../wire/events'

export type DeliveryUi = 'sending' | 'queued_busy' | 'queued_draft' | 'queued_answer' | 'queued_terminal' | 'delivered' | 'failed' | 'canceled'

/** 等待中的几种说法（界面按它出话，reason 本身是内部码、不直接显示）。 */
const QUEUED_UI: readonly DeliveryUi[] = ['queued_busy', 'queued_draft', 'queued_answer', 'queued_terminal']

/** 服务端记录 + 本机才有的几个字段。 */
export interface DeliveryRecord extends SessionDelivery {
  /** 请求没到服务端（断网等）：气泡显示「没送到」，重试沿用同一个 deliveryId。 */
  localError?: boolean
  /** 点过取消。取消请求被接受不等于已取消，最终以记录的状态为准。 */
  cancelRequested?: boolean
  /** 这台电脑的接入程序太旧、收不到对话里的消息（服务端 delivery_unsupported）：更新后再发即可，不是笼统的「没送到」。 */
  needsUpdate?: boolean
  /** 取消后记录仍在排队：这条取消没成。 */
  cancelDenied?: boolean
  /** 取消请求到达时那条消息已经开始送达：来不及取消了。 */
  cancelLocked?: boolean
  /** 撤回时服务端说已经交到智能体手里、撤不回了（已写入的消息才会遇到）：气泡如实说「已经送到，撤不回了」，不再给撤回。 */
  withdrawTooLate?: boolean
  /** 这条是对哪条没送到的记录的重发（送达编号）：请求没到服务端时的重试要带上同一个，服务端才会让旧记录让位。 */
  replaces?: string
  /**
   * 收到了实时的 written 回执、还没从服务端读回这条记录：回执帧不带 writtenAt，分不出这是「写进输入框就算送达」的会话，
   * 还是「收到回应才算送达」的会话（DeepSeek）。读回之前照旧画着、照旧轮询，读回后以服务端记录为准。
   */
  writtenUnread?: boolean
}

/** 已送达的本机记录，过了这么久对话记录里还没出现它，就不再单独画气泡（记录里早已认下的由记录那条接手）。 */
const DELIVERED_BUBBLE_MS = 60_000

/** 命令已开始运行、记录里还没出现它：命令可能跑很久，气泡一直画到这么久（与 daemon 配对窗口一致）。 */
const SHELL_RUNNING_BUBBLE_MS = 60 * 60_000

/** 命令已开始运行（送达原因 shell_running，不是失败）。 */
export function isShellRunning(d: Pick<DeliveryRecord, 'outcome' | 'reason'>): boolean {
  return d.outcome === 'delivered' && d.reason === DELIVER_REASON_SHELL_RUNNING
}

/** 用户撤回的（daemon 报 canceled，relay 结案写 withdrawn）：不算没送到，对话里不再画它。 */
function isWithdrawnReason(reason?: string): boolean {
  return reason === 'canceled' || reason === 'cancelled' || reason === 'withdrawn'
}

export function deliveryUi(d: DeliveryRecord): DeliveryUi {
  if (d.returnedToStaged) return 'canceled'
  if (d.localError) return 'failed'
  if (isWithdrawnReason(d.reason)) return 'canceled'
  if (d.outcome === 'failed' || d.state === 'failed') return 'failed'
  if (d.outcome === 'queued_busy') return 'queued_busy'
  if (d.outcome === 'queued_draft') return 'queued_draft'
  if (d.outcome === 'waiting') {
    // 等待不是失败：按等的是什么说话。智能体还在启动（waiting_start）、回显对不上正在重来（waiting_busy）、
    // 或不认识的等待原因，都只是「正在送达」，不说排队、也不说接收不了输入。
    if (d.reason === 'waiting_draft') return 'queued_draft'
    if (d.reason === 'waiting_answer') return 'queued_answer'
    if (d.reason === 'waiting_terminal') return 'queued_terminal'
    return 'sending'
  }
  // 已写入输入框 / 没能在记录里确认：消息已经交给智能体，不再当作排队或失败。
  if (d.outcome === 'delivered' || d.outcome === 'written' || d.outcome === 'not_confirmed' || d.state === 'done') return 'delivered'
  return 'sending'
}

export function isQueued(d: DeliveryRecord): boolean {
  return QUEUED_UI.includes(deliveryUi(d))
}

/** 服务端已经给了原因、都还没写出去的几种等待：用户随时可以撤回。 */
const WITHDRAWABLE_WAIT_REASONS: readonly string[] = ['waiting_turn', 'waiting_turn_no_interject', 'waiting_previous']

/** 服务端给了原因、还没写出去的等待项（撤回提交后，它们没变成已取消之前都算「还在等」）。 */
export function isWithdrawableWait(d: DeliveryRecord): boolean {
  return d.outcome === 'waiting' && WITHDRAWABLE_WAIT_REASONS.includes(d.reason ?? '')
}

/** 未读（已交出、智能体还没读到）的消息：没读到之前随时可以撤回；没有计时，也不变色。 */
function isUnreadWithdrawable(d: DeliveryRecord): boolean {
  return deliveryUi(d) === 'sending' && !d.writtenUnread && !d.localError && !d.withdrawTooLate
}

/** 未读的消息点过撤回、结果还没出：记录没变成已撤回之前一直算「在等确认」。 */
export function isUnreadAwaitingWithdraw(d: DeliveryRecord): boolean {
  return deliveryUi(d) === 'sending' && !d.writtenUnread && !!d.cancelRequested
}

/** 已写入、等智能体回应的消息，写入满这么久还没回音，就给撤回入口（评审 M3：不能让一条消息卡着又没有出路）。 */
const WRITTEN_WITHDRAW_AFTER_MS = 5 * 60_000

/** 已写入（带写入时刻）、满 5 分钟仍没回音，且服务端还没说撤不回：可以撤回。时间从写入那一刻起算，不从发出起算。 */
export function isWrittenWithdrawable(d: DeliveryRecord, now: number): boolean {
  if (d.outcome !== 'written' || !d.writtenAt || d.withdrawTooLate || d.localError || d.cancelRequested) return false
  const at = Date.parse(d.writtenAt)
  return !Number.isNaN(at) && now - at >= WRITTEN_WITHDRAW_AFTER_MS
}

/** 已写入的消息点过撤回、结果还没出：记录没变成已撤回之前一直算「在等确认」，由发起撤回的那一边读几次后下结论。 */
export function isWrittenAwaitingWithdraw(d: DeliveryRecord): boolean {
  return d.outcome === 'written' && !!d.writtenAt && !!d.cancelRequested
}

/**
 * 能不能撤回：排队项、各种「还没写出去」的等待（等这一轮结束 / 等前一条）、正在送达的消息，
 * 以及写入满 5 分钟仍没回音的消息。已经点过撤回、还在等确认的不重复点。
 */
export function canWithdraw(d: DeliveryRecord, now: number): boolean {
  if (d.cancelRequested) return false
  if (isQueued(d) || isUnreadWithdrawable(d) || isWrittenWithdrawable(d, now)) return true
  return isWithdrawableWait(d)
}

/**
 * 能不能取消：只有「还没开始写入」的排队项可以。「正在送达」可能已经在写，取消不了；
 * 已经点过取消、还在等确认的也不重复点。
 */
export function canCancel(d: DeliveryRecord): boolean {
  return isQueued(d) && !d.cancelRequested
}

/** 还在路上的（没到终态）：用来决定要不要继续轮询。 */
function isOpen(d: DeliveryRecord): boolean {
  const ui = deliveryUi(d)
  return ui === 'sending' || QUEUED_UI.includes(ui)
}

/**
 * 要不要继续读服务端记录：还在路上的；收到 written 回执还没读回的；DeepSeek 已交给智能体、还在等它回应的
 * （回应的回执漏了也要靠读回追上，不能停在「已交给智能体」上）。
 */
export function needsReadback(d: DeliveryRecord, now: number, deliveredOn?: DeliveredOn): boolean {
  if (isOpen(d) || d.writtenUnread) return true
  // 还在智能体自己的排队里：回执帧漏了也要靠读回追上（配上记录后才会变成已送达）。
  if (d.outcome === 'written' && d.state !== 'failed' && isNativeQueuedReason(d.reason)) return true
  const dsh = responseDeliveryState(d, now, deliveredOn)
  return dsh === 'written' || dsh === 'written_long'
}

/** 已交给智能体超过这么久还没回应：气泡上提示「仍在处理，可以停止」（D1@4 SF6，只是显示，不改状态）。 */
const WRITTEN_LONG_MS = 10 * 60_000

/**
 * 「收到回应才算送达」的会话（智能体上报 deliveredOn=response；没上报时看记录带 writtenAt 或原因码 waiting_turn / uncertain）独有的几种状态；
 * 别的会话回 null，照旧走 deliveryUi。用户撤回（canceled）与本机没发出去仍按通用规则。
 */
export function responseDeliveryState(d: DeliveryRecord, now: number, deliveredOn?: DeliveredOn): 'waiting_turn' | 'written' | 'written_long' | 'uncertain' | null {
  // 能力说「写进记录就算送达」：这条路没有这几种状态。能力没上报（旧版 daemon）时才看记录本身带的事实。
  if (deliveredOn === 'record') return null
  if (d.localError || isWithdrawnReason(d.reason)) return null
  if (d.outcome === 'waiting' && d.reason === 'waiting_turn') return 'waiting_turn'
  if (d.outcome === 'not_confirmed' && d.reason === 'uncertain') return 'uncertain'
  if (d.outcome === 'written' && d.writtenAt) {
    const at = Date.parse(d.writtenAt)
    return !Number.isNaN(at) && now - at >= WRITTEN_LONG_MS ? 'written_long' : 'written'
  }
  return null
}

function ageMs(d: DeliveryRecord, now: number): number {
  const at = Date.parse(d.updatedAt)
  return Number.isNaN(at) ? 0 : now - at
}

/**
 * 本机发出、对话记录里还没出现的这一条，要不要先画成气泡：
 *   · 正在送达 / 排队 / 没送到：一直画，让人看到它在哪一步；
 *   · 已送达：记录里认下它以前先画着，过了一阵还没认下就不画了；
 *   · 已取消：不画。
 * 记录里已经认下的（用户消息带着同一个 deliveryId）由调用方先剔掉，不靠文本去猜。
 */
/** 停在智能体自己排队里、还没被收走（Claude 时撤回 = 排队里的全部退回待发送）。 */
export function isInNativeQueue(d: DeliveryRecord): boolean {
  return d.outcome === 'written' && d.state !== 'failed' && isNativeQueuedReason(d.reason) && !d.cancelRequested && !d.localError && !d.withdrawTooLate
}

/**
 * 强制送达（只有 Codex）时限内没让它停下：这条还在它的排队里（written，按排队显示并多一行提示）。
 */
export const FORCE_NOT_STOPPED_REASON = 'force_not_stopped'

/** 送达原因里「已进智能体自己的排队」那一族（与 Go 的 wire.IsNativeQueuedReason 同名同义，前端只在这里定义一次；chatModel 再导出）。send_now_unavailable 只为读旧行。 */
export function isNativeQueuedReason(reason: string | undefined): boolean {
  return reason === 'native_queued' || reason === 'send_now_unavailable' || reason === FORCE_NOT_STOPPED_REASON
}

export function showLocalBubble(d: DeliveryRecord, now: number, deliveredOn?: DeliveredOn): boolean {
  // 还在智能体自己的排队里的话（可能等一个很长的工具调用）：到记录里出现它之前一直画着，不按已送达的 60 秒收起。
  if (d.outcome === 'written' && d.state !== 'failed' && isNativeQueuedReason(d.reason)) return true
  // DeepSeek 的「已交给智能体、还没回应」与「可能已经发出」都还要人看着，不按已送达的 60 秒收起。
  if (responseDeliveryState(d, now, deliveredOn) || d.writtenUnread) return true
  const ui = deliveryUi(d)
  if (ui === 'canceled') return false
  // 失败记录的正文到期或因撤权没留：画出来只剩一行状态、点重试也发不出什么，不画。
  if (ui === 'failed' && !d.text && !d.attachments?.length) return false
  // 没能确认的话：服务端留着原文，用户要能一直看到它、再发或放回输入框，不按已送达的 60 秒收起（到对话记录认下它才由记录接手）。
  if (d.outcome === 'not_confirmed' && (d.text || d.attachments?.length)) return true
  if (isShellRunning(d)) return ageMs(d, now) <= SHELL_RUNNING_BUBBLE_MS
  if (ui === 'delivered') return ageMs(d, now) <= DELIVERED_BUBBLE_MS
  return true
}

export function queuedOf(records: readonly DeliveryRecord[]): DeliveryRecord[] {
  return records.filter(isQueued)
}

/**
 * 状态先后：数字大的更靠后。较晚的回执不会被较早的回包盖掉（202 回包里是受理那一刻的 pending，
 * 送达回执可能先到）。排队（queued）由 delivered + reason=queued 表示，排在没确认之后、已送达之前；
 * 失败是终态。
 */
export function deliveryRank(d: Pick<SessionDelivery, 'state' | 'outcome' | 'reason'>): number {
  if (d.state === 'failed' || d.outcome === 'failed') return 6
  if (d.outcome === 'delivered') return d.reason === 'queued' ? 4 : 5
  if (d.outcome === 'not_confirmed') return 3
  if (d.outcome === 'written') return 2
  if (d.outcome === 'waiting' || d.outcome === 'queued_busy' || d.outcome === 'queued_draft' || d.state === 'inflight') return 1
  return 0
}

/**
 * 把服务端记录合进本机记录：保留本机才有的字段。状态只往前走——服务端这一份比本机已有的还靠前才采用，
 * 否则状态字段保持本机的（其余字段仍取服务端的）。服务端对已有结果的消息一般不留正文（没送到的除外，
 * 撤权作废和系统唤醒的失败记录也不留）：此时保留本机的文字与附件，免得气泡只剩状态行。
 */
export function mergeServerRecord(local: DeliveryRecord | undefined, server: SessionDelivery): DeliveryRecord {
  const merged: DeliveryRecord = { ...local, ...server }
  if (local && !server.text) merged.text = local.text
  if (local?.attachments?.length && !server.attachments?.length) merged.attachments = local.attachments
  if (local && !local.localError && deliveryRank(local) > deliveryRank(server)) {
    merged.state = local.state
    merged.outcome = local.outcome
    merged.reason = local.reason
    merged.receipt = local.receipt
    merged.updatedAt = local.updatedAt
  }
  // 服务端已经有这条记录：不再是「没到服务端」。
  delete merged.localError
  // 服务端这一份已经到了 written 或更靠后：带不带 writtenAt 由它说了算，不再等读回。
  if (deliveryRank(server) >= deliveryRank({ state: 'done', outcome: 'written' })) delete merged.writtenUnread
  settleCancel(merged)
  return merged
}

/**
 * 点过取消之后看记录现在怎么样了：还在排队 = 还在等确认；已取消 = 成了；
 * 已经往终端写了（正在送达 / 已送达）= 来不及了，按钮置灰并说明。
 */
export function settleCancel(d: DeliveryRecord): void {
  if (!d.cancelRequested) return
  if (isQueued(d) || isWithdrawableWait(d) || isWrittenAwaitingWithdraw(d) || isUnreadAwaitingWithdraw(d)) return
  delete d.cancelRequested
  if (deliveryUi(d) !== 'canceled' && deliveryUi(d) !== 'failed') d.cancelLocked = true
}

/** 提示条里要列出的：排队的，加上取消来不及、还没送完的。 */
export function noticeRows(records: readonly DeliveryRecord[]): DeliveryRecord[] {
  return records.filter((d) => isQueued(d) || (d.cancelLocked && isOpen(d)))
}
