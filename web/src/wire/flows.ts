// Release flows and test environments. Mirrors wire/flows.go field by field.
import type { LocalText, Money, OpsActor, OpsPreview } from './events'

export interface FlowRunEvent { runId: string; rev: number; state: FlowRunState; stepId?: string; installs?: string[]; missed?: boolean }

export type FlowKind = 'release' | 'environment'
export type FlowStepKind = 'tool' | 'entry' | 'check' | 'hold' | 'confirm'
export type FlowRunState =
  | 'awaiting_approval' | 'running' | 'paused' | 'finishing' | 'succeeded' | 'failed'
  | 'undone' | 'stopped' | 'rejected' | 'expired' | 'stale' | 'cleanup_failed'
export type FlowStepState = 'pending' | 'running' | 'done' | 'failed' | 'unknown' | 'skipped'
export type FlowReason =
  | 'step_failed' | 'step_timed_out' | 'check_mismatch' | 'result_unknown' | 'over_budget' | 'price_unknown'
  | 'plugin_changed' | 'dependency_blocked' | 'target_not_owned' | 'policy_denied' | 'machine_offline'
  | 'script_mismatch' | 'resource_lost' | 'needs_person' | 'by_user' | 'by_agent'
  | 'vendor_unreachable' | 'release_overdue'
export type FlowAction =
  | 'pause' | 'resume' | 'stop' | 'retry' | 'end_hold' | 'request_undo'
  | 'applied' | 'not_applied' | 'handled' | 'console_checked'
export type FlowGrantState = 'active' | 'changed' | 'used_up' | 'expired' | 'revoked'

export interface FlowDefinition {
  schema: number
  product: FlowProduct
  kind: FlowKind
  inputs: FlowInput[]
  limits: FlowLimits
  preflight?: FlowPreflight[]
  steps: FlowStep[]
  undo: FlowStep[]
  always: FlowStep[]
}
export interface FlowProduct { id: string; name: string }
export interface FlowInput { id: string; label: LocalText; role?: 'version'; pattern?: string }
export interface FlowLimits { cost: Money; minutes: number }
export interface FlowPreflight { id: string; label: LocalText; check: FlowCheck }
export interface FlowStep {
  id: string
  label: LocalText
  kind: FlowStepKind
  tool?: FlowTool
  entry?: FlowEntry
  check?: FlowCheck
  hold?: FlowHold
  timeoutSec: number
  retry?: number
  onFail?: 'pause' | 'undo' | 'finish'
}
export interface FlowTool { plugin: string; name: string; args?: unknown; cap?: Money; maxMinutes?: number; deletes?: FlowDeletes }
export interface FlowDeletes { kinds: string[]; max: number }
export interface FlowEntry { machine: string; entry: string; mode?: string; args?: unknown; script: FlowScript }
export interface FlowScript { path: string; commit: string; sha256: string }
export interface FlowCheck { tool?: FlowTool; url?: string; path: string; equals: unknown; everySec?: number; failOn?: FlowFailOn }
export interface FlowFailOn { path: string; in: unknown[] }
export interface FlowHold { maxMinutes: number; while?: FlowCheck; address?: unknown }

export interface Flow {
  flowId: string
  app: string
  product: FlowProduct
  kind: FlowKind
  name: string
  version: number
  updatedAt: string
  lastRun?: FlowRunSummary
}
export interface FlowVersion {
  flowId: string
  version: number
  digest: string
  note: string
  author: OpsActor
  createdAt: string
  definition: FlowDefinition
  problems?: FlowProblem[]
}
export interface FlowProblem { stepId: string; field: string; code: string }
export interface FlowDiff { against: number; steps: FlowStepDiff[]; scripts: FlowScriptDiff[] }
export interface FlowStepDiff { stepId: string; label: LocalText; change: 'added' | 'removed' | 'changed'; lines: string[] }
export interface FlowScriptDiff { path: string; patch: string }
export interface FlowPlan {
  planDigest: string
  flowId: string
  version: number
  inputs: Record<string, string>
  asks: FlowAsk[]
  steps: FlowPlanStep[]
  cap: FlowCap
  keeps: LocalText[]
  diff?: FlowDiff
  blockers: FlowBlocker[]
  releasedBefore: boolean
  grantMatched: boolean
}
export interface FlowPlanStep { stepId: string; label: LocalText; kind: FlowStepKind; risk: string }
export interface FlowCap { total: Money; compute: Money; disk: Money; traffic: Money; maxMinutes: number; trafficBasis: LocalText }
export interface FlowBlocker { stepId?: string; code: string; reason: LocalText; next?: FlowBlockerNext }
export interface FlowBlockerNext { kind: string; params?: Record<string, string> }
export interface FlowAsk {
  stepId: string
  label: LocalText
  risk: string
  serviceName: string
  preview?: OpsPreview
  cap?: Money
  target?: string
  separate: boolean
  deletes?: FlowDeletes
}
export interface FlowRunSummary {
  runId: string
  flowId: string
  app: string
  product: FlowProduct
  kind: FlowKind
  versionLabel: string
  state: FlowRunState
  code?: FlowReason
  rev: number
  startedAt?: string
  finishedAt?: string
  by: OpsActor
  ready: boolean
  current?: FlowRunCurrent
}
export interface FlowRunCurrent {
  stepId: string
  label: LocalText
  kind: FlowStepKind
  state: FlowStepState
  code?: FlowReason
  reason?: LocalText
  next?: LocalText
  index: number
  total: number
  actions: FlowAction[]
  /** The user can do something on the web that the reader cannot. */
  needsUser: boolean
  releaseAt?: string
  address?: string
  /** Set when the backend reports the failing step’s exit code. */
  exitCode?: number
}
export interface FlowRun extends FlowRunSummary {
  plan?: FlowPlan
  steps: FlowStepView[]
  outcome?: string
  spentEstimate: Money
  deadline?: string
  releaseAt?: string
  address?: string
  eventsNext: number
  notifySession?: string
  decisionId?: string
  actions: FlowAction[]
  /** As in FlowRunCurrent. */
  needsUser: boolean
}
export interface FlowStepView {
  stepId: string
  label: LocalText
  kind: FlowStepKind
  state: FlowStepState
  code?: FlowReason
  reason?: LocalText
  next?: LocalText
  attempt: number
  startedAt?: string
  finishedAt?: string
  callId?: string
  tail?: string
  /** Set when the backend reports the exit code of this step. */
  exitCode?: number
}
export interface FlowEvent { seq: number; at: string; stepId: string; level: string; text: string; /** Set when an event carries the exit code. */ exitCode?: number }
export interface FlowGrant {
  grantId: string
  flowId: string
  flowVersion: number
  baseRunId: string
  versions: string
  maxRuns: number
  usedRuns: number
  cap: Money
  expiresAt: string
  state: FlowGrantState
}

// A card of a run is a decision of kind "flow_run"; its context is one of these.
// Only POST /v1/flow-runs/:id/decide answers it, with the digest it carries.
export interface FlowRunCard {
  action: 'run'
  runId: string
  planDigest: string
  product: FlowProduct
  kind: FlowKind
  versionLabel: string
  cap: FlowCap
  steps: FlowCardStep[]
  deletes?: FlowDeletes
  machines: string[]
  changes?: number
  releasedBefore: boolean
  expiresAt: string
}
export interface FlowCardStep {
  stepId: string
  group: 'steps' | 'undo' | 'always'
  label: LocalText
  kind: FlowStepKind
  risk: string
  serviceName: string
  target?: string
  cap?: Money
  deletes?: FlowDeletes
  separate: boolean
}
export interface FlowConfirmCard {
  action: 'confirm'
  runId: string
  planDigest: string
  product: FlowProduct
  kind: FlowKind
  versionLabel: string
  stepId: string
  label: LocalText
  expiresAt: string
}

/** Asks whether to roll a run back. */
export interface FlowUndoCard { action: 'request_undo'; runId: string; planDigest: string }
export type FlowCard = FlowRunCard | FlowConfirmCard | FlowUndoCard

export interface FlowPage { flows: Flow[]; next?: string }
export interface FlowDetail { flow: Flow; current: FlowVersion; diff?: FlowDiff }
export interface FlowRunPage { runs: FlowRunSummary[]; next?: string }
export interface FlowEventPage { events: FlowEvent[]; next: number; more: boolean }
export interface FlowGrantList { grants: FlowGrant[] }

export interface SaveFlow {
  flowId?: string
  baseVersion?: number
  app: string
  name: string
  note: string
  definition: FlowDefinition
  scripts?: Record<string, string>
}
export interface RunInput { flowId: string; version?: number; inputs: Record<string, string> }
export interface RequestRun {
  flowId: string
  version: number
  inputs: Record<string, string>
  planDigest: string
  idempotencyKey: string
  notifySession?: string
}
export interface FlowDecision { planDigest: string; approve: boolean }
export interface FlowControl { action: FlowAction; expectedRev: number }
export interface FlowGrantRequest { runId: string; versions: string; maxRuns: number; cap: Money; days: number }
export interface FlowErrorResponse {
  code: string
  problems?: FlowProblem[]
  version?: number
  changed?: string[]
  blockers?: FlowBlocker[]
  run?: FlowRunSummary
  state?: FlowRunState
  rev?: number
  actions?: FlowAction[]
  serviceName?: string
  reason?: string
}
