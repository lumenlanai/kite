import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { MessageKey } from '../i18n/messages'
import { mockWorkflowApi } from './workflowMock'
import type { ModelCatalogOption } from '../wire/modelKey'

// 受控工作流行动与行动模板。字段与 relay 的 workflow_types.go 逐字段对齐。
//
// 🔴 relay 只回码不回文案：错误、等人的原因、时间线事件一律是码，这里按码查文案，
// 认不出的码落到兜底句子——任何位置都不许漏出码本身。

export interface WorkflowRole {
  agent: string
  model?: string
  effort?: string
}

export interface WorkflowRoles {
  lead: WorkflowRole
  implementer: WorkflowRole
  ui: WorkflowRole
  qa: WorkflowRole
  qaByLead: boolean
}

export type WorkflowPRMode = 'per_task' | 'single' | 'none'

export interface WorkflowPolicy {
  planApproval: boolean
  maxTaskAttempts: number
  prMode: WorkflowPRMode
  taskTimeoutMinutes: number
  verifyCommandMinutes: number
  checkpointEvery: number
}

export interface WorkflowGuides {
  planning: string
  implementing: string
  checkpoint: string
  qa: string
}

export interface ActionTemplate {
  id: string
  name: string
  description: string
  builtin: boolean
  basedOn?: string
  roles: WorkflowRoles
  policy: WorkflowPolicy
  guides: WorkflowGuides
  revision: number
  updatedAt?: string
}

export type WorkflowStatus =
  | 'preparing'
  | 'planning'
  | 'awaiting_approval'
  | 'executing'
  | 'checkpoint'
  | 'qa'
  | 'finalizing'
  | 'waiting_user'
  | 'completed'
  | 'failed'
  | 'cancelled'

export type WorkflowTaskStatus =
  | 'pending'
  | 'running'
  | 'verifying'
  | 'committing'
  | 'publishing'
  | 'done'
  | 'failed'
  | 'superseded'

export interface WorkflowVerifyResult {
  command: string
  exitCode: number
  timedOut?: boolean
  durationMs: number
  outputTail?: string
}

export interface WorkflowTask {
  seq: number
  title: string
  kind: 'code' | 'ui'
  files?: string[]
  body: string
  verify: string[]
  checkpointAfter?: boolean
  planRevision: number
  status: WorkflowTaskStatus
  attempts: number
  redone?: boolean
  feedback?: string
  report?: { status: string; summary: string; concerns?: string; body?: string }
  lastVerify?: { passed: boolean; results?: WorkflowVerifyResult[]; at: string }
  agent?: string
  model?: string
  commit?: string
  noChanges?: boolean
  prUrl?: string
  prNote?: string
  startedAt?: string
  finishedAt?: string
}

export interface WorkflowPlan {
  revision: number
  origin: string
  title: string
  goal: string
  architecture: string
  globalConstraints: string[]
  reviewFocus: string[]
  tasks: WorkflowTask[]
  notes?: string
  createdAt: string
}

export interface WorkflowPending {
  /** 这一次等待的不透明标识：答复原样带回，对不上服务端就不执行。升级前落库的等待没有。 */
  id?: string
  kind: string
  code?: string
  question?: string
  taskSeq?: number
  since: string
}

export interface WorkflowRun {
  id: string
  title: string
  goal: string
  status: WorkflowStatus
  template: ActionTemplate
  /** 各角色这一次实际生效的配置；老服务端没有，按 template 快照读。 */
  effectiveRoles?: Partial<Record<WorkflowRoleKey, WorkflowEffectiveRole>>
  machineId: string
  repo: string
  worktree?: string
  actionDir?: string
  baseBranch?: string
  baseCommit?: string
  integrationBranch?: string
  hasOrigin?: boolean
  planRevision: number
  plan?: WorkflowPlan
  tasks: WorkflowTask[]
  checkpointDue?: { afterTask: number; reason: string; userNote?: string }
  pending?: WorkflowPending
  /** 进入「等人」之前的那一步：用户说「继续」时回到它。 */
  resumeStatus?: string
  qa?: { verdict: 'pass' | 'fail'; summary: string; findings?: string[]; at: string }
  qaFixRounds?: number
  finalPrUrl?: string
  finalNote?: string
  errorCode?: string
  createdAt: string
  updatedAt: string
  finishedAt?: string
  version: number
}

export interface WorkflowRunSummary {
  id: string
  title: string
  status: WorkflowStatus
  machineId: string
  templateName: string
  tasksDone: number
  tasksTotal: number
  pendingKind?: string
  createdAt: string
  updatedAt: string
  finishedAt?: string
}

export interface WorkflowEvent {
  seq: number
  at: string
  kind: string
  data?: Record<string, string>
}

export type WorkflowRoleKey = 'lead' | 'implementer' | 'ui' | 'qa'

/** 服务端回显的某个角色这一次实际生效的配置。 */
export interface WorkflowEffectiveRole {
  agent: string
  model?: string
  effort?: string
  /** 这个角色没有单独配置、实际由谁兼任（ui → implementer，qa → lead）。 */
  sameAs?: WorkflowRoleKey
}

export type WorkflowReplyAction = 'approve' | 'revise' | 'continue' | 'abort'

class WorkflowRequestError extends Error {
  code: string
  detail: Record<string, unknown>
  constructor(code: string, detail: Record<string, unknown>) {
    super(code)
    this.code = code
    this.detail = detail
  }
}

export function isWorkflowRunId(id: string | null | undefined): boolean {
  return typeof id === 'string' && id.startsWith('wf_')
}

export const WORKFLOW_TERMINAL: readonly WorkflowStatus[] = ['completed', 'failed', 'cancelled']
export const WORKFLOW_WAITING: readonly WorkflowStatus[] = ['awaiting_approval', 'waiting_user']

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = {
    ...(await authHeaders()),
    ...(init.body ? { 'Content-Type': 'application/json' } : {}),
    ...(init.headers ?? {}),
  }
  const resp = await fetch(`${config.apiBase}${path}`, { ...init, headers })
  if (!resp.ok) {
    let body: Record<string, unknown> = {}
    try {
      body = (await resp.json()) as Record<string, unknown>
    } catch {
      body = {}
    }
    const code = typeof body.error === 'string' && body.error ? body.error : `http_${resp.status}`
    throw new WorkflowRequestError(code, body)
  }
  return (await resp.json()) as T
}

/**
 * 某台机器上某一家能选的思考深度（服务端按那台机器上那个 CLI 自报的清单给）。
 * companion = 陪同主对话可选。空 = 只能用智能体默认。
 */
export interface EffortOption {
  defaultEffort?: string
  machineId: string
  agent: string
  online: boolean
  companion: string[]
  /**
   * 按模型给的档位（OpenCode）：模型原名 → 该模型可选的档位。非空时只按所选模型取（companion 对它无意义）；
   * 模型没有档位、或不在表里 = 不提供深度选择。缺省（Claude / Codex）= 沿用 companion。
   */
  modelEfforts?: Record<string, string[]>
}

/**
 * 某台机器上某一家起会话能选的模型（服务端按那台机器上那个 CLI 自报的清单给，模型名保留原名）。
 * models 为空 = 只能用智能体默认；upgradeRequired = 这一家本可选模型，但这台机器上的云鸢需要更新后才能选。
 */
export interface ModelOption {
  defaultModel?: string
  /**
   * relay 给的目录视图（与 models 同序同键）：逐项带显式 provider / providerLabel / label / group / planner。
   * 选择器只按这些字段分组与显示，不从取值里拆；缺 = 没有目录视图（只有 models 与 modelLabels），平铺原样显示。
   */
  modelOptions?: ModelCatalogOption[]
  machineId: string
  agent: string
  online: boolean
  models: string[]
  upgradeRequired: boolean
  /** 这一家属于开放选模型的家（服务端口径）。false = 界面不显示模型一栏；缺省按 true（只有新服务端才会给 modelOptions）。 */
  supported: boolean
  /**
   * 清单为空时「是没读过，还是读了没读成」：ok 有清单 / failed 读过但没读成（reason 是成因码）/ never 没读过。
   * 缺省按 never（老服务端不给）。界面只在 failed 时说「读不到」。
   */
  readState?: 'ok' | 'reading' | 'failed' | 'never'
  cliVersion?: string
  readAt?: string
  reason?: string
  /** 只填真机核实过的模型：autoPermission=false = 这个模型不支持权限档「自动」。缺 = 没核实，不下断言。 */
  modelNotes?: Record<string, { autoPermission?: boolean }>
  /** 只填真机核实过的模型：该模型自己的深度档位，空数组 = 不能调深度。缺 = 用这一家的整张清单。 */
  modelEfforts?: Record<string, string[]>
  /** 取值 → 后台给的显示名（例如 Opus 5.5）；缺 = 没有，界面原样显示取值。 */
  modelLabels?: Record<string, string>
}

/** 服务端支持的合同能力。没有这一项的老服务端：不显示深度选择、不带新字段。 */
export const CAPABILITY = {
  taskEffort: 'task.effort',
  handoffExpectedMain: 'task.handoffExpectedMain',
  taskModel: 'task.model',
} as const

/** 新建行动弹框要读的选项：服务端支持哪些合同、各机器上各智能体可选的思考深度与模型。 */
export interface ActionCreationOptions {
  capabilities: string[]
  effortOptions: EffortOption[]
  modelOptions: ModelOption[]
}

const strings = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x !== '') : [])

/** 把服务端给的 modelOptions 收成确定的形状：丢掉残缺行，models 去空去重。 */
export function parseModelOptions(raw: unknown): ModelOption[] {
  if (!Array.isArray(raw)) return []
  return raw
    .filter((o): o is Record<string, unknown> => !!o && typeof o === 'object' && typeof (o as Record<string, unknown>).machineId === 'string' && typeof (o as Record<string, unknown>).agent === 'string')
    .map((o) => ({
      machineId: o.machineId as string,
      agent: o.agent as string,
      online: o.online === true,
      models: [...new Set(strings(o.models))],
      ...(typeof o.defaultModel === 'string' && o.defaultModel ? { defaultModel: o.defaultModel } : {}),
      upgradeRequired: o.upgradeRequired === true,
      supported: o.supported !== false,
      readState: o.readState === 'ok' || o.readState === 'failed' || o.readState === 'reading' ? o.readState : 'never',
      reason: typeof o.reason === 'string' ? o.reason : '',
      cliVersion: typeof o.cliVersion === 'string' ? o.cliVersion : undefined,
      readAt: typeof o.readAt === 'string' ? o.readAt : undefined,
      ...parseModelLabels(o.modelLabels),
      ...parseModelFacts(o),
      ...parseModelCatalog(o.modelOptions),
    }))
}

function parseModelLabels(raw: unknown): Pick<ModelOption, 'modelLabels'> {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {}
  const out = Object.fromEntries(Object.entries(raw).filter((e): e is [string, string] => typeof e[1] === 'string' && e[1].trim() !== ''))
  return Object.keys(out).length ? { modelLabels: out } : {}
}

const text = (v: unknown): string => (typeof v === 'string' ? v.trim() : '')

function parseModelGroup(raw: unknown): ModelCatalogOption['group'] {
  if (!raw || typeof raw !== 'object') return undefined
  const g = raw as { key?: unknown; label?: unknown; note?: unknown }
  const key = text(g.key)
  if (!key) return undefined
  const pair = (v: unknown) => (v && typeof v === 'object' ? { zh: text((v as { zh?: unknown }).zh), en: text((v as { en?: unknown }).en) } : undefined)
  const label = pair(g.label) ?? { zh: '', en: '' }
  const note = pair(g.note)
  return { key, label, ...(note ? { note } : {}) }
}

/** 把服务端给的 modelOptions（目录视图）收成确定的形状：没有键的项丢掉，键去重；分组 / 厂商 / 显示名 / 规划模型原样带上，整张表为空就当没有。 */
function parseModelCatalog(raw: unknown): Pick<ModelOption, 'modelOptions'> {
  if (!Array.isArray(raw)) return {}
  const seen = new Set<string>()
  const out: ModelCatalogOption[] = []
  for (const o of raw) {
    if (!o || typeof o !== 'object') continue
    const r = o as Record<string, unknown>
    const key = text(r.key)
    if (!key || seen.has(key)) continue
    seen.add(key)
    const group = parseModelGroup(r.group)
    out.push({
      key,
      model: text(r.model) || key,
      ...(text(r.provider) ? { provider: text(r.provider) } : {}),
      ...(text(r.label) ? { label: text(r.label) } : {}),
      ...(text(r.providerLabel) ? { providerLabel: text(r.providerLabel) } : {}),
      ...(group ? { group } : {}),
      ...(text(r.planner) ? { planner: text(r.planner) } : {}),
    })
  }
  return out.length ? { modelOptions: out } : {}
}

/** 把服务端给的 modelEfforts 收成确定的形状：模型名 → 去空去重的档位；不是数组的项丢掉，整张表为空就当没有。 */
export function parseModelEfforts(raw: unknown): Record<string, string[]> | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined
  const out: Record<string, string[]> = {}
  for (const [model, levels] of Object.entries(raw as Record<string, unknown>)) {
    if (model && Array.isArray(levels)) out[model] = [...new Set(strings(levels))]
  }
  return Object.keys(out).length ? out : undefined
}

function parseModelFacts(o: Record<string, unknown>): Pick<ModelOption, 'modelNotes' | 'modelEfforts'> {
  const out: Pick<ModelOption, 'modelNotes' | 'modelEfforts'> = {}
  const notes = o.modelNotes
  if (notes && typeof notes === 'object' && !Array.isArray(notes)) {
    const kept: Record<string, { autoPermission?: boolean }> = {}
    for (const [model, v] of Object.entries(notes)) {
      if (v && typeof v === 'object' && typeof (v as { autoPermission?: unknown }).autoPermission === 'boolean') kept[model] = { autoPermission: (v as { autoPermission: boolean }).autoPermission }
    }
    if (Object.keys(kept).length) out.modelNotes = kept
  }
  const efforts = parseModelEfforts(o.modelEfforts)
  if (efforts) out.modelEfforts = efforts
  return out
}

/** 把服务端给的 effortOptions 收成确定的形状：丢掉残缺行。 */
export function parseEffortOptions(raw: unknown): EffortOption[] {
  return (Array.isArray(raw) ? raw : [])
    .filter((o): o is EffortOption => !!o && typeof o.machineId === 'string' && typeof o.agent === 'string')
    .map((o) => {
      const modelEfforts = parseModelEfforts(o.modelEfforts)
      return {
        machineId: o.machineId,
        agent: o.agent,
        online: o.online === true,
        companion: strings(o.companion),
        ...(typeof o.defaultEffort === 'string' && o.defaultEffort ? { defaultEffort: o.defaultEffort } : {}),
        ...(modelEfforts ? { modelEfforts } : {}),
      }
    })
}

let capabilitiesCache: Promise<string[]> | null = null

async function getActionCreationOptions(): Promise<ActionCreationOptions> {
  const raw = (config.mock ? await mockWorkflowApi.creationOptions() : await request('/action-templates')) as Partial<ActionCreationOptions>
  const capabilities = strings(raw.capabilities)
  capabilitiesCache = Promise.resolve(capabilities)
  return { capabilities, effortOptions: parseEffortOptions(raw.effortOptions), modelOptions: parseModelOptions(raw.modelOptions) }
}

/** 服务端能力（取一次缓存）；取不到按老服务端处理（空）。 */
export function actionCapabilities(): Promise<string[]> {
  if (!capabilitiesCache) {
    capabilitiesCache = getActionCreationOptions()
      .then((body) => body.capabilities)
      .catch(() => {
        capabilitiesCache = null
        return []
      })
  }
  return capabilitiesCache
}

export interface WorkflowRunPage {
  items: WorkflowRunSummary[]
  /** 下一页的游标，空 = 到底（open 一次给全，恒为空）。 */
  next: string
}

/**
 * 行动列表按页取：open = 还没到终态的（少数，一次给全）；ended = 到了终态的，最近更新的在前，next 取下一页。
 * 旧版 relay 不认 state，整份回在 runs 里：这里按终态自己分，不翻页。
 */
export async function listWorkflowRuns(state: 'open' | 'ended', after = ''): Promise<WorkflowRunPage> {
  if (config.mock) return mockWorkflowApi.listRuns(state, after)
  const q = new URLSearchParams({ state })
  if (after) q.set('after', after)
  const body = await request<{ items?: WorkflowRunSummary[]; next?: string; runs?: WorkflowRunSummary[] }>(`/workflows?${q.toString()}`)
  if (body.items) return { items: body.items, next: body.next ?? '' }
  const ended = (run: WorkflowRunSummary) => WORKFLOW_TERMINAL.includes(run.status)
  return { items: (body.runs ?? []).filter((run) => ended(run) === (state === 'ended')), next: '' }
}

// 服务端把各角色的生效配置放在响应顶层 effective（与 run 并列）：并进 run，界面只认一处。
function withEffective(run: WorkflowRun, effective: WorkflowRun['effectiveRoles'] | undefined): WorkflowRun {
  return effective && typeof effective === 'object' ? { ...run, effectiveRoles: effective } : run
}

export async function getWorkflow(id: string): Promise<{ run: WorkflowRun; events: WorkflowEvent[] }> {
  if (config.mock) return mockWorkflowApi.get(id)
  const body = await request<{ run: WorkflowRun; events: WorkflowEvent[]; effective?: WorkflowRun['effectiveRoles'] }>(
    `/workflows/${encodeURIComponent(id)}`,
  )
  return { run: withEffective(body.run, body.effective), events: body.events ?? [] }
}

export async function getWorkflowPlans(id: string): Promise<WorkflowPlan[]> {
  if (config.mock) return mockWorkflowApi.plans(id)
  const body = await request<{ plans: WorkflowPlan[] }>(`/workflows/${encodeURIComponent(id)}/plans`)
  return body.plans ?? []
}

export async function cancelWorkflow(id: string): Promise<WorkflowRun> {
  if (config.mock) return mockWorkflowApi.cancel(id)
  const body = await request<{ run: WorkflowRun }>(`/workflows/${encodeURIComponent(id)}/cancel`, { method: 'POST' })
  return body.run
}

// ── 码 → 文案 ─────────────────────────────────────────────────────────────

const START_ERRORS: Record<string, MessageKey> = {
  managed_action_unavailable: 'workflow.error.managedUnavailable',
  workflow_not_found: 'workflow.error.notFound',
  workflow_finished: 'workflow.error.finished',
  workflow_not_waiting: 'workflow.error.notWaiting',
  workflow_conflict: 'workflow.error.conflict',
  invalid_reply: 'workflow.error.invalidReply',
  note_required: 'workflow.error.noteRequired',
  decision_stale: 'workflow.error.decisionStale',
  // 网页是账号本人，正常碰不到下面三个；碰到了也说人话。
  pending_required: 'workflow.error.decisionStale',
  human_identity_required: 'workflow.error.humanRequired',
  human_reply_required: 'workflow.error.humanRequired',
}

export function workflowErrorKey(error: unknown): MessageKey {
  if (error instanceof WorkflowRequestError) {
    return START_ERRORS[error.code] ?? 'workflow.error.generic'
  }
  return 'workflow.error.generic'
}

export const WORKFLOW_STATUS_KEYS: Record<WorkflowStatus, MessageKey> = {
  preparing: 'workflow.status.preparing',
  planning: 'workflow.status.planning',
  awaiting_approval: 'workflow.status.awaitingApproval',
  executing: 'workflow.status.executing',
  checkpoint: 'workflow.status.checkpoint',
  qa: 'workflow.status.qa',
  finalizing: 'workflow.status.finalizing',
  waiting_user: 'workflow.status.waitingUser',
  completed: 'workflow.status.completed',
  failed: 'workflow.status.failed',
  cancelled: 'workflow.status.cancelled',
}

export const WORKFLOW_TASK_STATUS_KEYS: Record<WorkflowTaskStatus, MessageKey> = {
  pending: 'workflow.task.pending',
  running: 'workflow.task.running',
  verifying: 'workflow.task.verifying',
  committing: 'workflow.task.committing',
  publishing: 'workflow.task.publishing',
  done: 'workflow.task.done',
  failed: 'workflow.task.failed',
  superseded: 'workflow.task.superseded',
}

export const WORKFLOW_WAIT_KEYS: Record<string, MessageKey> = {
  approve_plan: 'workflow.wait.approvePlan',
  ask_user: 'workflow.wait.askUser',
  attempts_exhausted: 'workflow.wait.attemptsExhausted',
  plan_invalid: 'workflow.wait.planInvalid',
  qa_exhausted: 'workflow.wait.qaExhausted',
  call_failed: 'workflow.wait.callFailed',
  machine_unavailable: 'workflow.wait.machineUnavailable',
  workdir_failed: 'workflow.wait.workdirFailed',
  resume_exhausted: 'workflow.wait.resumeExhausted',
  plan_blocked: 'workflow.wait.planBlocked',
  stalled: 'workflow.wait.stalled',
}

export const WORKFLOW_FAIL_KEYS: Record<string, MessageKey> = {
  aborted_by_lead: 'workflow.fail.abortedByLead',
  aborted_by_user: 'workflow.fail.abortedByUser',
  workdir_not_git: 'workflow.fail.notGit',
  workdir_no_commit: 'workflow.fail.noCommit',
  workdir_repo_rejected: 'workflow.fail.repoRejected',
  workdir_invalid_request: 'workflow.fail.generic',
}

export const WORKFLOW_PR_NOTE_KEYS: Record<string, MessageKey> = {
  pr_skipped_no_origin: 'workflow.prNote.noOrigin',
  pr_skipped_no_gh: 'workflow.prNote.noGh',
  pr_skipped_no_base: 'workflow.prNote.noBase',
  pr_failed: 'workflow.prNote.failed',
  push_failed: 'workflow.prNote.pushFailed',
}

export const WORKFLOW_CHECKPOINT_REASON_KEYS: Record<string, MessageKey> = {
  first_task: 'workflow.checkpointReason.firstTask',
  planned: 'workflow.checkpointReason.planned',
  attempts_exhausted: 'workflow.checkpointReason.attemptsExhausted',
  interval: 'workflow.checkpointReason.interval',
  user_reply: 'workflow.checkpointReason.userReply',
  verify_unrunnable: 'workflow.checkpointReason.verifyUnrunnable',
  executor_blocked: 'workflow.checkpointReason.executorBlocked',
}

export const WORKFLOW_DECISION_KEYS: Record<string, MessageKey> = {
  continue: 'workflow.decision.continue',
  revise: 'workflow.decision.revise',
  redo: 'workflow.decision.redo',
  ask_user: 'workflow.decision.askUser',
  abort: 'workflow.decision.abort',
}

export const WORKFLOW_EVENT_KEYS: Record<string, MessageKey> = {
  created: 'workflow.event.created',
  prepared: 'workflow.event.prepared',
  plan_ready: 'workflow.event.planReady',
  plan_shape_rejected: 'workflow.event.planRejected',
  plan_revised: 'workflow.event.planRevised',
  task_started: 'workflow.event.taskStarted',
  task_reported: 'workflow.event.taskReported',
  task_verified: 'workflow.event.taskVerified',
  task_done: 'workflow.event.taskDone',
  task_retry: 'workflow.event.taskRetry',
  checkpoint: 'workflow.event.checkpoint',
  qa: 'workflow.event.qa',
  finalized: 'workflow.event.finalized',
  user_replied: 'workflow.event.userReplied',
  resumed: 'workflow.event.resumed',
  completed: 'workflow.event.completed',
  failed: 'workflow.event.failed',
  cancelled: 'workflow.event.cancelled',
  cleanup_failed: 'workflow.event.cleanupFailed',
  unapplied_option: 'workflow.event.unappliedOption',
  plan_blocked: 'workflow.event.planBlocked',
  stalled: 'workflow.event.stalled',
}
