// 任务交接的 REST 客户端。
// 错误只往外抛「码」（TaskApiError.code），给人看的话由界面按码查文案、带兜底——relay 只回码不回文案。
import { cursorQuery, type CursorPage } from './cursorPage'
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { defaultsNotAppliedOf, type ActionDefaultsNotApplied } from './actionDefaultsNotice'

export class TaskApiError extends Error {
  constructor(
    public code: string,
    public status: number,
    /** 码之外服务端附带的线索（如 takenBy 占着代号的行动、draftTaskId 已先存下的草稿、reasons 需要先确认的事）。 */
    public extra: Record<string, unknown> = {},
  ) {
    super(code)
    this.name = 'TaskApiError'
  }
}

/**
 * 交接请求：
 *   successor：'new' = 新开一个对话（同机器、同目录、同智能体）；否则是任务里一个在跑的对话的 sessionId。
 *   brief：'self' = 先请原主对话自己写交接说明、再由它完成交接；'relay' = 直接交接，交接说明由云鸢按任务现状整理。
 *   note：用户补充（原样放进交接说明末尾）。
 *   closePrevious：交接成立后关闭原主对话（它在跑时）。
 */
export interface HandoffRequest {
  successor: 'new' | { sessionId: string }
  brief: 'self' | 'relay'
  note?: string
  closePrevious: boolean
  /**
   * 发起时看到的主对话（服务端声明支持才带）：别处刚交接过、主对话已经换了，
   * 服务端回 handoff_conflict，不在别人刚换上的主对话上再交接一次。
   */
  expectedMainSessionId?: string
}

/** asked = 已请原主对话整理（它整理完会自己交接）；started = 新主对话已就位。 */
export interface HandoffResult {
  status: 'asked' | 'started' | 'dispatch_unconfirmed'
  sessionId?: string
  previousClosed?: boolean
}

export async function handoffTask(taskId: string, req: HandoffRequest): Promise<HandoffResult> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockTasksApi.handoff(taskId, req)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}/handoff`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(req),
      cache: 'no-store',
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { error?: unknown; code?: unknown }
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new TaskApiError(code || `http_${resp.status}`, resp.status)
  }
  return (await resp.json()) as HandoffResult
}

/** 开一条陪同行动：在选定机器与目录起主对话，goal 是它收到的第一句。返回任务分组键与主对话会话号。 */
export interface CompanionStartRequest {
  goal: string
  machineId: string
  workspace: string
  agent: string
  /** 行动代号（作标题）与一句话简介；带了代号，目标进行动档案，主持收到的第一句是整理好的接手说明。 */
  codename?: string
  brief?: string
  /**
   * 思考深度：只能是这台机器上这一家自己报上来的清单里的一项（上游原名，如 high / xhigh）；
   * 不带 = 按智能体默认。清单外的值服务端回 400 effort_unsupported，不静默改写。
   */
  effort?: string
  /**
   * 模型：只能是这台机器上这一家可选清单里的一项（上游原名）；不带 = 智能体默认。
   * 清单外的值服务端回 400 invalid_model，机器上的云鸢太旧回 409 model_upgrade_required，都不静默改写。
   */
  model?: string
  /** 「这次行动里开成员不用逐个问我」：勾选时带上（空对象）；不带 = 照旧每个都问。 */
  memberGrant?: Record<string, never>
}
/** 服务端回显的实际生效配置。effort / model 为空串 = 智能体默认。 */
export interface CompanionEffective {
  agent: string
  effort: string
  /** 缺省 = 智能体默认（服务端没选模型时不回这一项）。 */
  model?: string
}
export interface CompanionStartResult {
  taskId: string
  taskKey: string
  sessionId: string
  /** 老服务端不回这一项（它也不认 effort）：缺省时按「智能体默认」读，不当成已生效。 */
  effective?: CompanionEffective
  /** 账号的新行动默认没套上（行动照常起来了）：码 + 此刻实际的设置。 */
  defaultsNotApplied?: ActionDefaultsNotApplied
}

/** 这一次实际按什么深度开的：以服务端回显为准，没有回显就是智能体默认。 */
export function effectiveCompanionEffort(res: Pick<CompanionStartResult, 'effective'>): string {
  return typeof res.effective?.effort === 'string' ? res.effective.effort : ''
}

/** 这一次实际按什么模型开的：以服务端回显为准，没有回显（老服务端 / 用的默认）就是智能体默认。 */
export function effectiveCompanionModel(res: Pick<CompanionStartResult, 'effective'>): string {
  return typeof res.effective?.model === 'string' ? res.effective.model : ''
}

export async function startCompanionAction(req: CompanionStartRequest): Promise<CompanionStartResult> {
  // 智能体默认就不带这个字段：与改动前的请求一字不差，老服务端照旧。
  const payload: CompanionStartRequest = { goal: req.goal, machineId: req.machineId, workspace: req.workspace, agent: req.agent }
  if (req.codename?.trim()) {
    payload.codename = req.codename.trim()
    if (req.brief?.trim()) payload.brief = req.brief.trim()
  }
  if (req.effort?.trim()) payload.effort = req.effort.trim()
  if (req.model?.trim()) payload.model = req.model.trim()
  if (req.memberGrant) payload.memberGrant = {}
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockTasksApi.startCompanion(payload)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
      cache: 'no-store',
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new TaskApiError(code || `http_${resp.status}`, resp.status, data)
  }
  const body = (await resp.json()) as { taskId: string; sessionId?: string; effective?: Partial<CompanionEffective>; defaultsError?: unknown; defaultsEffective?: unknown }
  const effective =
    body.effective && typeof body.effective === 'object'
      ? {
          agent: String(body.effective.agent ?? ''),
          effort: String(body.effective.effort ?? ''),
          // 服务端只在选了模型时才回 model；没回就是智能体默认，不凭空补一个空串。
          ...(typeof body.effective.model === 'string' && body.effective.model ? { model: body.effective.model } : {}),
        }
      : undefined
  const notApplied = defaultsNotAppliedOf(body)
  return { taskId: body.taskId, sessionId: body.sessionId ?? '', taskKey: `task:${body.taskId}`, ...(effective ? { effective } : {}), ...(notApplied ? { defaultsNotApplied: notApplied } : {}) }
}

/** 一次交接的记录（行动记录里的时间线用）。brief 是交给接手对话的那份交接说明原文。 */
export interface TaskHandoffView {
  at: string
  fromSessionId: string
  toSessionId: string
  /** user：你在网页上发起；agent：主对话自己交接（它写好交接说明后调用工具）。 */
  by: 'user' | 'agent'
  /** self：原主对话自己写的交接说明；relay：云鸢按任务现状整理。 */
  briefSource: 'self' | 'relay'
  brief?: string
}

export interface TaskRecordView {
  id: string
  title: string
  handoffs: TaskHandoffView[]
  /** 带代号的行动另有 draft（先存下、还没启动）与 unhosted（没人主持）。 */
  status?: 'active' | 'ended' | 'draft' | 'unhosted'
  /** 行动代号（作标题）与一句话简介；没有代号的行动没有这几项。 */
  codename?: string
  brief?: string
  dossierRevision?: number
  unhostedAt?: string
  mainSessionId?: string
  createdAt?: string
  endedAt?: string
  endReason?: string
  endNote?: string
  summary?: string
  members?: TaskMemberView[]
  outputs?: { kind: string; value: string }[]
}

export async function getTaskRecord(taskId: string): Promise<TaskRecordView> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockTasksApi.record(taskId)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}`, {
      headers: { Authorization: `Bearer ${token}` },
      cache: 'no-store',
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    // relay 只回码：404 not_found 在「记录归另一个账号（会话是别人发起的）」与「没有这条记录」时同形，页面据状态码分流。
    const body = (await resp.json().catch(() => ({}))) as { error?: unknown }
    throw new TaskApiError(typeof body.error === 'string' && body.error ? body.error : `http_${resp.status}`, resp.status)
  }
  return (await resp.json()) as TaskRecordView
}

export interface TaskMemberView {
  sessionId: string; role: string; title?: string; goal?: string; lane?: string; machineName?: string
  agent?: string; startedAt: string; endedAt?: string; running: boolean; removed?: boolean
  // 结束行动时选了要收起：tidying 正在收起 / waitingOnline 机器离线、上线后自动收起 / notTidied 收起结束后仍在会话列表里。
  tidying?: boolean; waitingOnline?: boolean; notTidied?: boolean
  // 云鸢判为已结束、机器离线：机器上线前不会自动收起，用户可以不等、现在移除。
  removeNow?: boolean
  lastNotice?: { kind: string; text: string; at: string }; archiveId?: string
}
export interface TaskListItem {
  id: string; title: string; status: 'active' | 'ended' | 'draft' | 'unhosted'; createdAt: string
  endedAt?: string; members: number
  kind?: 'companion' | 'shell' | 'ssh'; serverId?: string; machineId?: string
  /** 历史分组的排序时间（毫秒）：结束时 = 结束时间，之后每打开一次记成当时。只影响历史里的顺序，行上显示的仍是结束时间。 */
  historyAt?: number
  /** 成员在跑数（不含主对话）、正在启动 / 恢复的成员数（会话还没在跑）、等你的成员数；与「最多同时几路」同一口径。 */
  running: number; starting?: number; waiting: number
  /** 启动中成员的会话号：按会话号与实时会话去重（占位的会话一旦出现在会话列表里就不再算「启动中」）。 */
  startingSessionIds?: string[]
  /** 带代号的行动才有：代号作标题，简介给列表悬浮。 */
  codename?: string; brief?: string; dossierRevision?: number
}
export interface TaskEndCandidate {
  sessionId: string; role: string; title?: string; goal?: string; lane?: string; machineName?: string; agent?: string
  running?: boolean; defaultClose: boolean
  // running 在跑 / closed 已关闭 / resumable 已关闭但还能继续（收起后不能再继续）/ offline 机器离线
  state?: 'running' | 'closed' | 'resumable' | 'offline'
}
/** 一条没闭合的达成条件。自有条件带 state / progress / version（标达成时要用）；actions 是服务端此刻判定可做的就地处理。 */
export interface EndCriterionItem {
  id: string; kind: 'local' | 'robin'; title?: string
  projectId?: string; milestoneId?: string; code?: string
  state?: string; progress?: number; version?: number
  reason: string; actions: string[]
}
/** 结束门里一道没过的门。服务端只回码和结构化事实，文案按码查（endRefusal.ts）。 */
export interface EndBlocker {
  code: string; items?: EndCriterionItem[]
  path?: string; missing?: string[]; invalidItems?: number[]
  itemProblems?: { item: number; reason: string; text?: string; ref?: string }[]
  actions: string[]
}
/** 主对话此刻收不收得到消息；canAsk=false 时 reason 说明为什么（只影响「请主对话写」两个可选项，结束本身不依赖它）。 */
export interface MainReach { canAsk: boolean; reason?: string; machineId?: string; machineName?: string }
export interface TaskEndPreview {
  /** 与续接包同一次读取口径，包含已达成、转交和未达成判据；不可读时进度未知。 */
  bindingView?: import('./actionDossier').BindingView
  taskId: string; title: string
  /** ready 能结束 / blocked 有门没过 / ended 已结束。 */
  status: 'ready' | 'blocked' | 'ended'
  canEnd: boolean; blockers: EndBlocker[]; mainReach: MainReach; previewDigest?: string
  /** 结束后可收起的全部对话（在跑与否）。 */
  sessions: TaskEndCandidate[]
  endPending?: boolean
  /** 收尾请求没送到主对话：只带原因码（与 MainReach.reason 同一套词），界面按码出文案。 */
  endPendingFailed?: { reason: string }
}
export interface TaskEndRequest {
  reason: string; note: string; summary: 'self' | 'none'; close: string[]; idempotencyKey: string
  /** 本人明确选择「强制结束」（跳过所有没过的检查）时为 true；此时 summary 必须是 'none'。不选就不带这个字段。 */
  force?: boolean
}
/** 结束成功的回包；waitingOnline 是选了收起、但所在电脑离线、上线后才收起的对话。 */
export interface TaskEndResult { status: string; waitingOnline?: string[] }

/**
 * 结束相关的拒绝（HTTP 409 等）：服务端附带的结构化事实。界面只读这些字段、不按文案分支。
 * blockers 是没过的门（可能多道）；reason 是 main_unreachable 时主对话送不到的原因。
 */
export function endBlockersOf(e: unknown): EndBlocker[] {
  if (!(e instanceof TaskApiError)) return []
  const b = e.extra.blockers
  return Array.isArray(b) ? (b as EndBlocker[]) : []
}
export function endReachOf(e: unknown): MainReach | null {
  if (!(e instanceof TaskApiError)) return null
  const r = e.extra.mainReach as MainReach | undefined
  return r && typeof r === 'object' ? r : null
}
async function taskRequest<T>(path: string, body?: unknown): Promise<T> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockTasksApi.request(path, body) as Promise<T>
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks${path}`, {
      method: body === undefined ? 'GET' : 'POST', cache: 'no-store',
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    })
  } catch { throw new TaskApiError('network', 0) }
  if (!resp.ok) {
    const data = await resp.json().catch(() => ({}))
    throw new TaskApiError(data.error || `http_${resp.status}`, resp.status, data)
  }
  return resp.json() as Promise<T>
}
/** 行动记录列表：没结束的全部 + 最近结束的一页；endedNext 是接着往后取更早已结束行动的游标（缺省 / 空 = 没有更早的了）。 */
export type CompanionTaskList = TaskListItem[] & { endedNext?: string }

/** 一页更早已结束的行动记录（按结束时间从新到旧）。 */
export interface EndedTasksPage { items: TaskListItem[]; next: string }

// 行动列表两类同列（代号行动 + 轻量行动），显式要全部，不依赖服务端的默认范围（默认可能只返代号行动）。
const ALL_KINDS = { kind: 'all' }

export async function listCompanionTasks(): Promise<CompanionTaskList> {
  const [open, ended] = await Promise.all([
    taskRequest<CursorPage<TaskListItem>>(`?${cursorQuery({}, { state: 'open', ...ALL_KINDS })}`),
    taskRequest<CursorPage<TaskListItem>>(`?${cursorQuery({}, { state: 'ended', ...ALL_KINDS })}`),
  ])
  const list: CompanionTaskList = [...open.items, ...ended.items]
  list.endedNext = ended.next ?? ''
  return list
}

export async function listEndedCompanionTasks(after: string): Promise<EndedTasksPage> {
  const page = await taskRequest<CursorPage<TaskListItem>>(`?${cursorQuery({ after }, { state: 'ended', ...ALL_KINDS })}`)
  return { items: page.items, next: page.next ?? '' }
}
export function previewTaskEnd(id: string): Promise<TaskEndPreview> {
  return taskRequest(`/${encodeURIComponent(id)}/end-preview`)
}
export function prepareTaskEnd(id: string, request: TaskEndRequest): Promise<{ confirmationToken: string }> {
  return taskRequest(`/${encodeURIComponent(id)}/end`, request)
}
export function endTask(id: string, request: { confirmationToken: string }): Promise<TaskEndResult> {
  return taskRequest(`/${encodeURIComponent(id)}/end`, request)
}
/** 请主对话补写复盘：同一个键只送一次。送不到时抛 main_unreachable（reason 在 extra）。 */
export function askMainWriteRetro(id: string, key: string): Promise<{ status: string }> {
  return taskRequest(`/${encodeURIComponent(id)}/end/ask-retro`, { key })
}
/** 本人把一条自有条件标为「本人确认达成」（可附依据链接）或「放弃」（说明选填）；带版本号防并发。 */
export function resolveCriterion(
  id: string, cid: string,
  req: { resolution: 'met' | 'dropped' | 'handoff'; evidenceUrl?: string; note?: string; handoff?: { actionId: string; reason: string }; expectedVersion: number; key: string },
): Promise<unknown> {
  return taskRequest(`/${encodeURIComponent(id)}/criteria/${encodeURIComponent(cid)}/resolve`, req)
}
/** 本人把一条项目管理应用判据从本行动移出；项目管理应用里的判据本身不受影响。 */
export function removeCriterionRef(id: string, ref: { projectId: string; milestoneId: string; code: string }, key: string): Promise<unknown> {
  return taskRequest(`/${encodeURIComponent(id)}/criterion-refs/remove`, { ...ref, key })
}

/**
 * 结束单纯会话：一步完成，不问原因与收尾记录，直接收起这条会话。没有代号的行动服务端不查达成条件与复盘，
 * 这里只是把预览 → 确认票 → 结束三个请求连着走完（确认幂等：同一次点击同一个幂等键）。
 */
export async function endPlainSession(taskId: string): Promise<void> {
  const preview = await previewTaskEnd(taskId)
  const close = preview.sessions.filter((s) => s.defaultClose).map((s) => s.sessionId)
  const { confirmationToken } = await prepareTaskEnd(taskId, { reason: 'done', note: '', summary: 'none', close, idempotencyKey: crypto.randomUUID() })
  await endTask(taskId, { confirmationToken })
}

/** 结束后在等机器上线才收起的对话：用户不等了，现在移除。错误抛码（not_removable：已不是这种状态，刷新即可）。 */
export async function removeTaskMemberNow(taskId: string, sessionId: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockTasksApi.removeMemberNow(taskId, sessionId)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}/members/${encodeURIComponent(sessionId)}/remove-now`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}` },
      cache: 'no-store',
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { error?: unknown }
    throw new TaskApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status)
  }
}
