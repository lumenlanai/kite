// 本地调试（mock）用的忙时暂存服务：照 relay 的状态表（internal/stagedq）演示同一套规矩——
// 带版本的改动、编辑租约、合并 / 撤销、轮结束逐条送、停止后不自动送、会话结束标「没送到」。
// 只在 dev + mock 下通过动态 import 进来，生产构建里整块摇树掉。
// ?stagedDemo=<3|6|20|held|ended|merged|editing|elsewhere|full>：进页面就带着这样一份列表（输入框里再发的话照常进列表）。
// ?stagedBusy=<0|1>：把「对方在不在跑一轮」钉死（不给就跟着演示对话走）；?stagedSendNow=0：这家一轮里收不了新消息（DeepSeek 的样子）。
// i18n-allow-block: 只在 dev 的 mock 分支存在的演示数据，生产构建会摇掉；样例正文是演示内容
import { locale } from '../i18n'
import { expandWireText } from '../components/chat/mention/mentionText'
import { STAGED_MAX, type StagedItem, type StagedList, type StagedMode } from '../wire/events'
import type { StagedOp, StagedResult } from './stagedApi'

interface Model {
  rev: number
  mode: StagedMode
  owed: boolean
  items: StagedItem[]
  undo?: { merged: string; before: StagedItem[] }
  sent: Set<string>
  voided: Set<string>
  turns: Set<string>
}
const models = new Map<string, Model>()
let sink: ((l: StagedList) => void) | null = null
export function setMockStagedSink(next: ((l: StagedList) => void) | null): void {
  sink = next
}

const SAMPLES = {
  zh: [
    '先把登录页的错误提示改成人话',
    '顺手把 README 里的安装步骤也更新一下，现在的命令已经不对了',
    '这个函数的单元测试补一下',
    '等你做完这一步，帮我看看 CI 为什么红',
    '把上面那个报错贴给我看看，我想确认是不是同一个问题。如果是的话，直接修，不用再问我。',
    '别忘了提交前跑一遍 lint',
    '对了，分支名用 fix/login-copy',
    '再确认一下深色主题下按钮的对比度',
    '日志里那条警告也一并处理掉',
    '最后帮我写一段 PR 描述，说清楚改了什么、怎么验证的',
  ],
  en: [
    'First, turn the login page errors into plain language',
    'While you are there, update the install steps in the README, the current commands are out of date',
    'Add a unit test for this function',
    'When you finish this step, take a look at why CI is red',
    'Paste the error above so I can check whether it is the same problem. If it is, just fix it, no need to ask me again.',
    'Do not forget to run lint before committing',
    'By the way, name the branch fix/login-copy',
    'Double-check the button contrast in the dark theme',
    'Handle the warning in the log while you are at it',
    'Finally, write a PR description that says what changed and how it was verified',
  ],
}

// 页面地址里的演示参数在路由整理地址之后就读不到了：模块一加载就取下来（与 mockChat 的场景参数同一个做法）。
const DEMO = new URLSearchParams(location.search).get('stagedDemo') ?? ''
const PINNED_BUSY = new URLSearchParams(location.search).get('stagedBusy')
const SEND_NOW = new URLSearchParams(location.search).get('stagedSendNow') !== '0'
// 没钉死时，「忙不忙」跟着演示对话里有没有正在跑的一轮（relay 取自会话阶段，网页不看对话记录）。
let busyProbe: ((sid: string) => boolean) | null = null
async function ensureBusyProbe(): Promise<void> {
  busyProbe ??= (await import('./mockChat')).mockIsBusy
}
let demoOverride: string | null = null

function seed(spec: string): Model {
  const words = SAMPLES[locale.value] ?? SAMPLES.zh
  const n = /^\d+$/.test(spec) ? Number(spec) : spec === 'full' ? STAGED_MAX : 4
  const now = Date.now()
  const items: StagedItem[] = Array.from({ length: Math.min(n, STAGED_MAX) }, (_, i) => ({
    id: `mock:staged:${i + 1}`,
    text: i < words.length ? words[i]! : `${words[i % words.length]!} (${Math.floor(i / words.length) + 1})`,
    at: now - (n - i) * 40_000,
  }))
  if (items[1]) items[1].attachments = [{ path: '/home/demo/notes/README.md', name: 'README.md', size: 2048 }]
  if (items[2]) items[2].attachments = [{ path: '/home/demo/notes/a.png', name: 'a.png', mime: 'image/png' }, { path: '/home/demo/notes/b.log', name: 'b.log' }]
  if (items[3]) Object.assign(items[3], { from: 's_nav_l2', fromName: locale.value === 'en' ? 'Docs helper' : '文档助手', fromRole: 'worker' })
  if (spec === 'editing' && items[0]) Object.assign(items[0], { editing: true, leaseUntil: now + 60_000 })
  if (spec === 'elsewhere' && items[1]) Object.assign(items[1], { editing: true, leaseUntil: now + 60_000 })
  const m: Model = { rev: 1, mode: spec === 'held' ? 'held' : spec === 'ended' ? 'ended' : 'auto', owed: false, items, sent: new Set(), voided: new Set(), turns: new Set() }
  if (spec === 'merged' && items.length >= 4) {
    const before = items.map((x) => ({ ...x }))
    const merged: StagedItem = { id: 'mock:staged:merged', text: `${items[0]!.text}\n\n${items[1]!.text}`, at: items[0]!.at, attachments: items[1]!.attachments }
    m.items = [merged, ...items.slice(2)]
    m.voided = new Set([items[0]!.id, items[1]!.id])
    m.undo = { merged: merged.id, before }
  }
  return m
}

function modelOf(sid: string): Model {
  let m = models.get(sid)
  if (!m) {
    const spec = demoOverride ?? DEMO
    models.set(sid, (m = spec ? seed(spec) : { rev: 0, mode: 'auto', owed: false, items: [], sent: new Set(), voided: new Set(), turns: new Set() }))
  }
  return m
}

// 与 relay 一致：每一条都带 expandMentions（网页发的占位都当提到）与最终送达的正文 displayText。
const served = (x: StagedItem): StagedItem => ({ ...x, expandMentions: x.expandMentions ?? true, displayText: x.expandMentions === false ? x.text : expandWireText(x.text) })

function view(sid: string, m: Model): StagedList {
  return {
    sessionId: sid,
    rev: m.rev,
    mode: m.mode,
    ...(m.owed ? { owed: true } : {}),
    items: m.items.map(served),
    ...(m.undo ? { undoMerged: m.undo.merged } : {}),
    max: STAGED_MAX,
    busy: PINNED_BUSY !== null ? PINNED_BUSY === '1' : (busyProbe?.(sid) ?? false),
    sendNow: SEND_NOW,
  }
}
const ok = (sid: string, m: Model, result: 'staged' | 'ok' = 'ok'): StagedResult => ({ ok: true, result, list: view(sid, m) })
const no = (sid: string, m: Model, reason: Extract<StagedResult, { ok: false }>['reason']): StagedResult => ({ ok: false, reason, list: view(sid, m) })
function bump(sid: string, m: Model, keepUndo = false) {
  m.rev++
  if (!keepUndo) delete m.undo
  sink?.(view(sid, m))
}

/** 先看版本，再看这一条还在不在、是不是已经送出 / 作废了。 */
function find(m: Model, rev: number, id: string, op: string): { i: number } | { reason: 'stale' | 'ended' | 'sent' | 'void' | 'missing' } {
  if (rev !== m.rev) return { reason: 'stale' }
  // 会话结束后条目只读，唯独删除仍然收（看完复制完可以清掉）。
  if (m.mode === 'ended' && op !== 'remove') return { reason: 'ended' }
  if (m.sent.has(id)) return { reason: 'sent' }
  if (m.voided.has(id)) return { reason: 'void' }
  const i = m.items.findIndex((x) => x.id === id)
  return i < 0 ? { reason: 'missing' } : { i }
}

async function deliver(sid: string, it: StagedItem): Promise<void> {
  const { mockSend } = await import('./mockChat')
  await mockSend(sid, it.text, it.id, undefined, it.attachments?.map((a) => ({ kind: a.mime?.startsWith('image/') ? 'image' : 'file', path: a.path, name: a.name ?? a.path, mime: a.mime, size: a.size })), undefined, it.at)
}

export async function mockStagedGet(sid: string): Promise<StagedResult> {
  await ensureBusyProbe()
  return ok(sid, modelOf(sid))
}

export async function mockStagedPost(sid: string, body: { id: string; text: string; attachments?: StagedItem['attachments'] }, rev?: number): Promise<StagedResult> {
  await ensureBusyProbe()
  const m = modelOf(sid)
  const { mockIsBusy } = await import('./mockChat')
  if (PINNED_BUSY !== null ? PINNED_BUSY !== '1' : !mockIsBusy(sid)) {
    await deliver(sid, { id: body.id, text: body.text, at: Date.now(), attachments: body.attachments })
    const { mockList } = await import('./mockChat')
    const delivery = (await mockList(sid)).items.find((d) => d.deliveryId === body.id)
    return delivery ? { ok: true, result: 'sent', delivery } : no(sid, m, 'unavailable')
  }
  if (rev !== undefined && rev !== m.rev) return no(sid, m, 'stale')
  if (m.mode === 'ended') return no(sid, m, 'ended')
  if (!body.text.trim() && !body.attachments?.length) return no(sid, m, 'empty')
  if (m.sent.has(body.id) || m.items.some((x) => x.id === body.id)) return ok(sid, m, 'staged')
  if (m.items.length >= STAGED_MAX) return no(sid, m, 'full')
  m.items.push({ id: body.id, text: body.text, at: Date.now(), ...(body.attachments?.length ? { attachments: body.attachments } : {}) })
  bump(sid, m)
  return ok(sid, m, 'staged')
}

function mergeOf(m: Model, ids: string[], newId: string): { item: StagedItem } | { reason: 'too_few' | 'sent' | 'void' | 'missing' | 'editing' } {
  for (const id of ids) {
    if (m.sent.has(id)) return { reason: 'sent' }
    if (m.voided.has(id)) return { reason: 'void' }
    if (!m.items.some((x) => x.id === id)) return { reason: 'missing' }
  }
  const picked = m.items.filter((x) => ids.includes(x.id))
  if (picked.length < 2) return { reason: 'too_few' }
  if (picked.some((x) => x.editing)) return { reason: 'editing' }
  const seen = new Set<string>()
  const attachments = picked.flatMap((x) => x.attachments ?? []).filter((a) => !seen.has(a.path) && !!seen.add(a.path))
  return {
    item: {
      id: newId,
      text: picked.map((x) => x.text.trim()).filter(Boolean).join('\n\n'),
      at: Math.min(...picked.map((x) => x.at)),
      ...(attachments.length ? { attachments } : {}),
    },
  }
}

export async function mockStagedOp(sid: string, op: StagedOp, rev: number, arg: { id?: string; text?: string; ids?: string[]; newId?: string; preview?: boolean }): Promise<StagedResult> {
  await ensureBusyProbe()
  const m = modelOf(sid)
  const id = arg.id ?? ''
  if (op === 'lease') {
    const it = m.items.find((x) => x.id === id)
    if (!it) return no(sid, m, 'missing')
    if (!it.editing) return no(sid, m, 'missing')
    it.leaseUntil = Date.now() + 60_000
    return ok(sid, m)
  }
  if (op === 'removeAll') {
    if (rev !== m.rev) return no(sid, m, 'stale')
    m.items = []
    m.owed = false
    bump(sid, m)
    return ok(sid, m)
  }
  if (op === 'resume') {
    if (rev !== m.rev) return no(sid, m, 'stale')
    if (m.mode !== 'held') return no(sid, m, 'not_held')
    m.mode = 'auto'
    bump(sid, m)
    return ok(sid, m)
  }
  if (op === 'merge') {
    if (rev !== m.rev) return no(sid, m, 'stale')
    if (m.mode === 'ended') return no(sid, m, 'ended')
    const r = mergeOf(m, arg.ids ?? [], arg.newId ?? 'mock:merged')
    if ('reason' in r) return no(sid, m, r.reason)
    if (arg.preview) return { ok: true, result: 'preview', preview: served(r.item), list: view(sid, m) }
    const before = m.items.map((x) => ({ ...x }))
    const first = m.items.find((x) => (arg.ids ?? []).includes(x.id))!.id
    m.items = m.items.flatMap((x) => (x.id === first ? [r.item] : (arg.ids ?? []).includes(x.id) ? [] : [x]))
    for (const x of before) if ((arg.ids ?? []).includes(x.id)) m.voided.add(x.id)
    m.undo = { merged: r.item.id, before }
    bump(sid, m, true)
    return ok(sid, m)
  }
  if (op === 'undoMerge') {
    if (rev !== m.rev) return no(sid, m, 'stale')
    const u = m.undo
    if (!u || !m.items.some((x) => x.id === u.merged)) return no(sid, m, 'missing')
    for (const x of u.before) m.voided.delete(x.id)
    m.voided.add(u.merged)
    m.items = u.before
    bump(sid, m)
    return ok(sid, m)
  }
  const f = find(m, rev, id, op)
  if ('reason' in f) return no(sid, m, f.reason)
  const it = m.items[f.i]!
  switch (op) {
    case 'edit':
      m.items[f.i] = { ...it, editing: true, leaseUntil: Date.now() + 60_000 }
      bump(sid, m)
      return ok(sid, m)
    case 'save': {
      const text = arg.text ?? ''
      if (!text.trim() && !it.attachments?.length) return no(sid, m, 'empty')
      return finishEdit(sid, m, f.i, { text })
    }
    case 'cancel':
      return finishEdit(sid, m, f.i, {})
    case 'remove':
      m.items.splice(f.i, 1)
      bump(sid, m)
      return ok(sid, m)
    case 'send':
      if (it.editing) return no(sid, m, 'editing')
      m.items.splice(f.i, 1)
      m.sent.add(it.id)
      bump(sid, m)
      await deliver(sid, it)
      return ok(sid, m)
    default:
      return no(sid, m, 'unavailable')
  }
}

/** 保存或取消编辑：欠着的那一次送出（轮结束时队首在编辑）在这里补上，送的仍是队首。 */
async function finishEdit(sid: string, m: Model, i: number, patch: Partial<StagedItem>): Promise<StagedResult> {
  m.items[i] = { ...m.items[i]!, ...patch }
  delete m.items[i]!.editing
  delete m.items[i]!.leaseUntil
  const head = m.items[0]
  if (m.owed && m.mode === 'auto' && head && !head.editing) {
    m.items.shift()
    m.sent.add(head.id)
    m.owed = false
    bump(sid, m)
    await deliver(sid, head)
    return ok(sid, m)
  }
  bump(sid, m)
  return ok(sid, m)
}

/** 一轮结束：同一个结束信号只算一次；自动送出时从队首取一条，队首正在编辑就不送，记一笔欠着。 */
export function mockStagedOnTurnEnd(sid: string, turnKey: string): void {
  const m = modelOf(sid)
  if (m.turns.has(turnKey)) return
  m.turns.add(turnKey)
  const head = m.items[0]
  if (m.mode !== 'auto' || !head) return
  if (head.editing) {
    m.owed = true
    bump(sid, m, true)
    return
  }
  m.items.shift()
  m.sent.add(head.id)
  bump(sid, m, true)
  void deliver(sid, head)
}

/** 撤回 Claude 排队：撤下来的各句按原先后放回队首，停在「暂停逐条送出」（与 relay 的 stagedq.ReturnQueued 一致）。 */
export function mockStagedReturnQueued(sid: string, items: { text: string; attachments?: StagedItem['attachments'] }[]): void {
  const m = modelOf(sid)
  if (m.mode === 'ended' || !items.length) return
  const head = items.map((x) => ({ id: `ret-${Math.random().toString(36).slice(2, 10)}`, text: x.text, attachments: x.attachments, expandMentions: false, at: Date.now() }))
  m.items = [...head, ...m.items]
  m.mode = 'held'
  m.owed = false
  bump(sid, m)
}

/** 用户按了停止：留着，不自动送。 */
export function mockStagedOnStop(sid: string): void {
  const m = modelOf(sid)
  if (m.mode !== 'auto') return
  m.mode = 'held'
  m.owed = false
  bump(sid, m, true)
}

export function resetMockStagedForTest(demo: string | null = null): void {
  models.clear()
  busyProbe = null
  sink = null
  demoOverride = demo
}
// i18n-allow-block-end
