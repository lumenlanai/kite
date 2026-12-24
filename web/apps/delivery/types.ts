// 「产品交付」界面用到的数据形状。界面只认这些形状，不关心数据从哪里来。
import type { LocalText } from '../../src/wire/events'

export type StepKey =
  | 'setup' | 'plan' | 'startDev' | 'developing' | 'candidate' | 'draft' | 'confirm' | 'rejected' | 'environment' | 'verify' | 'review'
  | 'supplement' | 'passed' | 'releasable' | 'mismatch' | 'blocked' | 'fix' | 'reflow' | 'done' | 'unreachable'

/** 主按钮与次按钮能做的事。 */
export type DeliveryAct =
  | 'mapProjects' | 'writeMilestone' | 'startDev' | 'openSession' | 'enterCandidate' | 'startAcceptance' | 'openPlan' | 'enterEnvironment'
  | 'openReview' | 'release' | 'fixFirst' | 'reaccept' | 'recordFixes' | 'createFix' | 'supplement' | 'startFix' | 'viewRelease' | 'retry'

export type ItemStatus = 'todo' | 'missing' | 'submitted' | 'passed' | 'failed' | 'unknown'
export interface DeliveryItem {
  id: string
  title: LocalText
  redline: boolean
  status: ItemStatus
  materials: number
  by?: 'accept' | 'dev'
}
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
}
export interface DeliveryVersion {
  version: string
  step: StepKey
  criteria: number
  redlines: number
  candidate?: string
  candidateAt?: LocalText
  releasedAt?: LocalText
  /** 要修 / 还差 / 下不了结论的条数 */
  n?: number
  /** 由开发对话提交的条数 */
  byDev?: number
  /** 要修的条目记到哪里 */
  target?: string
  /** 读不到的来源 */
  source?: LocalText
  noRecord?: boolean
  /** 已有更新的版本，只能查看 */
  superseded?: boolean
  items: DeliveryItem[]
  fixes: DeliveryFix[]
  history: DeliveryRound[]
}
export interface DeliveryProduct {
  id: string
  name: LocalText
  milestoneProject: string
  acceptanceProject: string
  repo: string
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
