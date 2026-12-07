// 项目的数据形状里核心也要读的那几个：行动页的项目页签、依赖弹框、验收标准里的项目名。
// 从 api/projects.ts 原样搬来，字段与服务端逐字段一致；api/projects.ts 照旧把它们转出去，调用方不用改。

export type ProjectsState = 'connected' | 'not_connected' | 'denied' | 'unavailable' | 'not_found'

/** 等你处理计入的几类（与 relay、智能体工具同一口径）。 */
export const WAITING_KINDS = ['proposal_pending', 'decision_open', 'gate_awaiting', 'loop_stopped', 'plan_blocked', 'pipeline_failed'] as const
export type WaitingKind = (typeof WAITING_KINDS)[number]

export interface ProjectSummary {
  id: string
  name: string
  brief?: string
  repo?: string
  health?: string
  waiting: Partial<Record<WaitingKind, number>>
  waitingTotal: number
}

export interface ProjectCriterion {
  code: string
  text: string
  met: boolean
  /** 达成时项目管理应用记下的证据引用。 */
  evidence?: string[]
  /** 没达成、已转交时，接手的里程碑编号。 */
  handoffTo?: string
}

export type MilestoneStatus = 'planned' | 'active' | 'closed'

export interface ProjectMilestone {
  id: string
  name: string
  goal?: string
  status: MilestoneStatus
  seq: number
  /** 项目管理应用里的父里程碑（x.y.z 修复版挂在 x.y 下）；顶层没有。 */
  parentId?: string
  openedAt?: string
  closedAt?: string
  met: number
  /** 没达成、已转交给别的里程碑的判据条数。 */
  handedOff: number
  total: number
  criteria: ProjectCriterion[]
}

export type PlanStatus = 'todo' | 'in_progress' | 'blocked' | 'done'

/** 里程碑下的一条推进计划（relay 已按「在做 → 卡住 → 没开始 → 做完」排好）。 */
export interface PlanItem {
  id: string
  title: string
  status: PlanStatus | string
  /** 这条活的验收项条数。 */
  acceptance: number
}

export interface AcceptanceItem {
  id: string
  statement: string
  /** 验收应用按材料算出的结论：passed | failed | pending | blocked | needs_user_action | evidence_missing。 */
  status: string
  evidenceCount: number
  redline?: boolean
  afterRelease?: boolean
}

/** 验收现在能看到什么：unreadable 没读到（原因看 state / app）；unlinked 验收应用里没有对应项目；version_missing 这个项目在验收应用里根本没有在验的版本；not_in_acceptance 验收应用在验的是别的版本、选中的这一版不在验收中（version 是请求的那一版）；no_criteria 这一版还没有验收项；ready 有验收项。 */
export type AcceptancePhase = 'unreadable' | 'unlinked' | 'version_missing' | 'not_in_acceptance' | 'no_criteria' | 'ready'

export interface ProjectAcceptance {
  state: ProjectsState
  phase: AcceptancePhase
  /** state 不是 connected 时是哪一边没读到。 */
  app?: 'robin' | 'flicker'
  linked: boolean
  project?: string
  name?: string
  version?: string
  started: boolean
  passed: number
  failed: number
  total: number
  items: AcceptanceItem[]
}
