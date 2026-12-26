// 云鸢：应用自己的设置、关联的对话与文件、请云鸢打开原处；另外三个来源也经这里调用。
// 工具名、错误码和原始字段只在 sources/ 里出现。
import type { KiteApp, RefusalDetail, ToolResult } from '../../../packages/kite-app-ui/src'
import type { AppConversation, AppData, AppFileLayer, LinkedSession, LinkedWork } from '../../../src/wire/apps'
import type { Candidate } from '../facts'
import type { LocalText } from '../../../src/wire/events'
import type { FlowRun, FlowRunPage } from '../../../src/wire/flows'
import { both, lt, t, type MessageKey } from '../i18n'
import { size, stamp, versionIn } from '../texts'
import type { DeliveryFile, DeliveryOpen, DeliverySession, DeliveryTodo, OutputLine, WaitReason } from '../types'

export type Caller = Pick<KiteApp, 'callTool'>
/** 没读到的原因：没有允许、来源没装或没连、内容没有了、其他。 */
export type Why = 'sessions' | 'files' | 'absent' | 'gone' | 'failed'
export class Unread extends Error {
  constructor(readonly why: Why, readonly code = '') { super(why) }
}

type Failure = { code?: string; data?: { permission?: string; toolCode?: string; detail?: RefusalDetail } }
const codeOf = (e: unknown) => (e as Failure).data?.toolCode ?? (e as Failure).code ?? ''
function whyOf(e: unknown): Why {
  const { data } = e as Failure
  const real = codeOf(e)
  if (real === 'app_permission_required') return data?.permission === 'action_files' ? 'files' : 'sessions'
  if (real === 'plugin_dependency_unavailable' || real === 'app_tool_undeclared') return 'absent'
  return real === 'not_found' || real === 'session_gone' ? 'gone' : 'failed'
}

/** 调一个工具，取回结构化结果。结果前后可能夹着说明文字；内容太长被截断的一律算没读到，不拿半份内容用。 */
export async function read<T>(app: Caller, name: string, args: Record<string, unknown>): Promise<T> {
  let result
  try { result = await app.callTool(name, args) } catch (e) { throw new Unread(whyOf(e), codeOf(e)) }
  if (result.isError) throw new Unread(whyOf({ code: (result.structuredContent as { code?: string } | undefined)?.code }))
  return contentOf<T>(result)
}
function contentOf<T>(result: ToolResult): T {
  const whole = result.structuredContent as { truncated?: boolean; originalBytes?: number } | undefined
  if (whole && !(whole.truncated && whole.originalBytes)) return whole as T
  for (const part of result.content ?? []) {
    if (!/^\s*[[{]/.test(part.text ?? '')) continue
    try { return JSON.parse(part.text!) as T } catch { /* 被截断的一段 */ }
  }
  throw new Unread('failed')
}
/** 没写进去：每种原因对应一句给用户看的话。 */
const REFUSED: Record<string, MessageKey> = {
  ops_call_rejected: 'delivery.err.declined', decision_deferred: 'delivery.err.later', ops_call_expired: 'delivery.err.expired', app_busy: 'delivery.err.busy',
  app_data_too_large: 'delivery.err.full', secret_like_content: 'delivery.err.secret', app_data_conflict: 'delivery.err.conflict', plugin_dependency_unavailable: 'delivery.err.absent',
  criterion_needs_agent_closable: 'delivery.err.human', invalid_params: 'delivery.err.refused',
}
export class Unsaved extends Error {
  constructor(readonly code: string, readonly detail?: RefusalDetail) { super(code) }
  get text(): string { return this.say(this.detail?.message ?? '') }
  /** 只说这一条的原因：位置已经标在那一条上，开头的位置就不再写 */
  get own(): string { return this.say((this.detail?.message ?? '').replace(/^(?:(?:closeCriteria|acceptance)\[[^\]]*\](?:\.\w+)?|C\d+)\s*/, '')) }
  /** 对方说出了是第几条要求，从 1 数起 */
  get nth(): number | undefined {
    const [, n] = `${this.detail?.field ?? ''} ${this.detail?.message ?? ''}`.match(/closeCriteria\[C(\d+)\]|^\s*C(\d+)\b/)?.filter(Boolean) ?? []
    return n ? Number(n) : undefined
  }
  private say(message: string): string {
    const { source } = this.detail ?? {}
    // 云鸢自己的原因这里有对应的话，优先用
    if (message && (source === 'plugin' || !REFUSED[this.code])) return t('delivery.err.said', { who: t(source === 'plugin' ? 'delivery.source.robin' : 'delivery.err.kite'), message })
    return t(REFUSED[this.code] ?? 'delivery.err.save')
  }
  /** 是这条内容不收，换个写法就可以；其余的再写别的也一样 */
  get content(): boolean { return this.code === 'criterion_needs_agent_closable' || this.code === 'invalid_params' }
}
export const unsaved = (e: unknown): MessageKey => (e instanceof Unsaved && REFUSED[e.code]) || 'delivery.err.save'
/** 写一次。需要用户在云鸢里点头的，等到有结果才返回。 */
export async function write<T>(app: Caller, name: string, args: Record<string, unknown>): Promise<T | undefined> {
  let result: ToolResult
  try { result = await app.callTool(name, args) } catch (e) { throw new Unsaved(codeOf(e), (e as Failure).data?.detail) }
  if (result.isError) throw new Unsaved((result.structuredContent as { code?: string } | undefined)?.code ?? '')
  // 已经写进去了，回来的内容读不出也算成功
  try { return contentOf<T>(result) } catch { return undefined }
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
interface Stored { values: Record<string, unknown>; version: number }
export interface Settings { /** 读到的原样，写的时候带着它的版本 */ stored: Stored; products: ProductSetting[]; /** 键是「产品:版本」 */ rounds: Record<string, Partial<Candidate> & { fixFirst?: string; /** 「发布」里开着的验收环境，和用户填的地址分开放 */ environmentUrl?: string; environmentRun?: string }> }
export async function settings(app: Caller): Promise<Settings> {
  return settingsOf(await read<AppData>(app, 'kite_get_app_data', {}))
}
export function settingsOf({ values, version }: Pick<AppData, 'values' | 'version'>): Settings {
  const rounds: Settings['rounds'] = {}
  for (const [key, value] of Object.entries(values ?? {})) {
    if (!key.startsWith('round:')) continue
    const { candidate, commit, build, fixFirst, environmentUrl, environmentRun } = value as Record<string, string>
    rounds[key.slice(6)] = { name: candidate, commit, build, fixFirst, environmentUrl, environmentRun }
  }
  return { stored: { values: values ?? {}, version }, products: (values?.products as ProductSetting[] | undefined) ?? [], rounds }
}
/** 改一个设置。别处先改过时重读一次，在新的内容上只改这次要改的，再写。 */
async function put(app: Caller, from: Stored, key: string, change: (now: unknown) => unknown): Promise<Stored> {
  const once = async ({ values, version }: Stored): Promise<Stored> => {
    const got = await write<AppData>(app, 'kite_set_app_data', { key, value: change(values[key]), expectedVersion: version })
    return got ?? (await settings(app)).stored
  }
  try { return await once(from) } catch (e) {
    if (!(e instanceof Unsaved) || e.code !== 'app_data_conflict') throw e
    return once((await settings(app)).stored)
  }
}
export const PRODUCTS = 20
const ROUNDS = 50
type Fields = Partial<Omit<ProductSetting, 'id'>>
/** 只动给出的这几项；空的就是去掉。没有 id 是新加一个。 */
export function saveProduct(app: Caller, from: Stored, fields: Fields, id?: string): Promise<Stored> {
  return put(app, from, 'products', (now) => {
    const list = (now as ProductSetting[] | undefined) ?? [], set = Object.fromEntries(Object.entries(fields).map(([k, x]) => [k, x || undefined])) as Fields
    if (id) {
      if (!list.some((p) => p.id === id)) throw new Unsaved('gone')
      return list.map((p) => (p.id === id ? { ...p, ...set } : p))
    }
    // 上次其实加上了、只是没收到回应：不再加一个
    if (list.some((p) => p.name === set.name && p.robinProjectId === set.robinProjectId && p.flickerProject === set.flickerProject)) return list
    if (list.length >= PRODUCTS) throw new Unsaved('app_data_too_large')
    const slug = (set.name ?? '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 24) || 'product'
    let fresh = slug
    for (let n = 2; list.some((p) => p.id === fresh); n++) fresh = `${slug}-${n}`
    return [...list, { ...set, id: fresh }]
  })
}
/** 从清单里拿掉一个产品，连同给它手填过的候选版本：编号按名称取，以后同名再加时不能接着用旧的。 */
export async function removeProduct(app: Caller, from: Stored, id: string): Promise<Stored> {
  const gone = await put(app, from, 'products', (now) => ((now as ProductSetting[] | undefined) ?? []).filter((p) => p.id !== id))
  return clear(app, gone, Object.keys(gone.values).filter((k) => k.startsWith(`round:${id}:`)))
}
/** 清理没成不影响已经写好的，留着的下次再清。 */
async function clear(app: Caller, from: Stored, keys: string[]): Promise<Stored> {
  let now = from
  try { for (const k of keys) now = await put(app, now, k, () => null) } catch { /* 下次再清 */ }
  return now
}
/** 记这一版的候选，或「先修好再发」的是哪一轮。只留最近 50 条，正在看的不删。 */
export async function saveRound(app: Caller, from: Stored, id: string, fields: { candidate?: string; commit?: string; fixFirst?: string }): Promise<void> {
  const key = `round:${id}`
  type Kept = typeof fields & { build?: string; at?: string }
  const now = await put(app, from, key, (x) => {
    const was = (x as Kept | undefined) ?? {}
    // 换了候选，原来的构建标识就不是它的了
    const other = (fields.candidate && fields.candidate !== was.candidate) || (fields.commit && fields.commit !== was.commit)
    return { ...was, ...(other ? { build: undefined } : {}), ...fields, at: new Date().toISOString() }
  })
  const old = Object.entries(now.values).filter(([k]) => k.startsWith('round:') && k !== key).sort(([, a], [, b]) => ((b as Kept).at ?? '').localeCompare((a as Kept).at ?? '')).slice(ROUNDS - 1)
  await clear(app, now, old.map(([k]) => k))
}

// ── 「发布」里的运行 ──
export interface Environment { /** 「产品:版本」 */ id: string; run: string; url: string }
/** 正开着、已经有地址的验收环境。没有允许看运行时是空的。 */
export async function environments(app: Caller, product: string): Promise<Environment[]> {
  const { runs } = await read<FlowRunPage>(app, 'kite_list_flow_runs', { productId: product, kind: 'environment', active: true, limit: 50 })
  return runs.flatMap((r) => {
    const v = versionIn(r.versionLabel)
    return v && isOn(r.state) && r.current?.kind === 'hold' && r.current.address ? [{ id: `${product}:${v}`, run: r.runId, url: r.current.address }] : []
  })
}
/** 开始收尾就不能再用了 */
const isOn = (state: string) => state === 'running' || state === 'paused'
/** 明确回了没有这一次（收回了允许，或已经删掉）也算关闭；连不上之类的不算，下次再看 */
export const closed = (app: Caller, runId: string) => read<{ run: FlowRun }>(app, 'kite_get_flow_run', { runId, limit: 1 }).then(({ run }) => !isOn(run.state), (e) => {
  if (e instanceof Unread && e.code === 'flow_not_found') return true
  throw e
})
/** 这个产品用「发布」发布过没有；没有允许看、读不到都当没有。 */
export const releasedThere = (app: Caller, product: string) => read<FlowRunPage>(app, 'kite_list_flow_runs', { productId: product, kind: 'release', limit: 1 }).then((x) => x.runs.length > 0, () => false)
/** 记下或清掉自动得到的地址；清的时候只清这一次运行写的，不碰用户填的。 */
export function saveEnvironment(app: Caller, from: Stored, id: string, run: string, url?: string): Promise<Stored> {
  return put(app, from, `round:${id}`, (x) => {
    const was = (x ?? {}) as Record<string, unknown>
    if (url) return { ...was, environmentUrl: url, environmentRun: run, at: new Date().toISOString() }
    if (was.environmentRun !== run) return x ?? null
    const { environmentUrl: _url, environmentRun: _run, at, ...rest } = was
    return Object.values(rest).some(Boolean) ? { ...rest, at } : null
  })
}
/** 请「发布」打开这个产品，填好版本，由用户在那里开始。 */
export const goRelease = (app: Opener, product: string, start: 'release' | 'environment', version: string) => ask(app, 'app.open', { app: 'release', path: `/${encodeURIComponent(product)}`, query: { start, version: version.replace(/^v/i, '') } })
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
    state: s.state, reason: s.state === 'waiting' ? REASON[s.waitingReason ?? ''] ?? 'reply' : undefined, minutes: since(s.since), since: s.since, said: s.summary ? text(s.summary) : undefined,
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
/** 这个角色最近的一个对话；开发过的对话不当验收对话用。 */
export async function latest(app: Caller, id: string, role: DeliverySession['role'], milestoneId?: string): Promise<string | undefined> {
  const list = (await sessions(app, id, milestoneId)).sessions ?? []
  return list.filter((s) => s.role === role && s.state !== 'unavailable').sort((a, b) => (b.since ?? '').localeCompare(a.since ?? ''))[0]?.id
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
/** 还没有允许的，带去允许的地方。 */
async function ask(app: Opener, target: Target, params: Record<string, unknown> = {}): Promise<boolean> {
  try { return (await app.hostOpen(target, params)).changed } catch (e) {
    if (['sessions', 'files'].includes(whyOf(e))) return (await app.hostOpen('app.permissions', {})).changed
    throw e
  }
}
/** 打开新建对话的框，内容填好，由用户自己点开始。 */
export const start = (app: Opener, id: string, role: DeliverySession['role'], prefill: string, covers?: string[]) => ask(app, 'session.new', { prefill, key: linksKey(id), role, ...(covers ? { covers } : {}) })
export const allow = (app: Opener) => ask(app, 'app.permissions')
/** 打开原处；返回里面有没有改动。不认识的、打不开的一律当没有改动。 */
export async function open(app: Opener, x: DeliveryOpen, id: string, version: { requirements: { id: string; text: LocalText }[]; todos: DeliveryTodo[] }, prefill: string): Promise<boolean> {
  const go = (target: Target, params?: Record<string, unknown>) => ask(app, target, params)
  const at = x.kind === 'todo' ? version.todos.find((t) => t.id === x.id)?.at : x.kind === 'session' ? { kind: 'session' as const, id: x.id } : undefined
  if (at) return go(at.kind, { [`${at.kind}Id`]: at.id })
  switch (x.kind) {
    case 'file': return x.file.action ? go('action.file', { actionId: x.file.action, path: x.file.path }) : false
    case 'permissions': return go('app.permissions')
    case 'newSession': return start(app, id, 'dev', prefill, x.requirement ? [x.requirement] : undefined)
    case 'link': return go('link.pick', { key: linksKey(id), options: version.requirements.slice(0, 32).map((r) => ({ code: r.id, text: cut(lt(r.text), 120) })), ...(x.requirement ? { cover: x.requirement } : {}) })
    default: return false
  }
}
/** 打开网页，只认 https。 */
export async function visit(app: Opener, url?: string): Promise<void> {
  if (url && /^https:\/\//i.test(url)) await app.openLink(url)
}
