// 对话页：统一对话消息在网页侧的展示形态，以及只做展示的纯函数。
// 数据由智能体自己的对话记录投影而来（daemon 下发的 ConvItem，见 util/chatModel.ts 的转换）；这里不读屏幕、不猜配对。

import type { ConvBodyRef, ConvEmbed, ConvQuestion, ConvReply, ConvSenderClass, ConvShell, ConvSubtask, NoticeRef } from '../../wire/events'
import { reuseBy } from '../../util/keepIdentity'

/** 云鸢在模型连接断了之后自动续上时送入的话（送达来源 auto_continue）：不是用户写的，页面上标成「云鸢自动续上」。 */
export const AUTO_CONTINUE = 'auto_continue'

/** 菜单编号以它开头的确认卡由授权钩子作答（与 wire.ConvPermissionMenuPrefix 同值）。 */
export const CONV_PERMISSION_MENU_PREFIX = 'conv:hook:'

export type ActionKind = 'command' | 'read' | 'edit' | 'write' | 'delete' | 'search' | 'image' | 'web' | 'mcp' | 'agent' | 'todo' | 'other'
export type ActionStatus = 'running' | 'done' | 'failed' | 'rejected' | 'interrupted' | 'unknown'
/** done + endReason = 这一轮没做成（会话仍可用）；ended = 进程没了、这一轮没有收尾。 */
export type TurnState = 'running' | 'done' | 'interrupted' | 'ended'
export type DeliveryState =
  /** 已交出、智能体还没读到（含钩子待取）：说「未读」，可撤回；没有超时、不变色。 */
  | 'unread'
  | 'delivered'
  | 'queued'
  | 'waiting_answer'
  | 'waiting_draft'
  | 'waiting_terminal'
  /** 对话还在启动：消息已收下，启动好了自动送出（relay 的 waiting_start）。 */
  | 'waiting_start'
  | 'not_confirmed'
  | 'failed'
  /** 这台电脑的接入程序太旧、收不到：更新后即可收到，并给更新入口。 */
  | 'needs_update'
  /** 以下四种只出现在「收到回应才算送达」的会话（DeepSeek）里。等这一轮结束后发送（可撤回）。 */
  | 'waiting_turn'
  /** 已交给智能体，等它回应。 */
  | 'written'
  /** 已交给智能体超过 10 分钟仍没回应：给「停止这一轮」。只是提示，不改状态。 */
  | 'written_long'
  /** 可能已经发出，没能确认：给「再发一次」。 */
  | 'uncertain'
  /** 这个智能体不能中途插话（或这台电脑还不支持）：这一轮结束后发送，可撤回。 */
  | 'waiting_turn_no_interject'
  /** 前一条还没送达：等它送达后再发，可撤回。 */
  | 'waiting_previous'
  /** 已进智能体自己的消息排队（原生事实，由送达回执 written/native_queued 给出）：什么时候送达看 queuedUntil。 */
  | 'native_queued'
  /** 撤回被告知来不及了：消息已经交到智能体手里，如实说「已经送到，撤不回了」。 */
  | 'written_locked'

export interface ChatAttachment {
  kind: 'image' | 'file'
  path: string
  name: string
  mime?: string
  size?: number
  /** 图片没能作为图片交给智能体、改成了文件。 */
  deliveredAs?: 'image' | 'as_file'
  /** 文件格式（util/fileFormat.ts 的表）；投影没给就按文件名补。 */
  format?: string
  /** 预览地址：发送者本页还留着本地文件时用对象地址；否则按路径向会话所在那台电脑取。 */
  url?: string
}

interface Base {
  id: string
  seq: number
  turn: number
  /** 这一条发生的时刻（毫秒）。本机发出的消息按它插进对话，不统一排到最后。 */
  at?: number
}
export type ChatEntry =
  | (Base & { kind: 'turn'; state: TurnState; startedAt?: number; endedAt?: number; durationMs?: number; model?: string; effort?: string; /** 非正常收尾的原因码；model_error = 因模型侧报错停下。 */ endReason?: string; /** 这一轮正在压缩上下文时，压缩开始的时刻（毫秒）；没有压缩就缺省。 */ compactingSince?: number })
  | (Base & {
      kind: 'user'
      text: string
      attachments: ChatAttachment[]
      source: 'kite' | 'terminal'
      sender: { kind: 'user' | 'session' | 'system'; name: string; role?: 'host' | 'member' | 'session'; class?: ConvSenderClass | typeof AUTO_CONTINUE }
      delivery?: DeliveryState
      /** 没送到时的原因码（rejected / timeout / not_sent / invalid…），按码查文案，界面不出现码本身。 */
      deliveryReason?: string
      /** 进了智能体自己的排队时：tool = 下一次工具调用或这一轮结束时送达；turn_end = 这一轮结束后送达。 */
      queuedUntil?: 'tool' | 'turn_end'
      /** 已写入满 5 分钟仍没回音：给撤回入口（和 written / written_long 的状态行并存）。 */
      writtenWithdrawable?: boolean
      /** 这条消息的送达编号；还没进记录的本机发送（正在送达 / 没送到）靠它重试。 */
      deliveryId?: string
      /** 没能确认、原文与附件还留着：气泡给「再发一次」「放回输入框」。 */
      keptForResend?: boolean
      /** 含 @ 提到电脑的占位的原文；气泡里的高亮只从它来，不在正文里按名字回找。没有就照 text 显示。 */
      mentionText?: string
      /** 用户在对话里运行的命令：记录里认出来的那一条（命令、状态、输出）。有它就画命令块，不画文字气泡。 */
      shell?: ConvShell
      /** 本机刚发出、还没进记录的命令（对话支持命令、正文是单行 `!命令`）：只画命令行，状态由送达状态说。 */
      shellCommand?: string
      /** 这条通知背后的编号（对话、会话、待决项…）：正文只写结论，编号在这里，页面上画成可点的小标签。用户本人的气泡没有。 */
      refs?: NoticeRef[]
    })
  | (Base & { kind: 'text'; text: string; embeds?: ConvEmbed[] })
  | (Base & { kind: 'thinking'; text?: string; hidden: boolean })
  | (Base & {
      kind: 'action'
      tool: string
      actionKind: ActionKind
      summary: { command?: string; desc?: string; path?: string; pattern?: string; url?: string; server?: string; tool?: string }
      status: ActionStatus
      /** 正在等你批准的动作：卡就是它此刻的样子，不再画成「执行中」。 */
      awaitingApproval?: boolean
      result?: { preview: string; isError: boolean; exitCode?: number; ref?: ConvBodyRef }
      /** diffable：智能体自己的编辑记录里有这一次改动的完整内容（Edit 前后文本 / Write 全文 / MultiEdit / apply_patch），
       *  点文件名能看「这一次编辑」；记录里只剩路径或被截断时为 false，文件名不可点，不估算、不拼凑。 */
      change?: { path: string; op: 'create' | 'modify' | 'delete'; added?: number; removed?: number; diffable?: boolean }
      /** 一个动作里有几处改动时拆成几条，各自带着取差异要用的「动作编号 + 第几处」。 */
      edit?: { actionId: string; index: number; ref?: ConvBodyRef }
      /** 派出的子智能体（actionKind=agent 才有）：画成子任务卡，不进普通动作组，也不进「在跑」那一行。 */
      subtask?: ConvSubtask
    })
  | (Base & {
      kind: 'waiting'
      waitKind: 'approval' | 'choice' | 'question'
      prompt: string
      /** 工具确认卡的工具名；detail 是它的参数。 */
      tool?: string
      detail?: string
      /** 接入端对这次确认的风险判断；'high' 是有风险提醒。 */
      risk?: string
      options: { index: number; label: string; hint?: string }[]
      /** 多选题：勾选后一起提交。 */
      multi?: boolean
      /** ended：会话或这一轮结束时这题还没有回答（中性结论，不是「已取消」）。 */
      state: 'open' | 'answered' | 'withdrawn' | 'ended'
      answer?: string
      /** 答这张卡时要带上的编号（提问卡就是 waitId）。 */
      menuId?: string
      /** 一次问几道题：按题作答，答完一起交。 */
      questions?: ConvQuestion[]
      /** 认得出在等人、但这里答不了。 */
      terminalOnly?: boolean
      /** 还开着时停在哪一步（见 wire 的 ConvItem.phase）。 */
      phase?: 'loading' | 'driving' | 'stopped' | 'left'
      answeredVia?: 'card' | 'terminal' | 'agent' | 'message'
      /** 这张卡现在还能走原生作答（native），还是原生面板已不在、作答会作为消息发过去（message）；缺省按 native。 */
      answerBy?: 'native' | 'message'
      /** 卡被收起的原因码：user_moved_on = 你之后自己发了别的消息。 */
      closeReason?: string
      /** 不挡输入的提问；最新一次答复的送达（见 wire ConvReply）。 */
      waitQueued?: boolean
      reply?: ConvReply
    })
  | (Base & { kind: 'note'; noteKind: 'compacted' | 'model_changed' | 'resumed' })
  /** 对话中途换了模型：这一轮起用的模型与深度（取自这一轮自己报的，原样取值；显示时才转成可读名）。
   *  换了模式时 model 为空、permissionMode 是已取好叫法的模式名。 */
  | (Base & { kind: 'switched'; model: string; effort?: string; permissionMode?: string })

export type ActionEntry = Extract<ChatEntry, { kind: 'action' }>

// 一行要显示的东西：连续同类动作合并成一组（相邻、同 kind、中间没有任何别的条目——正文与过程说明都会把它们分开）。
// 在跑的动作不进任何一组：单独成一行（至多一行，按最近开始的那个定文字），做完那一刻才并入紧挨着的同类已完成行。
export type ChatRow =
  | { type: 'entry'; key: string; entry: ChatEntry }
  | { type: 'actions'; key: string; kind: ActionKind; server?: string; actions: ActionEntry[]; halted?: boolean }
  /** 每个子任务各占一行（action 带 subtask），位置在派出它的那条动作处；点开是弹窗，正文里不展开。 */
  | { type: 'subtask'; key: string; action: ActionEntry }
  | { type: 'running'; key: string; kind: ActionKind; command: boolean; actions: ActionEntry[] }
  | { type: 'thought'; key: string; entry: Extract<ChatEntry, { kind: 'thinking' }> }

export function groupKey(a: ActionEntry): string {
  if (a.actionKind === 'mcp') return `mcp:${a.summary.server ?? ''}`
  // 「其它」工具按工具名分组：行上要写出是哪个工具，不同工具不能并成一行。
  if (a.actionKind === 'other') return `other:${a.tool}`
  return a.actionKind
}

export function chatRows(entries: ChatEntry[]): ChatRow[] {
  const rows: ChatRow[] = []
  // 一轮的 turn 条目在记录里排在这一轮开头；结束标记要画在这一轮最后一条之后，所以先压住、换轮或到末尾时再放出。
  let pendingEnd: Extract<ChatEntry, { kind: 'turn' }> | null = null
  const flushEnd = () => {
    if (pendingEnd) rows.push({ type: 'entry', key: `end:${pendingEnd.id}`, entry: pendingEnd })
    pendingEnd = null
  }
  for (const e of entries) {
    if (pendingEnd && e.turn !== pendingEnd.turn) flushEnd()
    if (e.kind === 'turn') {
      if (e.state !== 'running') pendingEnd = e
      continue
    }
    const last = rows[rows.length - 1]
    if (e.kind === 'thinking') {
      // 与终端可见性一致：有正文且没被隐藏的思考，按原位置成为一段说明；看不见的（被隐藏 / 没正文）不显示，
      // 也不拆开前后的命令组。说明本身会把它前后的命令组分开，命令组不跨说明合并。
      if (!e.hidden && e.text?.trim()) rows.push({ type: 'thought', key: `th:${e.id}`, entry: e })
      continue
    }
    if (e.kind === 'action' && e.subtask) {
      // 子任务的现状以它自己的记录为准：外层「派出」动作做完不算它做完（S1），所以不论外层动作在不在跑都画成子任务行。
      // 每个子任务各占一行，相邻的也不合并。
      rows.push({ type: 'subtask', key: `st:${e.id}`, action: e })
      continue
    }
    if (e.kind === 'action' && e.status === 'running') {
      // 等你批准的动作不画成在跑：等待卡就是它此刻的样子。批准后 daemon 以同一编号重发（不再带标记），才进在跑行。
      if (e.awaitingApproval) continue
      // 同时有几个在跑也只留一行：把前面那一行的动作带过来，行落在最近开始的这个动作的位置上。
      const at = rows.findIndex((r) => r.type === 'running')
      const before = at >= 0 ? (rows.splice(at, 1)[0] as Extract<ChatRow, { type: 'running' }>).actions : []
      rows.push({ type: 'running', key: 'running', kind: e.actionKind, command: e.actionKind === 'command', actions: [...before, e] })
      continue
    }
    if (e.kind === 'action') {
      if (last?.type === 'actions' && groupKey(last.actions[0]!) === groupKey(e)) {
        last.actions.push(e)
        continue
      }
      rows.push({ type: 'actions', key: `ac:${e.id}`, kind: e.actionKind, server: e.summary.server, actions: [e] })
      continue
    }
    rows.push({ type: 'entry', key: e.id, entry: e })
  }
  flushEnd()
  markHalted(rows, entries)
  return rows
}

// 行对象身份（I2）：按 key 与上一次对齐，type / entry / action / actions 逐项 / kind / server / command / halted / leaving 全部相同的，
// 返回上一次的同一个行对象；全部复用且长度、顺序不变时返回上一次的数组本身。halted 在比较之前由 chatRows 算完。
function sameRow(a: ChatRow, b: ChatRow): boolean {
  const x = a as unknown as Record<string, unknown>
  const y = b as unknown as Record<string, unknown>
  const keys = Object.keys(x)
  if (keys.length !== Object.keys(y).length) return false
  for (const k of keys) {
    const p = x[k]
    const q = y[k]
    if (p === q) continue
    if (k === 'actions' && Array.isArray(p) && Array.isArray(q) && p.length === q.length && p.every((v, i) => v === q[i])) continue
    return false
  }
  return true
}

export function stableRows(prev: ReadonlyMap<string, ChatRow>, fresh: ChatRow[]): { rows: ChatRow[]; byKey: Map<string, ChatRow> } {
  const kept = reuseBy(prev, fresh, (r) => r.key, sameRow)
  return { rows: kept.list, byKey: kept.byKey }
}

// 「这一组动作没成功、这一轮就此停下」：整组都没成功（失败 / 被拒绝）、后面再没有这一轮的内容，且这一轮已经结束。
// 只有这种情形才需要用户留意；智能体一轮里有个别调用没成功、随后自己换路是常态，不算。
function markHalted(rows: ChatRow[], entries: ChatEntry[]) {
  const ended = new Map<number, boolean>()
  for (const e of entries) if (e.kind === 'turn') ended.set(e.turn, e.state !== 'running')
  rows.forEach((r, i) => {
    if (r.type !== 'actions') return
    const next = rows[i + 1]
    const last = !next || (next.type === 'entry' && next.entry.kind === 'turn')
    if (last && ended.get(r.actions[0]!.turn) && r.actions.every((a) => a.status === 'failed' || a.status === 'rejected')) r.halted = true
  })
}

// 变更卡展示 Git 工作区相对于会话开始时的改动。由该电脑上的
// daemon 读出来（git diff --numstat + 未跟踪文件），不从对话记录里累加——命令行里 sed、git apply、脚本改的文件同样算进来。
// 不是 git 仓库、基线超过上限、读取超时：state = unavailable，整张卡不显示，不给估算数。
export interface WorkdirFile {
  path: string
  status: 'added' | 'modified' | 'deleted'
  /** 增删行数；两项都缺省 = 不知道（见 lineCounts） */
  added?: number
  removed?: number
  /** 不是文本（图片、压缩包…）：只列出来，没有逐行对比。 */
  binary?: boolean
}
export type WorkdirChanges =
  | {
      state: 'ok'
      /** 对比的那个文件夹（会话的工作目录）与它所在的电脑：文件可在卡上预览 / 下载，走文件页同一套根目录校验。 */
      machineId: string
      root: string
      files: WorkdirFile[]
      /** 这段时间里同一个文件夹还有别的会话在跑：卡上如实说一句「含这个目录里其它来源的改动」。 */
      foreign: boolean
    }
  | { state: 'unavailable' }

/**
 * 增删行数（XKW6 追加 3）：原生记录没给行数时两项都缺省，界面只写文件名、不写 +0 / −0；明确为 0 才写 0。
 * 只缺一项按 0 算（发送方把 0 省略掉的那种）。
 */
export function lineCounts(x: { added?: number; removed?: number } | null | undefined): { added: number; removed: number } | null {
  if (!x || (x.added === undefined && x.removed === undefined)) return null
  return { added: x.added ?? 0, removed: x.removed ?? 0 }
}

/** 一组改动的合计：有一项不知道行数（二进制文件不算）就不给合计，免得把不全的数当成总数；一项都没有也不给。 */
export function sumLineCounts(items: readonly ({ added?: number; removed?: number; binary?: boolean } | null | undefined)[]): { added: number; removed: number } | null {
  let added = 0
  let removed = 0
  let known = 0
  for (const x of items) {
    if (!x) continue
    const c = lineCounts(x)
    if (!c) {
      if (x.binary) continue
      return null
    }
    added += c.added
    removed += c.removed
    known++
  }
  return known ? { added, removed } : null
}

export function workdirTotals(files: WorkdirFile[]): { added: number; removed: number } | null {
  return files.length ? sumLineCounts(files) : { added: 0, removed: 0 }
}

// 浮卡的「来源」：只列用到的集成（集成调用在记录里一条不漏）；网页不列——命令行里的 curl 记录里看不到，列了就是半真半假。
export function integrationSources(entries: ChatEntry[]): string[] {
  const out = new Set<string>()
  for (const e of entries) if (e.kind === 'action' && e.actionKind === 'mcp' && e.summary.server) out.add(e.summary.server)
  return [...out]
}

/** 会话所在那台电脑上的一个文件：交给文件预览与下载用（电脑、允许访问的根目录、根下的相对路径）。 */
export interface FileLocation {
  machineId: string
  root: string
  relPath: string
  name: string
}

export function baseName(p: string): string {
  const i = p.lastIndexOf('/')
  return i >= 0 ? p.slice(i + 1) : p
}

// 时长的两种写法由调用方从文案表里传进来（「{m} 分 {s} 秒」/「{s} 秒」）。
export function formatDuration(ms: number, tpl: { min: string; sec: string }): string {
  const s = Math.max(1, Math.round(ms / 1000))
  const m = Math.floor(s / 60)
  const fill = (t: string) => t.replace('{m}', String(m)).replace('{s}', String(s % 60))
  return m ? fill(tpl.min) : fill(tpl.sec)
}

/** 缺密钥这一轮的下一步：能填写 / 更换就给按钮；这台电脑上云鸢填不了（blocked）就只说一句去哪里填。 */
export interface KeyFill {
  /** 这条下一步对着哪一家智能体（文案里的名字取它的显示名）。 */
  agent?: string
  action: 'setup' | 'replace' | null
  blocked: boolean
  /** 这台电脑已经有一把绑定的密钥（只是这次没取到 / 不能用），下一步是等重试或更换，不是新填。缺省按没有算。 */
  bound?: boolean
  /** 这台电脑是「一键使用」开法的云电脑：没有密钥可填，这一类失败统一说托管服务没连上模型。 */
  hosted?: boolean
}
