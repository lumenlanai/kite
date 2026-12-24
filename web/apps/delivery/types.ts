// 「产品交付」界面用到的数据形状。界面只认这些形状，不关心数据从哪里来。
import type { LocalText } from '../../src/wire/events'

export type StepKey =
  | 'setup' | 'plan' | 'develop' | 'candidate' | 'draft' | 'sameSession' | 'confirm' | 'rejected' | 'environment' | 'verify' | 'review'
  | 'supplement' | 'passed' | 'releasable' | 'mismatch' | 'blocked' | 'fix' | 'reflow' | 'done'

/** 主按钮与次按钮能做的事。 */
export type DeliveryAct =
  | 'mapProjects' | 'writeMilestone' | 'startDev' | 'openSession' | 'enterCandidate' | 'startAcceptance' | 'separate' | 'openPlan' | 'enterEnvironment'
  | 'openReview' | 'connectRepo' | 'release' | 'fixFirst' | 'reaccept' | 'recordFixes' | 'createFix' | 'supplement' | 'startFix' | 'viewRelease' | 'retry'

/** 要求：里程碑里的一条。 */
export interface DeliveryRequirement {
  id: string
  text: LocalText
  met: boolean
  handoff?: LocalText
  /** 什么时候达成的；没有记录就不写 */
  at?: LocalText
  /** 达成时附的依据；是 https 链接才可点 */
  evidence?: string
}

export type SessionState = 'waiting' | 'running' | 'stalled' | 'offline' | 'idle' | 'ended' | 'unavailable'
export type WaitReason = 'answer' | 'approval' | 'choice' | 'result'
export interface OutputLine { seq: number; kind: 'say' | 'do' | 'ask'; text: LocalText }
export interface DeliverySession {
  id: string
  title: LocalText
  agent: string
  machine: LocalText
  role: 'plan' | 'dev' | 'accept'
  /** 在做哪几条要求：要求的编号，或它下面更细的编号（「C3.1」算「C3」的）；没写明就是空的 */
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
export interface DeliveryFile { id: string; folder: LocalText; name: string; kind: 'text' | 'image' | 'other'; size: string; at: LocalText; covers: string[] }

export type ItemStatus = 'todo' | 'missing' | 'submitted' | 'passed' | 'failed' | 'unknown'
/** earlier：旧方案里的条目，已经没有原文，只剩结果。 */
export interface DeliveryItem { id: string; title: LocalText; earlier?: boolean; redline: boolean; status: ItemStatus; materials: number; /** 对应哪条要求，写法同 covers */ requirement?: string }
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
  /** 里程碑已经建好；要求还是空的，就是「还没写要求」，没有这一项就是连里程碑都没有 */
  hasMilestone?: boolean
  requirements: DeliveryRequirement[]
  /** 最近七天每天新达成几条要求，最后一个是今天。 */
  daily?: number[]
  sessions: DeliverySession[]
  todos: DeliveryTodo[]
  /** 要处理的没有取全 */
  todosMore?: boolean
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
  /** 用户没有允许这个应用看的内容 */
  denied?: { sessions?: boolean; files?: boolean }
}
/** 历程上的一版。先有骨架（版本号、名称、状态），日期可以晚到；没有日期就是没有，界面不猜。 */
export interface DeliveryMilestone {
  id: string
  /** 三段版本号，如 v0.52.0；末段不是 0 的算修复版 */
  version: string
  /** 只有发布记录的版本没有名称、目标和条数 */
  name?: LocalText
  goal?: LocalText
  status: 'planned' | 'active' | 'released' | 'abandoned'
  met?: number
  /** 全部条数，含转走的 */
  total?: number
  /** 其中转到别的版本的条数 */
  handedOff?: number
  /** 发布的日子，YYYY-MM-DD，按用户所在时区 */
  releasedAt?: string
}
export interface DeliveryJourney {
  items: DeliveryMilestone[]
  loading?: boolean
  failed?: boolean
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
  /** 第一个是当前版本；其余按需取，至少要有正在看的那一版 */
  versions: DeliveryVersion[]
  journey: DeliveryJourney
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
  | { kind: 'product'; id?: string; value: Omit<DeliveryProduct, 'id' | 'versions' | 'name' | 'journey'> & { name: string } }
  | { kind: 'candidate'; candidate: string; commit: string }
  | { kind: 'environment'; url: string }
  | { kind: 'fixes'; target: string; items: { id: string; text: string }[] }
/** 请云鸢打开的地方。应用只请求打开，不替用户执行。 */
export type DeliveryOpen =
  | { kind: 'session'; id: string }
  | { kind: 'todo'; id: string }
  | { kind: 'newSession'; requirement?: string }
  | { kind: 'link'; requirement?: string }
  | { kind: 'file'; file: DeliveryFile }
  | { kind: 'pull' | 'package' | 'item' | 'round'; id: string }
  | { kind: 'evidence'; url: string }
  | { kind: 'permissions' }

export type Page = 'sessions' | 'reqs' | 'output' | 'accept'
/** 历程和四个里层页同一层，但不属于某一版 */
export type Place = Page | 'journey'
export type OutputKind = 'pulls' | 'packages' | 'files'
/** 现在停在哪里：能写成地址，刷新、后退都回到原处。没有 page 就是首页，有 id 就是第三层。 */
export interface DeliveryPlace {
  product: string
  version: string
  page?: Place
  /** 要求页的「修复」、验收页的「历史」 */
  tab?: 'fixes' | 'history'
  kind?: OutputKind
  folder?: string
  status?: string
  id?: string
}
/** 保存弹框的内容；没存上时返回原因，存好返回空串。 */
export type SaveDelivery = (value: DeliverySave) => Promise<string>
