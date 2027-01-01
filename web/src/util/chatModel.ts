// 对话页的数据转换：daemon 下发的统一消息（ConvItem）→ 页面画的 ChatEntry，
// 再把「已经发出、记录里还没出现」的本机送达记录补成气泡。只做转换，不读屏幕、不按文本猜配对：
// 一条用户消息和它的送达记录靠 deliveryId 对上，对上以后页面上只有一个气泡。
import type { ActionKind, ChatAttachment, ChatEntry, DeliveryState, TurnState } from '../components/chat/chatTypes'
import { AUTO_CONTINUE, baseName } from '../components/chat/chatTypes'
import type { DeliveryAttachment } from '../api/convApi'
import type { DeliveryRecord } from './deliveryModel'
import type { DeliveredOn } from '../wire/events'
import { DELIVER_REASON_START_UNCONFIRMED, DELIVER_REASON_WAITING_TOOL } from '../wire/events'
import { FORCE_NOT_STOPPED_REASON, deliveryUi, isNativeQueuedReason, isShellRunning, isWrittenWithdrawable, responseDeliveryState, showLocalBubble } from './deliveryModel'
import type { ConvAttachment, ConvItem, ConvLive } from '../wire/events'
import { legacySentClass } from '../components/chat/chatNoticeText'
import { fileFormatOf } from './fileFormat'
import { shellCommandText, slashCommandHead } from './shellCommand'

/** 本页还留着发送时的本地文件：按文件在那台电脑上的位置给出能直接显示的预览地址。其余的卡片只画类型图标与文件名。 */
export type PreviewOf = (path: string) => string | undefined


/** 本机发出的消息排在所有记录之后；留足位置，免得和真实 seq 撞。 */
export const LOCAL_SEQ_BASE = Number.MAX_SAFE_INTEGER - 1_000_000

function attachmentOf(a: ConvAttachment, previewOf?: PreviewOf): ChatAttachment {
  const name = a.name || baseName(a.path)
  return {
    kind: a.kind === 'image' ? 'image' : 'file',
    path: a.path,
    name,
    mime: a.mime,
    size: a.size,
    deliveredAs: a.deliveredAs === 'as_file' ? 'as_file' : a.deliveredAs === 'image' ? 'image' : undefined,
    format: a.format || fileFormatOf(name),
    url: previewOf?.(a.path),
  }
}

/** 一个动作拆成几条：有几处改动（Codex 一次补丁改了几个文件）就拆几条，各自可以单独看「这一次编辑」。 */
function actionEntries(it: ConvItem, turn: number): ChatEntry[] {
  const base = {
    kind: 'action' as const,
    seq: it.seq,
    turn,
    tool: it.tool ?? '',
    actionKind: it.actionKind ?? 'other',
    status: (it.state as Extract<ChatEntry, { kind: 'action' }>['status']) ?? 'unknown',
    awaitingApproval: it.awaitingApproval || undefined,
    subtask: it.subtask,
    result: it.result ? { preview: it.result.preview ?? '', isError: !!it.result.isError, exitCode: it.result.exitCode, ...(it.result.ref ? { ref: it.result.ref } : {}) } : undefined,
  }
  const summary = { ...(it.summary ?? {}) }
  if (it.image?.path) summary.path = it.image.path
  const changes = it.changes ?? []
  // 显示类按这一处改动定：删除 → 删除了；命令改的文件 → 创建了 / 编辑了（命令原文仍在 summary.command，行下面写小字）。
  const kindOf = (op: 'create' | 'modify' | 'delete' | undefined): ActionKind => {
    if (op === 'delete') return 'delete'
    if (it.actionKind === 'command' && op) return op === 'create' ? 'write' : 'edit'
    return base.actionKind
  }
  if (changes.length <= 1 && (it.actionKind === 'edit' || it.actionKind === 'write' || !changes.length)) {
    const c = changes[0]
    if (c) summary.path = c.path
    return [
      {
        ...base,
        actionKind: kindOf(c?.op),
        id: it.id,
        summary,
        change: c ? { path: c.path, op: c.op, added: c.added, removed: c.removed, diffable: c.diffable } : undefined,
        edit: c ? { actionId: it.id, index: 0, ...(c.ref ? { ref: c.ref } : {}) } : undefined,
      },
    ]
  }
  return changes.map((c, index) => ({
    ...base,
    actionKind: kindOf(c.op),
    id: `${it.id}#${index}`,
    summary: { ...summary, path: c.path },
    change: { path: c.path, op: c.op, added: c.added, removed: c.removed, diffable: c.diffable },
    edit: { actionId: it.id, index, ...(c.ref ? { ref: c.ref } : {}) },
  }))
}

type WaitingEntry = Extract<ChatEntry, { kind: 'waiting' }>
// 等你的卡。提问（question）一律由 ChatQuestionCard 画：题面只来自智能体自己的结构化提问（questions）；
// 认出了在等你、却还没拿到题面（phase=loading）的，照样占住位置说在等你。
function waitingEntry(it: ConvItem, turn: number): WaitingEntry {
  const state = it.state === 'answered' || it.state === 'withdrawn' || it.state === 'ended' ? it.state : 'open'
  const e: WaitingEntry = {
    kind: 'waiting',
    id: it.id,
    seq: it.seq,
    turn,
    waitKind: it.waitKind ?? 'question',
    prompt: it.prompt ?? '',
    detail: it.detail,
    ...(it.tool ? { tool: it.tool } : {}),
    ...(it.risk ? { risk: it.risk } : {}),
    // 答这张卡要靠菜单编号；没有就当没认出选项，页面如实说要在极客模式里回答。
    options: it.menuId ? (it.options ?? []).map((o) => ({ index: o.index, label: o.label, hint: o.hint })) : [],
    multi: it.multi || undefined,
    state,
    answer: it.answer,
    answeredVia: it.answeredVia,
    answerBy: it.answerBy,
    closeReason: it.closeReason,
    menuId: it.menuId,
    questions: it.questions,
    terminalOnly: it.terminalOnly || undefined,
    phase: it.phase,
    ...(it.waitQueued ? { waitQueued: true } : {}),
    ...(it.reply ? { reply: it.reply } : {}),
  }
  // 认出了在等你、却没有题面（也不是还在读取）：带上文字，卡上说要到极客模式里回答，不显示成「正在工作」。
  if (e.waitKind === 'question' && !e.questions?.length && e.phase !== 'loading') {
    e.terminalOnly = true
    e.questions = e.prompt ? [{ header: '', text: e.prompt, options: [] }] : []
  }
  return e
}

function deliveryStateOf(d: DeliveryRecord, now = Date.now(), deliveredOn?: DeliveredOn): DeliveryState {
  const dsh = responseDeliveryState(d, now, deliveredOn)
  if (dsh && d.withdrawTooLate && (dsh === 'written' || dsh === 'written_long')) return 'written_locked'
  if (dsh) return dsh
  const ui = deliveryUi(d)
  // 正在送达的消息撤回时服务端说已经送到了：如实说撤不回，不再给撤回。
  if (ui === 'sending' && d.withdrawTooLate) return 'written_locked'
  if (d.needsUpdate && ui === 'failed') return 'needs_update'
  // 忙时「立即发送」并入了本轮：写进输入框、进了智能体自己的排队（written/native_queued），出队即已送达。
  if (ui !== 'failed' && ui !== 'canceled' && d.outcome === 'written' && isNativeQueuedReason(d.reason)) return 'native_queued'
  if (ui === 'failed' || ui === 'canceled') return 'failed'
  // 斜杠命令已经写入终端但尚未回显时，用副行表示已发送。
  if (d.outcome === 'written' && slashCommandHead(d.text) !== null) return 'written'
  // 已进智能体自己的排队（这一轮结束后处理）：模型里仍记 queued，不报成没确认；界面上不为它单独写一行字。
  if (d.receipt === 'queued' || (d.receipt === undefined && d.outcome === 'delivered' && d.reason === 'queued')) return 'queued'
  // 写了但没能在记录里确认（reason 是 pair_timeout 等）：如实说没确认，不报成已送达；迟到的配对会把它改成已送达。
  if (d.outcome === 'not_confirmed') return 'not_confirmed'
  const why = d.reason ?? ''
  if (why === 'waiting_answer' || why === 'waiting_draft' || why === 'waiting_terminal') return why
  // 已交给智能体、等它读到（钩子待取）：和还没给原因的等待一样只说「未读」，放在服务端给了原因的等待之前。
  if (d.outcome === 'waiting' && why === DELIVER_REASON_WAITING_TOOL) return 'unread'
  // 服务端给了原因的等待，各有各的说法；没给原因的才是「未读」。
  if (d.outcome === 'waiting') {
    if (why === 'waiting_turn') return 'waiting_turn'
    if (why === 'waiting_turn_no_interject') return 'waiting_turn_no_interject'
    if (why === 'waiting_previous') return 'waiting_previous'
    // 对话还在启动：消息已经收下，不是「正在送达」更不是没送到。
    if (why === 'waiting_start') return 'waiting_start'
  }
  if (ui === 'queued_draft') return 'waiting_draft'
  if (ui === 'queued_busy') return 'queued'
  if (ui === 'delivered') return 'delivered'
  return 'unread'
}

/** 这一轮正在压缩上下文的开始时刻（毫秒）；没在压缩或时刻读不出来就是 undefined。 */
function compactingSinceOf(it: { compacting?: { since: string } | null }): number | undefined {
  const at = it.compacting ? Date.parse(it.compacting.since) : NaN
  return Number.isFinite(at) ? at : undefined
}

/**
 * 统一消息 → 页面条目。turn 条目的 id 换成按出现先后的序号，页面按序号把同一轮的东西归在一起。
 * live：记录里还没有的进行中工具，追加在它所属那一轮的末尾（那一轮还在跑才有），与正式动作走同一套行规则。
 * 同一个编号在任何一个 rev 下只会在正式层或进行中层之一（daemon 同帧保证），这里不去重。
 */
export function chatEntriesOf(items: readonly ConvItem[], previewOf?: PreviewOf, live?: ConvLive | null): ChatEntry[] {
  const turnNo = new Map<string, number>()
  let last = 0
  let prevModel = ''
  const out: ChatEntry[] = []
  for (const it of items) {
    if (it.kind === 'turn') {
      turnNo.set(it.id, ++last)
      out.push({
        kind: 'turn',
        id: it.id,
        seq: it.seq,
        turn: last,
        at: it.startedAt ?? it.at,
        state: (it.state as TurnState) ?? 'running',
        startedAt: it.startedAt,
        endedAt: it.endedAt,
        durationMs: it.durationMs,
        model: it.model,
        effort: it.effort,
        ...(it.endReason ? { endReason: it.endReason } : {}),
        ...(compactingSinceOf(it) ? { compactingSince: compactingSinceOf(it) } : {}),
      })
      // 这一轮用的模型和上一轮不同（对话中途换过）：紧跟在这一轮开头画一条分隔线。只看各轮自己报的模型，不靠推测。
      if (it.model && prevModel && it.model !== prevModel) {
        out.push({ kind: 'switched', id: `sw:${it.id}`, seq: it.seq, turn: last, at: it.startedAt ?? it.at, model: it.model, effort: it.effort })
      }
      if (it.model) prevModel = it.model
      continue
    }
    const turn = (it.turn ? turnNo.get(it.turn) : undefined) ?? last
    const from = out.length
    switch (it.kind) {
      case 'user':
        out.push({
          kind: 'user',
          id: it.id,
          seq: it.seq,
          turn,
          text: it.text ?? '',
          attachments: (it.attachments ?? []).map((a) => attachmentOf(a, previewOf)),
          source: it.source === 'terminal' ? 'terminal' : 'kite',
          sender: senderOf(it),
          delivery: it.queued ? 'queued' : 'delivered',
          deliveryId: it.deliveryId,
          ...(it.mentionText ? { mentionText: it.mentionText } : {}),
          ...(it.refs?.length ? { refs: it.refs } : {}),
          ...(it.shell ? { shell: it.shell } : {}),
        })
        break
      case 'text':
        out.push({ kind: 'text', id: it.id, seq: it.seq, turn, text: it.text ?? '', ...(it.embeds?.length ? { embeds: it.embeds } : {}) })
        break
      case 'thinking':
        out.push({ kind: 'thinking', id: it.id, seq: it.seq, turn, text: it.text, hidden: !!it.hidden })
        break
      case 'action':
        out.push(...actionEntries(it, turn))
        break
      case 'waiting':
        out.push(waitingEntry(it, turn))
        break
      case 'note':
        out.push({ kind: 'note', id: it.id, seq: it.seq, turn, noteKind: it.noteKind ?? 'compacted' })
        break
    }
    for (let k = from; k < out.length; k++) out[k]!.at = it.at
  }
  if (live?.actions.length) appendLive(out, turnNo, live)
  return out
}

function appendLive(out: ChatEntry[], turnNo: ReadonlyMap<string, number>, live: ConvLive) {
  const turn = turnNo.get(live.turnId)
  if (turn === undefined) return
  const owner = out.find((e) => e.kind === 'turn' && e.turn === turn)
  if (owner?.kind !== 'turn' || owner.state !== 'running') return
  let seq = out.reduce((m, e) => (e.seq > m ? e.seq : m), 0)
  for (const it of live.actions) {
    if (it.kind !== 'action') continue
    const from = out.length
    out.push(...actionEntries({ ...it, seq: ++seq }, turn))
    for (let k = from; k < out.length; k++) out[k]!.at = it.startedAt ?? it.at
  }
}

/** 最后一轮是否还在跑。 */
export function runningTurnOf(entries: readonly ChatEntry[]): Extract<ChatEntry, { kind: 'turn' }> | undefined {
  for (let i = entries.length - 1; i >= 0; i--) {
    const e = entries[i]!
    if (e.kind === 'turn') return e.state === 'running' ? e : undefined
  }
  return undefined
}

function localAttachment(a: DeliveryAttachment, previewOf?: PreviewOf): ChatAttachment {
  return { kind: a.kind, path: a.path, name: a.name || baseName(a.path), mime: a.mime, size: a.size, url: previewOf?.(a.path) }
}

type UserSender = Extract<ChatEntry, { kind: 'user' }>['sender']

/**
 * 用户条目的发送者：云鸢送的话（类别在送入的那一刻由服务端给出，经配对账本落盘）画成「云鸢送的话」，不是用户气泡。
 * 旧数据兜底：升级前留下的记录没有类别，只认两句云鸢自己写的固定开头（见 legacySentClass），且只对
 * 终端来源或会话来源的条目认——用户在网页上亲手发的话不会被它改样子。
 */
function senderOf(it: ConvItem): UserSender {
  const s = it.sender
  if (s?.kind === 'system') return { kind: 'system', name: s.name ?? '', role: s.role, class: s.class ?? 'notice' }
  const kind = s?.kind === 'session' ? 'session' : 'user'
  if (kind === 'session' || it.source === 'terminal') {
    const legacy = legacySentClass(it.text ?? '')
    if (legacy) return { kind: 'system', name: '', class: legacy }
  }
  return { kind, name: s?.name ?? '', role: s?.role }
}

const ASK_REPLY = 'ask_reply'

/** 本机送达记录（还没进对话记录的）的发送者：来源决定，不看正文。 */
function senderOfRecord(r: DeliveryRecord): UserSender {
  // 排队中的作答（用户对提问的答复）仍是用户自己的话，不标成「另一个对话发来」。
  if (r.source === 'web' || r.source === ASK_REPLY) return { kind: 'user', name: '', role: undefined }
  if (r.source === 'member_notice') return { kind: 'system', name: '', class: 'notice' }
  if (r.source === 'resume') return { kind: 'system', name: '', class: 'resume' }
  if (r.source === AUTO_CONTINUE) return { kind: 'system', name: '', class: AUTO_CONTINUE }
  return { kind: 'session', name: r.fromName ?? '', role: r.fromRole }
}

/** 本机发出的话在支持命令的对话里是单行 `!命令`（来源是用户本人）：只画命令行，其余照常（状态由送达状态说，不伪造「正在运行」）。 */
function localShell(record: DeliveryRecord, shellReady: boolean): { shellCommand?: string } {
  if (!shellReady || record.source !== 'web') return {}
  const command = shellCommandText(record.text)
  return command === null ? {} : { shellCommand: command }
}

/**
 * 记录里已经认下的送达（用户条目带着同一个 deliveryId）不再画第二次；其余本机发出的按它交出的时刻（sentAt，旧行没有就用 createdAt）
 * 插进对话：正在送达 / 排队 / 没送到都画出来，让人看到它在哪一步（哪些要画见 showLocalBubble）。
 * 没送到的气泡留在它发出的位置，不会随着对话往下长而挂到最新回复的后面；比所有条目都晚的才排在最后。
 */
export function withLocalDeliveries(entries: ChatEntry[], records: readonly DeliveryRecord[], now: number, previewOf?: PreviewOf, deliveredOn?: DeliveredOn, shellReady = false): ChatEntry[] {
  const paired = new Set<string>()
  const byId = new Map(records.map((r) => [r.deliveryId, r]))
  // 不改入参：要改的条目写副本，其余原样（I1：派生函数不修改入参，身份才能按内容复用）。
  const out = entries.slice()
  for (let k = 0; k < out.length; k++) {
    const e = out[k]!
    if (e.kind !== 'user' || !e.deliveryId) continue
    paired.add(e.deliveryId)
    const rec = byId.get(e.deliveryId)
    const patch: Partial<Extract<ChatEntry, { kind: 'user' }>> = {}
    // 对话记录里这条送入的话只带「云鸢送的」，分不出是不是自动续上；来源以配对的送达记录为准，不按正文猜；无论记录里记的发送者是谁，都不冒充用户。
    if (rec?.source === AUTO_CONTINUE) patch.sender = { kind: 'system', name: '', class: AUTO_CONTINUE }
    // Claude 的原生记录保留入队标识。匹配到已送达回执后，同一条气泡显示已读。
    if (e.delivery === 'queued' && rec?.receipt === 'delivered') patch.delivery = 'delivered'
    // 送达记录说这一轮没处理成，气泡显示失败。
    if (rec && deliveryUi(rec) === 'failed') {
      const failed = deliveryStateOf(rec, now, deliveredOn)
      if (failed === 'failed' || failed === 'needs_update') {
        patch.delivery = failed
        if (rec.reason) patch.deliveryReason = rec.reason
        if (e.text || e.attachments.length) patch.keptForResend = true
      }
    }
    if (Object.keys(patch).length) out[k] = { ...e, ...patch }
  }
  const lastTurn = [...entries].reverse().find((e) => e.kind === 'turn')
  const last = entries[entries.length - 1]
  // 排在最后的本机消息归到正在跑的这一轮；没有在跑的，算新的一轮。
  const tailTurn = lastTurn ? (lastTurn.kind === 'turn' && lastTurn.state === 'running' ? lastTurn.turn : lastTurn.turn + 1) : (last?.turn ?? 0) + 1
  const shown = records
    .filter((r) => !paired.has(r.deliveryId) && showLocalBubble(r, now, deliveredOn))
    .map((r) => ({ r, at: Date.parse(r.sentAt ?? r.createdAt) }))
    // 同一时刻的两条按送达编号定序，刷新或换设备前后顺序一致。
    .sort((a, b) => (Number.isNaN(a.at) || Number.isNaN(b.at) ? 0 : a.at - b.at || (a.r.deliveryId < b.r.deliveryId ? -1 : 1)))
  let i = 0
  for (const { r: record, at } of shown) {
    // 第一条比它晚的条目之前就是它的位置；时刻读不出来、或没有更晚的条目，就排在最后。
    const next = Number.isNaN(at) ? -1 : out.findIndex((e) => e.at !== undefined && e.at > at)
    const turn = next < 0 ? tailTurn : (out[next - 1]?.turn ?? out[next]!.turn)
    const entry: ChatEntry = {
      kind: 'user',
      id: `local:${record.deliveryId}`,
      seq: LOCAL_SEQ_BASE + i++,
      turn,
      at: Number.isNaN(at) ? undefined : at,
      text: record.text,
      attachments: (record.attachments ?? []).map((a) => localAttachment(a, previewOf)),
      source: 'kite',
      sender: senderOfRecord(record),
      delivery: deliveryStateOf(record, now, deliveredOn),
      ...(record.reason && (record.state === 'failed' || record.outcome === 'failed' || record.reason === FORCE_NOT_STOPPED_REASON || record.reason === DELIVER_REASON_WAITING_TOOL || record.reason === DELIVER_REASON_START_UNCONFIRMED || isShellRunning(record)) ? { deliveryReason: record.reason } : {}),
      ...(record.queuedUntil && isNativeQueuedReason(record.reason) ? { queuedUntil: record.queuedUntil } : {}),
      deliveryId: record.deliveryId,
      ...(isWrittenWithdrawable(record, now) ? { writtenWithdrawable: true } : {}),
      ...(deliveryStateOf(record, now, deliveredOn) === 'not_confirmed' && (record.text || record.attachments?.length) ? { keptForResend: true } : {}),
      ...(record.mentionText ? { mentionText: record.mentionText } : {}),
      ...localShell(record, shellReady),
    }
    if (next < 0) out.push(entry)
    else out.splice(next, 0, entry)
  }
  return out
}
