// 会话代号、档案定稿与续接的 REST 客户端。
// 错误只往外抛「码」（TaskApiError.code），给人看的话由界面按码查文案、带兜底——relay 只回码不回文案。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { TaskApiError } from './tasks'
import type { StorageFilePage } from './storageTypes'
import type { DossierUsage } from '../wire/events'

/** 带代号的行动此刻的生命周期：draft 先存下未启动 / active 进行中 / unhosted 没人主持 / ended 已结束。 */
export type ActionState = 'draft' | 'active' | 'unhosted' | 'ended'

export interface ActionLaunch {
  machineId?: string
  workspace?: string
  agent?: string
  model?: string
  effort?: string
}

export interface ActionHead {
  id: string
  codename: string
  launchClient?: string
  state: ActionState
  brief?: string
  dossierRevision: number
  goalDoc?: string
  launch?: ActionLaunch
  mainSessionId?: string
  createdAt: string
  updatedAt: string
  endedAt?: string
  unhostedAt?: string
  /** 主会话没能启动（起不来 / 起来就退）的事实；界面据此写「在 <电脑> 上没能启动」并给换电脑重试。 */
  startFailure?: { machineId: string; machine?: string; agent?: string; code: string; at?: string }
}

export interface ActionDoc {
  /** 最后改动时的档案游标，只读；旧服务端可能不返回。 */
  rev?: number
  taskId: string
  path: string
  version: number
  kind: string
  sha256: string
  size: number
  writerKind?: string
  writerId?: string
  finalizedAt?: string
  createdAt: string
  /** 固定到这一版的引用（kite-action://…），服务端给；网页不手拼。 */
  link?: string
}

export interface ActionRef {
  /** 最后改动时的档案游标，只读；旧服务端可能不返回。 */
  rev?: number
  kind: string
  ref: string
  label?: string
  pin?: string
  createdAt: string
}

/** planned 待派 / running 在做 / delivered 已交 / in_review 审查中 / done 完成 / dropped 放弃。 */
export type LaneStatus = 'planned' | 'running' | 'delivered' | 'in_review' | 'done' | 'dropped' | 'session_ended' | 'offline'

/** 一路的承载：计划派给谁（planned）与实际是谁在做（actual）。服务端同时保留顶层 agent / model / effort 供老页面读。 */
export interface LaneCarrier {
  tier?: string
  agent?: string
  model?: string
  effort?: string
  machineId?: string
  workspace?: string
  source?: string
}

export interface ActionLane {
  /** 最后改动时的档案游标，只读；旧服务端可能不返回。 */
  rev?: number
  reworkCount?: number
  laneKey: string
  /** 承载（计划与实际）；老服务端没有，读顶层 agent / model / effort。 */
  carrier?: { planned?: LaneCarrier; actual?: LaneCarrier }
  /** 这一路是做什么的（implement / review …）。 */
  kind?: string
  /** 派活时那份任务单的路径与版本。 */
  brief?: { path: string; version: number }
  /** 服务端按会话算出的状态：与 declaredStatus 不一致时 conflict 说明原因。 */
  derived?: { status: string; reason?: string; conflict?: string }
  title?: string
  agent?: string
  model?: string
  effort?: string
  briefDoc?: string
  reportDoc?: string
  status: LaneStatus
  declaredStatus?: LaneStatus
  session?: { sessionId: string; state: 'running' | 'waiting' | 'reconnecting' | 'offline' | 'ended' | 'removed'; machine?: string; agent?: string }
  sessionId?: string
  history?: string[]
  sortOrder?: number
  updatedAt: string
}

export interface ActionTodo {
  rev?: number
  id: number
  body: string
  /** user 等你 / host 主持自己。 */
  who: 'user' | 'host'
  state: 'open' | 'done' | 'dropped'
  laneKey?: string
  decisionId?: string
  refs?: string[]
  /** do 在网页上就能办完 / external 要你到别处去做 / decide 要你拿主意。老服务端没有，按 do。 */
  kind?: 'do' | 'external' | 'decide'
  /** 这件事关联的会话、待决、文件、链接，给直达入口。 */
  links?: TodoLink[]
  /** 你回给主持的话，按时间先后。 */
  replies?: TodoReply[]
  /** 单条版本号：勾掉 / 撤销按它防并发。 */
  version?: number
  doneAt?: string
  doneBy?: string
  createdAt: string
  updatedAt: string
}

export interface TodoLink {
  kind: 'session' | 'decision' | 'doc' | 'url'
  /** session / decision 编号、档案文件路径、或 https 地址。 */
  ref: string
  label?: string
}

export interface TodoReply {
  id: string
  todoId?: number
  text: string
  /** user 你本人 / credential 你的智能体替你。 */
  byKind: 'user' | 'credential'
  byId?: string
  /** 送到主持了没有：queued 主持在忙、等它空下来 / delivered 已送到。 */
  delivery: 'queued' | 'delivered'
  createdAt: string
}

/** 行动的达成条件：pending 未开始 / active 进行中 / met 已达成 / deferred 顺延 / handoff 已转交（交给别的里程碑或行动）。 */
export type CriterionState = 'pending' | 'active' | 'met' | 'deferred' | 'handoff' | 'dropped'

/** 「本人确认达成」或「放弃」的留痕：只有你本人（网页，或你答复过的决策卡）能写。 */
export interface CriterionClosure { kind: 'attested' | 'dropped'; by: string; via: 'web' | 'decision'; at: string }

/** 这一条最近是谁写的：user 你 / session 主持 / decision 你确认了主持的申请 / credential 你的智能体替你。 */
export type CriterionWriter = 'user' | 'session' | 'decision' | 'credential'

export interface ActionCriterion {
  /** state=handoff 时的去向：项目管理应用里程碑（projectId + milestoneId）或另一条行动（actionId）。 */
  handoff?: { projectId?: string; milestoneId?: string; actionId?: string; reason: string }
  closure?: CriterionClosure
  id: string
  /** 一句话的名称（列表单行显示）。 */
  title: string
  /** 完整说明（展开看）。 */
  detail?: string
  state: CriterionState
  /** 0–100，可选；主持估不出就不填。 */
  progress?: number
  /** 一句当前进展。 */
  note?: string
  evidence?: { label?: string; url: string }[]
  sortOrder: number
  version: number
  updatedByKind: CriterionWriter
  updatedById?: string
  createdAt?: string
  updatedAt: string
}

export interface ActionLogEntry {
  id: number
  kind: string
  body: string
  writer?: string
  refs?: string[]
  at: string
}

/** 绑定了里程碑的行动，达成条件由服务端按里程碑读回；网页只显示，不另算。 */
export interface BoundCriterion {
  /** missing：项目管理应用里这条判据已经不在了。 */
  status?: 'missing'
  errorCode?: string
  /** robin:<projectId>:<milestoneId>:<code>。 */
  id: string
  projectId: string
  milestoneId: string
  /** 判据编号，如 C23。 */
  code: string
  text: string
  met: boolean
  evidenceRef?: string
  evidenceRefs?: string[]
  /** 项目管理应用里记下的转交：去了哪个里程碑、为什么。 */
  handoff?: { toMilestoneId?: string; reason?: string; evidenceRef?: string }
}

/**
 * 一个里程碑在验收应用里的关联状态（服务端自己写，网页只读）：
 * linked = 验收应用里已有同名版本；not_connected = 还没连上验收应用（界面给连接按钮）；unavailable = 验收应用暂时连不上，下次会再试；project_missing = 验收应用里还没有这个项目；
 * version_unnamed = 里程碑名字里取不出版本号。认不得的新状态按「暂时没关联」处理，不露码。
 */
export interface FlickerLink {
  milestoneId: string
  version?: string
  flickerProject?: string
  flickerMilestoneId?: string
  state: 'linked' | 'not_connected' | 'unavailable' | 'project_missing' | 'version_unnamed' | (string & {})
  checkedAt: string
}

/** 一条行动绑定的一个项目管理应用项目和它下面的里程碑。 */
export interface BindingProject {
  robinProjectId: string
  milestoneIds: string[]
  deerlightProjectId?: string
  flickerProject?: string
  /** 每个里程碑在验收应用里的关联状态：服务端在关联时自动补上，没试过的里程碑没有这一项。 */
  flickerLinks?: FlickerLink[]
  /** 为什么关联：没有（旧数据）按手动关联。网页只读，由服务端在关联时记下。 */
  basis?: ProjectBasis
}

/** 项目关联的依据：手动 / 行动绑定了它的里程碑 / 派路的工作目录对上了它的仓库。 */
export interface ProjectBasis {
  kind: 'manual' | 'milestone' | 'workspace'
  laneKey?: string
  milestoneId?: string
  codes?: string[]
  machineId?: string
  path?: string
  repo?: string
}

/** 一个仓库在项目管理应用里对应多个项目、服务端没法替用户挑时留下的提示（每个仓库只留最新一条）。 */
export interface RepoLinkHint {
  laneKey: string
  repo: string
  candidates: { robinProjectId: string; name: string }[]
  at: string
}

export interface BindingView {
  /** available 读到了；unavailable 里程碑那边这会儿读不到。 */
  criteriaStatus: 'available' | 'unavailable'
  governance: { criterionRefs: { projectId: string; milestoneId: string; code: string }[]; repoLinkHints?: RepoLinkHint[]; mode?: string; policy?: { reviewMode: 'host_first' | 'direct' | 'host_final' }; binding: { projects: BindingProject[] } }
  criteria: BoundCriterion[]
}

/** 概览按项目分组时的一块：当前绑定的项目（bound），或已经解除绑定、但判据引用还留着的项目。 */
export interface CriteriaProjectGroup {
  projectId: string
  bound: boolean
  milestones: { id: string; rows: BoundCriterion[] }[]
}

/**
 * 给引用来的判据按项目、里程碑分组：先按绑定的顺序；改绑 / 解绑之后仍留着的引用（比如已经转交出去的）按出现顺序接在后面，
 * 它们的项目即使不再绑定也照样成组。概览的标题计数与分组都从这里取，算进去的就是显示出来的。
 */
export function groupBoundCriteria(view?: BindingView): CriteriaProjectGroup[] {
  const groups = (view?.governance.binding.projects ?? []).map((p) => ({ projectId: p.robinProjectId, bound: true, order: [...p.milestoneIds], rows: [] as BoundCriterion[] }))
  const byId = new Map(groups.map((g) => [g.projectId, g]))
  for (const c of view?.criteria ?? []) {
    let g = byId.get(c.projectId)
    if (!g) {
      g = { projectId: c.projectId, bound: false, order: [], rows: [] }
      groups.push(g)
      byId.set(c.projectId, g)
    }
    if (!g.order.includes(c.milestoneId)) g.order.push(c.milestoneId)
    g.rows.push(c)
  }
  return groups.map((g) => ({ projectId: g.projectId, bound: g.bound, milestones: g.order.map((id) => ({ id, rows: g.rows.filter((c) => c.milestoneId === id) })) }))
}

/** 服务端即时生成的摘要，不另存一份状态。 */
export interface ActionDigest {
  text: string
  cursor: string
  criteriaStatus: string
  changes?: string[]
  unchanged?: boolean
  truncated?: boolean
}

/** 插单和交审的源头记录；data 按 kind 区分，界面按需展示。 */
export interface ActionWorkRecord {
  kind: string
  id: string
  version: number
  data: Record<string, unknown>
  createdAt: string
  updatedAt: string
}

export interface DossierView {
  digest?: ActionDigest
  intakes?: ActionWorkRecord[]
  submissions?: ActionWorkRecord[]
  /** 老服务端没有这个字段，按没有绑定处理。 */
  bindingView?: BindingView
  action: ActionHead
  refs: ActionRef[]
  lanes: ActionLane[]
  todos: ActionTodo[]
  log: ActionLogEntry[]
  /** 目标 / 启动步骤 / 已定稿的文件（最新版本、不带正文）。完整目录不随详情下发，文件页自己按层取（listActionFilesLayer）。 */
  keyDocs: ActionDoc[]
  /** 档案文件总数（含按名册生成的计划）；文件页签的计数。 */
  docsTotal: number
  /** 档案写入戳：任何新文件 / 新版本都会变，文件页据此重新取已显示的几页。 */
  docsStamp: number
  /** 达成条件，按 sortOrder 升序；老服务端没有这个字段。 */
  criteria?: ActionCriterion[]
  /** 条件集的修订号（只在增删改名称口径排序时变化）。 */
  criteriaRev?: number
  /** 档案用量（只算正在用的文件版本）；老服务端没有这个字段，按没有提示处理。 */
  dossier?: DossierUsage
}

export interface DocSlice extends ActionDoc {
  text: string
  offset: number
  returned: number
  totalRunes: number
  truncated: boolean
  nextOffset?: number
  binary?: boolean
}

export interface DossierOp {
  op: 'set_brief' | 'set_goal' | 'rename' | 'set_launch' | 'add_ref' | 'remove_ref' | 'upsert_lane' | 'upsert_todo' | 'finalize'
  text?: string
  launch?: ActionLaunch
  paths?: string[]
  /** 网页只新增待办、改正文；改状态走单条接口（带 state 会被拒）。 */
  todo?: { id?: number; body: string; who: 'user' | 'host'; laneKey?: string }
}

export interface StartRequest {
  machineId: string
  workspace: string
  agent: string
  model?: string
  effort?: string
  keepPrevious?: boolean
  /** 预览里的情形（launch / resume / handover / reopen）与当时的主持：此刻已变就回 handoff_conflict。 */
  expectedMode?: string
  expectedMain?: string
  key?: string
  /** 换主持时先请原来的主持写一份交接说明。 */
  askPrevious?: boolean
}

export type StartMode = 'launch' | 'resume' | 'handover' | 'reopen'

export interface StartPlan {
  defaultModel?: string
  defaultEffort?: string
  mode: StartMode
  action: ActionHead
  params: { machineId: string; workspace: string; agent: string; model?: string; effort?: string; keepPrevious?: boolean }
  machineName?: string
  previous?: { sessionId: string; machine?: string; agent?: string; running: boolean }
  closesPrevious: boolean
  pack: { members: number; running: number; waiting: number; openTodos: number; userTodos: number; heldNotices: number; lastLogAt?: string; goal?: string }
  concurrentSlotsRequired: number
  effortOptions?: string[]
  /** OpenCode 按模型给的档位（模型原名 → 档位）；有它就只按所选模型取，不用上面的扁平清单。 */
  modelEfforts?: Record<string, string[]>
  modelOptions?: unknown
  warnings?: string[]
}

export interface StartResult {
  status: 'started' | 'dispatch_unconfirmed' | 'asked'
  taskId?: string
  sessionId?: string
  mode?: StartMode
  alreadyDone?: boolean
  previousClosed?: boolean
  /** 第一次启动时账号的新行动默认没套上：稳定码 + 此刻实际的设置（见 actionDefaultsNotice.ts）。 */
  defaultsError?: string
  defaultsEffective?: { approvalMode: 'ask' | 'auto'; maxConcurrent: number }
}

export interface CodenameCheck {
  valid: boolean
  codename?: string
  error?: string
  takenBy?: string
  takenByCodename?: string
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  if (import.meta.env.DEV && config.mock) return (await import('./actionDossierMock')).mockDossierApi.call(method, path, body) as Promise<T>
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      cache: 'no-store',
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
    const code = typeof data.error === 'string' ? data.error : typeof data.code === 'string' ? data.code : ''
    throw new TaskApiError(code || `http_${resp.status}`, resp.status, data)
  }
  return (await resp.json()) as T
}

const tid = (id: string) => encodeURIComponent(id)

export function getDossier(taskId: string): Promise<DossierView> {
  return call('GET', `/tasks/${tid(taskId)}/dossier`)
}

/**
 * 你本人在网页里把这个会话的档案加大一档。nextLimitBytes 是你看到的那一档：服务端算出的下一档与它不同（别处已经加过）
 * 就回 409 dossier_expand_stale 并附上现在的用量（TaskApiError.extra.dossier），界面用它刷新、不替你再加一次。
 */
export function expandDossier(taskId: string, nextLimitBytes: number): Promise<{ dossier: DossierUsage }> {
  return call('POST', `/tasks/${tid(taskId)}/dossier/expand`, { nextLimitBytes })
}

export function patchDossier(taskId: string, expectedRevision: number, ops: DossierOp[], confirmed = false): Promise<{ revision: number; applied: number; codename: string; finalized?: string[] }> {
  return call('PATCH', `/tasks/${tid(taskId)}/dossier`, { expectedRevision, ops, confirmed })
}

export interface CriteriaWrite {
  items: ActionCriterion[]
  criteriaRev: number
  dossierRevision: number
}

/** 你亲手添加一条达成条件；服务端会告诉主持。网页不能改状态与进度。 */
export function addCriterion(taskId: string, req: { title: string; detail?: string; sortOrder?: number; key: string }): Promise<CriteriaWrite> {
  return call('POST', `/tasks/${tid(taskId)}/criteria`, req)
}

/** 改名称、说明或顺序（只带要改的）；带版本号防并发。 */
export function patchCriterion(taskId: string, cid: string, req: { title?: string; detail?: string; sortOrder?: number; expectedVersion: number; key: string }): Promise<CriteriaWrite> {
  return call('PATCH', `/tasks/${tid(taskId)}/criteria/${tid(cid)}`, req)
}

export function removeCriterion(taskId: string, cid: string, req: { expectedVersion: number; key: string }): Promise<CriteriaWrite> {
  return call('DELETE', `/tasks/${tid(taskId)}/criteria/${tid(cid)}`, req)
}

export function readDoc(taskId: string, path: string, opts: { version?: number; offset?: number; limit?: number } = {}): Promise<DocSlice> {
  const q = new URLSearchParams({ path })
  if (opts.version) q.set('version', String(opts.version))
  if (opts.offset) q.set('offset', String(opts.offset))
  if (opts.limit) q.set('limit', String(opts.limit))
  return call('GET', `/tasks/${tid(taskId)}/docs?${q}`)
}

/** 游标编码：这条路的 after 是上一页 nextAfter 的 base64url（不补位）。 */
function pathCursor(raw: string): string {
  const bytes = new TextEncoder().encode(raw)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

/**
 * 按层列档案（与存储页同一份数据、同一个形状）：dir 是这一层的路径前缀（空串 = 最上层），
 * 回这一层的子文件夹与文件，文件夹和文件共用一个游标（nextAfter 原样带回）。
 */
export function listActionFilesLayer(taskId: string, opts: { dir: string; after?: string; limit?: number }): Promise<StorageFilePage> {
  const q = new URLSearchParams({ dir: opts.dir })
  if (opts.after) q.set('after', pathCursor(opts.after))
  if (opts.limit) q.set('limit', String(opts.limit))
  return call('GET', `/tasks/${tid(taskId)}/files?${q}`)
}

/** 档案里某一版文件的引用：kite-action://<行动>/files/<URL 编码的路径>?version=N。 */
export interface ActionFileRef {
  taskId: string
  path: string
  version: number
}

const FILE_LINK = /^kite-action:\/\/([A-Za-z0-9_-]{1,64})\/files\/([^?#\s]+)\?version=([1-9]\d{0,8})$/

/** 认出档案文件引用；认不出（含形态不对、路径解不开）一律返回 null，调用方不当外链打开。 */
export function parseActionFileLink(href: string): ActionFileRef | null {
  const m = FILE_LINK.exec(href.trim())
  if (!m) return null
  let path: string
  try {
    path = decodeURIComponent(m[2])
  } catch {
    return null
  }
  if (!path || path.split('/').some((seg) => seg === '' || seg === '.' || seg === '..')) return null
  return { taskId: m[1], path, version: Number(m[3]) }
}

/** 下载某一版的原件（原始字节）。登录凭据走请求头，不放进地址。 */
export async function downloadDoc(taskId: string, path: string, version: number): Promise<Blob> {
  if (import.meta.env.DEV && config.mock) return (await import('./actionDossierMock')).mockDownloadDoc(taskId, path, version)
  const token = await accessToken()
  const q = new URLSearchParams({ path, version: String(version) })
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${tid(taskId)}/docs/download?${q}`, { headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
    throw new TaskApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status, data)
  }
  return resp.blob()
}

export async function listDocVersions(taskId: string, path: string): Promise<ActionDoc[]> {
  const q = new URLSearchParams({ path })
  return (await call<{ versions: ActionDoc[] }>('GET', `/tasks/${tid(taskId)}/docs/versions?${q}`)).versions
}

// ── 草稿的先后依赖 ───────────────────────────────────────────────────────────

/** action 等另一条行动结束 / milestone 等项目管理应用里程碑关闭 / criterion 等项目管理应用某条判据达成。 */
export type DependencyKind = 'action' | 'milestone' | 'criterion'

/** 没满足的原因：waiting 还在等 / target_missing 被等的东西已不存在 / robin_unreadable 项目管理应用此刻读不到 / milestone_abandoned 里程碑被放弃。 */
export type DependencyReason = 'waiting' | 'target_missing' | 'robin_unreadable' | 'milestone_abandoned'

export interface ActionDependency {
  id: string
  kind: DependencyKind
  /** 添加时记下的名字（行动代号、里程碑名、「里程碑名 · 判据编号」），界面直接显示。 */
  label: string
  satisfied: boolean
  reason?: DependencyReason
  targetActionId?: string
  robinProjectId?: string
  milestoneId?: string
  criterionCode?: string
  createdAt: string
}

export interface ActionDependencies {
  dependencies: ActionDependency[]
  /** 依赖全部满足（没有依赖也算）。启动本身仍由服务端再查一遍。 */
  canLaunch: boolean
}

export type DependsOn =
  | { kind: 'action'; actionId: string }
  | { kind: 'milestone'; robinProjectId: string; milestoneId: string }
  | { kind: 'criterion'; robinProjectId: string; milestoneId: string; criterionCode: string }

export function getDependencies(taskId: string): Promise<ActionDependencies> {
  return call('GET', `/tasks/${tid(taskId)}/dependencies`)
}

export function addDependency(taskId: string, dependsOn: DependsOn): Promise<{ dependency: ActionDependency; created: boolean }> {
  return call('POST', `/tasks/${tid(taskId)}/dependencies`, { dependsOn })
}

export function removeDependency(taskId: string, dependencyId: string): Promise<{ status: string }> {
  return call('DELETE', `/tasks/${tid(taskId)}/dependencies/${tid(dependencyId)}`)
}

export function deleteDraft(taskId: string): Promise<{ status: string }> {
  return call('DELETE', `/tasks/${tid(taskId)}/draft`)
}

export function planStart(taskId: string, req: Partial<StartRequest>): Promise<StartPlan> {
  return call('POST', `/tasks/${tid(taskId)}/start-plan`, req)
}

export function startAction(taskId: string, req: StartRequest): Promise<StartResult> {
  return call('POST', `/tasks/${tid(taskId)}/start`, req)
}

export interface RenameResult {
  id: string
  title: string
  codename?: string
  state: ActionState
  dossierRevision: number
  /** 名字确实变了（和现在一样时为 false）。 */
  changed: boolean
  /** 这次把普通行动升级成了带代号的行动。 */
  promoted?: boolean
}

/**
 * 给行动改名；任何状态的行动都行（含已结束）。带代号的行动改的是代号（按档案修订号防并发），
 * 普通行动改的是标题（按原标题防并发）；asCodename 把普通行动设为代号（主持与成员对话不中断）。
 */
export function renameAction(taskId: string, req: { name: string; asCodename?: boolean; expectedRevision?: number; expectedTitle?: string }): Promise<RenameResult> {
  return call('POST', `/tasks/${tid(taskId)}/rename`, req)
}

/**
 * 在一段对话上起代号（对话还没有行动、也没派过活时用）：代号一旦起好，这段对话就是一条有代号的行动的主对话，
 * 之后说出代号就能接着做。对话已经属于某条行动时，服务端走原来的改名 / 补代号。
 */
export function nameSessionCodename(sessionId: string, name: string): Promise<RenameResult> {
  return call('POST', `/sessions/${encodeURIComponent(sessionId)}/codename`, { name })
}

export function checkCodename(name: string): Promise<CodenameCheck> {
  return call('GET', `/codenames/check?${new URLSearchParams({ name })}`)
}

/** 新建行动时点「先存下，稍后启动」：不起会话、不占名额。机器、目录、智能体只是启动时的预填，可以不填。 */
export function saveActionDraft(req: { codename: string; goal: string; brief?: string; machineId?: string; workspace?: string; agent?: string; model?: string; effort?: string }): Promise<{ taskId: string; state: ActionState; codename: string }> {
  const body: Record<string, unknown> = { draft: true, codename: req.codename.trim(), goal: req.goal }
  if (req.brief?.trim()) body.brief = req.brief.trim()
  for (const k of ['machineId', 'workspace', 'agent', 'model', 'effort'] as const) if (req[k]?.trim()) body[k] = req[k]!.trim()
  return call('POST', '/tasks', body)
}
