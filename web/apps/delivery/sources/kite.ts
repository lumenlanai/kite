// 云鸢：应用自己的设置、关联的对话与文件、请云鸢打开原处；另外三个来源也经这里调用。
// 工具名、错误码和原始字段只在 sources/ 里出现。
import type { KiteApp } from '../../../packages/kite-app-ui/src'
import type { AppConversation, AppData, AppFileLayer, LinkedSession, LinkedWork } from '../../../src/wire/apps'
import type { Candidate } from '../facts'
import type { LocalText } from '../../../src/wire/events'
import { both, lt } from '../i18n'
import { size, stamp } from '../texts'
import type { DeliveryFile, DeliveryOpen, DeliverySession, DeliveryTodo, OutputLine, WaitReason } from '../types'

export type Caller = Pick<KiteApp, 'callTool'>
/** 没读到的原因：没有允许、来源没装或没连、内容没有了、其他。 */
export type Why = 'sessions' | 'files' | 'absent' | 'gone' | 'failed'
export class Unread extends Error {
  constructor(readonly why: Why) { super(why) }
}

function whyOf(e: unknown): Why {
  const { code, data } = e as { code?: string; data?: { permission?: string; toolCode?: string } }
  const real = data?.toolCode ?? code
  if (real === 'app_permission_required') return data?.permission === 'action_files' ? 'files' : 'sessions'
  if (real === 'plugin_dependency_unavailable' || real === 'app_tool_undeclared') return 'absent'
  return real === 'not_found' || real === 'session_gone' ? 'gone' : 'failed'
}

/** 调一个工具，取回结构化结果。结果前后可能夹着说明文字；内容太长被截断的一律算没读到，不拿半份内容用。 */
export async function read<T>(app: Caller, name: string, args: Record<string, unknown>): Promise<T> {
  let result
  try { result = await app.callTool(name, args) } catch (e) { throw new Unread(whyOf(e)) }
  const whole = result.structuredContent as { truncated?: boolean; originalBytes?: number; code?: string } | undefined
  if (result.isError) throw new Unread(whyOf({ code: whole?.code }))
  if (whole && !(whole.truncated && whole.originalBytes)) return whole as T
  for (const part of result.content ?? []) {
    if (!/^\s*[[{]/.test(part.text ?? '')) continue
    try { return JSON.parse(part.text!) as T } catch { /* 被截断的一段 */ }
  }
  throw new Unread('failed')
}
/** 一页一页取到没有为止；一页太长读不出来时减半再取。limit 用 2 的幂：减半之后，按页码取的来源也接得上。 */
export async function pages<T>(get: (offset: number, limit: number) => Promise<T[]>, limit: number, max: number): Promise<T[]> {
  const out: T[] = []
  for (let n = limit; out.length < max;) {
    let page: T[]
    try { page = await get(out.length, n) } catch (e) {
      if (n <= 4 || !(e instanceof Unread) || e.why !== 'failed') throw e
      n /= 2
      continue
    }
    out.push(...page)
    if (page.length < n) break
  }
  return out
}

// ── 设置 ──
export interface ProductSetting {
  id: string; name: string; robinProjectId?: string; flickerProject?: string; repo?: string
  branchPattern?: string; candidatePattern?: string; releasePattern?: string; environmentUrl?: string
}
export interface Settings { products: ProductSetting[]; /** 键是「产品:版本」 */ rounds: Record<string, Partial<Candidate> & { fixFirst?: string }> }
export async function settings(app: Caller): Promise<Settings> {
  const { values } = await read<AppData>(app, 'kite_get_app_data', {})
  const rounds: Settings['rounds'] = {}
  for (const [key, value] of Object.entries(values ?? {})) {
    if (!key.startsWith('round:')) continue
    const { candidate, commit, build, fixFirst } = value as Record<string, string>
    rounds[key.slice(6)] = { name: candidate, commit, build, fixFirst }
  }
  return { products: (values?.products as ProductSetting[] | undefined) ?? [], rounds }
}
const linksKey = (id: string) => `links:${id}`
export interface Links { actions: string[]; /** 有对话既开发又验收 */ sameSession: boolean }
export async function links(app: Caller, id: string): Promise<Links> {
  const { links: x } = await read<AppData>(app, 'kite_get_app_data', { key: linksKey(id) })
  return { actions: (x?.actions ?? []).map((a) => a.id), sameSession: (x?.sessions ?? []).some((s) => s.roles?.includes('dev') && s.roles.includes('accept')) }
}

// ── 关联的工作 ──
export interface Tally { running: number; waiting: number; stalled: number; offline: number; blocked: number }
export interface Work { tally: Tally; linked: boolean; todos: DeliveryTodo[]; more: boolean; sessions?: DeliverySession[] }
const since = (iso?: string) => (iso ? Math.max(0, Math.floor((Date.now() - Date.parse(iso)) / 60000)) : 0)
const REASON: Record<string, WaitReason> = { approval: 'approval', review: 'result', menu: 'choice', question: 'answer', native_prompt: 'reply' }
const AGENT: Record<string, string> = { claude: 'Claude Code', codex: 'Codex', opencode: 'OpenCode', gemini: 'Gemini', grok: 'Grok', antigravity: 'Antigravity', deepseek: 'DeepSeek' }

function todosOf(w: LinkedWork): DeliveryTodo[] {
  return w.attention.map((x) => {
    const at = x.decisionId ? { kind: 'decision' as const, id: x.decisionId } : x.kind !== 'todo' && x.sessionId ? { kind: 'session' as const, id: x.sessionId } : x.actionId ? { kind: 'action' as const, id: x.actionId } : undefined
    return { id: `${x.kind}/${at?.id ?? x.at}/${x.title}`, title: x.kind === 'waiting' ? both('delivery.asks.reply', { title: x.title }) : { zh: x.title, en: x.title }, from: { zh: '', en: '' }, at, minutes: since(x.at) }
  })
}
function sessionOf(s: LinkedSession): DeliverySession {
  const text = (x = '') => ({ zh: x, en: x })
  const role = (['dev', 'accept', 'plan'] as const).find((r) => s.roles?.includes(r)) ?? 'dev'
  return {
    id: s.sessionId, title: text(s.title), agent: AGENT[s.agent ?? ''] ?? s.agent ?? '', machine: text(s.machineName), role, covers: s.covers ?? [],
    state: s.state, reason: s.state === 'waiting' ? REASON[s.waitingReason ?? ''] ?? 'reply' : undefined, minutes: since(s.since), said: s.summary ? text(s.summary) : undefined,
  }
}
const workOf = (w: LinkedWork, sessions?: DeliverySession[]): Work => ({
  tally: { running: w.counts.running, waiting: w.counts.waiting, stalled: w.counts.stalled, offline: w.counts.offline, blocked: w.counts.blockedLanes },
  linked: Object.values(w.counts).some(Boolean), todos: todosOf(w), more: w.attentionMore || w.attentionTotal > w.attention.length || w.unavailableSources.some((x) => x !== 'lanes'), sessions,
})
const linked = (app: Caller, id: string, rest: Record<string, unknown>) => read<LinkedWork>(app, 'kite_get_linked_work', { key: linksKey(id), ...rest })
export const work = async (app: Caller, id: string) => workOf(await linked(app, id, {}))
/** 全部对话，从第一页取起，按编号去重。 */
export async function sessions(app: Caller, id: string, milestoneId?: string): Promise<Work> {
  const found = new Map<string, DeliverySession>()
  let first: LinkedWork | undefined
  for (let after: string | undefined, n = 0; n < 10; n++) {
    const page = await linked(app, id, { view: 'sessions', milestoneId, limit: 50, after })
    first ??= page
    for (const s of page.sessions ?? []) if (!found.has(s.sessionId)) found.set(s.sessionId, sessionOf(s))
    if (!(after = page.nextAfter)) break
  }
  return workOf(first!, [...found.values()])
}
export interface Covers { pulls: { repo: string; number: number; url?: string; covers: string[] }[]; /** 已经派出去、但没有对话可看的要求 */ dispatched: string[] }
export async function covers(app: Caller, id: string, milestoneId?: string): Promise<Covers> {
  const w = await linked(app, id, { view: 'covers', milestoneId })
  return { pulls: (w.pulls ?? []).map((p) => ({ ...p, covers: p.covers ?? [] })), dispatched: (w.covers ?? []).filter((c) => c.lanesOther).map((c) => c.cover) }
}
/** 做这条要求时交上来的报告。 */
export async function reports(app: Caller, id: string, cover: string, milestoneId?: string): Promise<DeliveryFile[]> {
  const w = await linked(app, id, { view: 'cover', cover, milestoneId })
  return (w.lanes ?? []).flatMap((l) => (l.reportDoc ? [fileOf(l.actionId, { name: l.reportDoc.split('/').pop()!, path: l.reportDoc }, '', [cover])] : []))
}

// ── 一个对话最近的输出 ──
export async function output(app: Caller, sessionId: string): Promise<OutputLine[] | null> {
  let got: AppConversation
  try { got = await read<AppConversation>(app, 'kite_read_conversation', { sessionId, limit: 12 }) } catch (e) {
    if (e instanceof Unread && e.why === 'gone') return null
    throw e
  }
  const out: OutputLine[] = []
  for (const x of got.items) {
    const kind = x.kind === 'action' ? 'do' : x.kind === 'waiting' ? 'ask' : x.kind === 'text' ? 'say' : undefined
    const text = kind === 'do' ? x.summary?.desc : x.text
    // 只知道做了一步、不知道是什么的，连着几条合成一句
    const line = text ? { zh: text, en: text } : kind === 'do' ? both('delivery.out.step') : undefined
    if (kind && line && !(kind === 'do' && !text && out[out.length - 1]?.text.zh === line.zh)) out.push({ seq: x.seq, kind, text: line })
  }
  return out
}

// ── 文件 ──
export interface Folder { path: string; name: string; count: number; size: string }
export interface Layer { folders: Folder[]; files: DeliveryFile[] }
const IMAGE = /\.(png|jpe?g|webp|gif|svg)$/i, TEXT = /\.(md|txt|log|json|ya?ml|csv|html?)$/i
const fileOf = (action: string, f: { name: string; path: string; bytes?: number; updatedAt?: string }, folder: string, covers: string[] = []): DeliveryFile => ({
  id: `${action}/${f.path}`, action, path: f.path, folder: { zh: folder, en: folder }, name: f.name, kind: IMAGE.test(f.name) ? 'image' : TEXT.test(f.name) ? 'text' : 'other',
  size: f.bytes === undefined ? '' : size(f.bytes), at: stamp(f.updatedAt), covers,
})
/** 一层文件夹。最外层把关联的几处合在一起；folder 的写法是「第几处/路径」。 */
export async function files(app: Caller, actions: string[], folder = ''): Promise<Layer> {
  const [, nth = '', dir = ''] = folder.match(/^(\d+)\/(.*)$/) ?? []
  const out: Layer = { folders: [], files: [] }
  for (const [i, actionId] of actions.entries()) {
    if (folder && nth !== String(i)) continue
    for (let after: string | undefined, n = 0; n < 10; n++) {
      let page: AppFileLayer
      try { page = await read<AppFileLayer>(app, 'kite_list_action_files', { actionId, dir: dir || undefined, after, limit: 50 }) } catch (e) {
        // 这一处没有文件，不影响别处
        if (e instanceof Unread && e.why === 'gone') break
        throw e
      }
      out.folders.push(...page.folders.map((f) => ({ path: `${i}/${f.path}`, name: f.name, count: f.count, size: size(f.bytes) })))
      out.files.push(...page.files.map((f) => fileOf(actionId, f, folder)))
      if (!(after = page.nextAfter)) break
    }
  }
  return out
}

// ── 请云鸢打开 ──
type Target = Parameters<KiteApp['hostOpen']>[0]
export type Opener = Pick<KiteApp, 'hostOpen' | 'openLink'>
const cut = (s: string, n: number) => ([...s].length > n ? `${[...s].slice(0, n - 1).join('')}…` : s)
/** 打开原处；返回里面有没有改动。不认识的、打不开的一律当没有改动。 */
export async function open(app: Opener, x: DeliveryOpen, id: string, version: { requirements: { id: string; text: LocalText }[]; todos: DeliveryTodo[] }, prefill: string): Promise<boolean> {
  const ask = async (target: Target, params: Record<string, unknown> = {}) => (await app.hostOpen(target, params)).changed
  // 还没有允许的，带去允许的地方
  const go = (target: Target, params?: Record<string, unknown>) => ask(target, params).catch((e) => { if (['sessions', 'files'].includes(whyOf(e))) return ask('app.permissions'); throw e })
  const at = x.kind === 'todo' ? version.todos.find((t) => t.id === x.id)?.at : x.kind === 'session' ? { kind: 'session' as const, id: x.id } : undefined
  if (at) return go(at.kind, { [`${at.kind}Id`]: at.id })
  switch (x.kind) {
    case 'file': return x.file.action ? go('action.file', { actionId: x.file.action, path: x.file.path }) : false
    case 'permissions': return go('app.permissions')
    case 'newSession': return go('session.new', { prefill, key: linksKey(id), role: 'dev', ...(x.requirement ? { covers: [x.requirement] } : {}) })
    case 'link': return go('link.pick', { key: linksKey(id), options: version.requirements.slice(0, 32).map((r) => ({ code: r.id, text: cut(lt(r.text), 120) })), ...(x.requirement ? { cover: x.requirement } : {}) })
    default: return false
  }
}
/** 打开网页，只认 https。 */
export async function visit(app: Opener, url?: string): Promise<void> {
  if (url && /^https:\/\//i.test(url)) await app.openLink(url)
}
