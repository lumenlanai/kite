// 「产品交付」界面用到的数据形状。界面只认这些形状，不关心数据从哪里来。
import type { LocalText } from '../../src/wire/events'

export type StepKey =
  | 'setup' | 'plan' | 'develop' | 'candidate' | 'draft' | 'sameSession' | 'confirm' | 'rejected' | 'environment' | 'verify' | 'review'
  | 'supplement' | 'passed' | 'releasable' | 'mismatch' | 'blocked' | 'fix' | 'reflow' | 'done'

/** 主按钮与次按钮能做的事。 */
export type DeliveryAct =
  | 'mapProjects' | 'writeMilestone' | 'startDev' | 'openSession' | 'enterCandidate' | 'startAcceptance' | 'separate' | 'openPlan' | 'enterEnvironment'
  | 'openReview' | 'release' | 'fixFirst' | 'reaccept' | 'recordFixes' | 'createFix' | 'supplement' | 'startFix' | 'viewRelease' | 'retry'

/** 要求：里程碑里的一条。 */
export interface DeliveryRequirement { id: string; text: LocalText; met: boolean; handoff?: LocalText }

export type SessionState = 'waiting' | 'running' | 'stalled' | 'offline' | 'idle' | 'ended' | 'unavailable'
export type WaitReason = 'answer' | 'approval' | 'choice' | 'result'
export interface OutputLine { seq: number; kind: 'say' | 'do' | 'ask'; text: LocalText }
export interface DeliverySession {
  id: string
  title: LocalText
  agent: string
  machine: LocalText
  role: 'plan' | 'dev' | 'accept'
  /** 在做哪几条要求；没写明就是空的 */
  covers: string[]
  state: SessionState
  reason?: WaitReason
  /** 处在这个状态多少分钟了 */
  minutes: number
  /** 最近的输出，旧的在前；读不出内容的智能体给 null */
  lines: OutputLine[] | null
}
/** 对话之外要用户处理的事；停下来等人的对话由界面自己并进来。 */
export interface DeliveryTodo { id: string; title: LocalText; from: LocalText; sessionId?: string; minutes: number }

export interface DeliveryPull { id: string; title: LocalText; state: 'draft' | 'open' | 'merged' | 'closed'; at: LocalText; covers: string[] }
export interface DeliveryPackage { id: string; name: string; size: string }
export interface DeliveryFile { id: string; folder: LocalText; name: string; kind: 'text' | 'image'; size: string; at: LocalText; covers: string[] }

export type ItemStatus = 'todo' | 'missing' | 'submitted' | 'passed' | 'failed' | 'unknown'
export interface DeliveryItem { id: string; title: LocalText; redline: boolean; status: ItemStatus; materials: number; requirement?: string }
export interface DeliveryFix {
  id: string
  title: LocalText
  /** 怎样算修好 */
  done: LocalText
  redline: boolean
  status: 'unrecorded' | 'recorded' | 'fixed'
}
export interface DeliveryRound {
  id: string
  at: LocalText
  version: string
  candidate: string
  passed: number
  total: number
  result: 'passed' | 'failed' | 'unknown' | 'open' | 'released'
  items: DeliveryItem[]
}
export type Source = 'robin' | 'flicker' | 'github' | 'kite'
export interface DeliveryVersion {
  version: string
  step: StepKey
  goal?: LocalText
  requirements: DeliveryRequirement[]
  /** 最近七天每天新达成几条要求，最后一个是今天。 */
  daily?: number[]
  sessions: DeliverySession[]
  todos: DeliveryTodo[]
  pulls: DeliveryPull[]
  packages: DeliveryPackage[]
  files: DeliveryFile[]
  items: DeliveryItem[]
  fixes: DeliveryFix[]
  history: DeliveryRound[]
  candidate?: string
  candidateAt?: LocalText
  releasedAt?: LocalText
  /** 要修 / 还差 / 下不了结论的条数 */
  n?: number
  /** 要修的条目记到哪里 */
  target?: string
  noRecord?: boolean
  /** 没有关联代码仓：看不到合并请求和安装包 */
  noRepo?: boolean
  /** 已有更新的版本，只能查看 */
  superseded?: boolean
  /** 读不到的来源；给了时间表示仍显示那时的内容 */
  failed?: Partial<Record<Source, LocalText | true>>
  loading?: boolean
}
export interface DeliveryProduct {
  id: string
  name: LocalText
  milestoneProject: string
  acceptanceProject: string
  repo: string
  branchPattern: string
  candidatePattern: string
  releasePattern: string
  environmentUrl: string
  versions: DeliveryVersion[]
}
export type DependencyState = 'missing' | 'not_in_catalog' | 'untrusted' | 'outdated' | 'disabled' | 'machine_offline' | 'not_connected' | 'tools_missing' | 'ready'
export interface DeliveryDependency {
  id: string
  name: LocalText
  optional: boolean
  state: DependencyState
  machine?: string
  missing?: LocalText[]
}
export interface DeliveryChoices {
  milestone: { value: string; label: string }[]
  acceptance: { value: string; label: string }[]
  repo: { value: string; label: string }[]
}
/** 弹框保存出来的内容。 */
export type DeliverySave =
  | { kind: 'product'; id?: string; value: Omit<DeliveryProduct, 'id' | 'versions' | 'name'> & { name: string } }
  | { kind: 'candidate'; candidate: string; commit: string }
  | { kind: 'environment'; url: string }
  | { kind: 'fixes'; target: string; items: { id: string; text: string }[] }
/** 请云鸢打开的地方。应用只请求打开，不替用户执行。 */
export type DeliveryOpen =
  | { kind: 'session'; id: string }
  | { kind: 'todo'; id: string }
  | { kind: 'newSession'; requirement: string }
  | { kind: 'link'; requirement?: string }
  | { kind: 'file'; file: DeliveryFile }
  | { kind: 'pull' | 'package' | 'item'; id: string }
