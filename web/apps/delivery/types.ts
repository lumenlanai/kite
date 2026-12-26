// 「产品交付」界面用到的数据形状。界面只认这些形状，不关心数据从哪里来。
import type { LocalText } from '../../src/wire/events'

export type StepKey =
  | 'setup' | 'plan' | 'develop' | 'candidate' | 'draft' | 'sameSession' | 'confirm' | 'rejected' | 'environment' | 'verify' | 'review'
  | 'supplement' | 'passed' | 'releasable' | 'mismatch' | 'blocked' | 'fix' | 'reflow' | 'done'

/** 主按钮与次按钮能做的事。 */
export type DeliveryAct =
  | 'mapProjects' | 'writeMilestone' | 'startDev' | 'openSession' | 'enterCandidate' | 'startAcceptance' | 'separate' | 'openPlan' | 'openEnvironment' | 'enterEnvironment'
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
export type WaitReason = 'answer' | 'approval' | 'choice' | 'result' | 'reply'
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
  /** 从什么时候起是这个状态 */
  since?: string
  /** 它最近一次说自己在做什么 */
  said?: LocalText
  /** 最近的输出，旧的在前；读不出内容的给 null，还没去读就不给 */
  lines?: OutputLine[] | null
}
/** 对话之外要用户处理的事；停下来等人的对话由界面自己并进来。 */
export interface DeliveryTodo { id: string; title: LocalText; from: LocalText; /** 去哪里处理；没有就只显示标题 */ at?: { kind: 'session' | 'decision' | 'action'; id: string }; minutes: number }

export interface DeliveryPull { id: string; title: LocalText; state: 'draft' | 'open' | 'merged' | 'closed'; at: LocalText; covers: string[]; url?: string }
export interface DeliveryPackage { id: string; name: string; size: string; url?: string }
export interface DeliveryFile { id: string; /** 在哪个会话的哪个位置，打开时用 */ action?: string; path?: string; folder: LocalText; name: string; kind: 'text' | 'image' | 'other'; size: string; at: LocalText; covers: string[] }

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
  /** 通过了几条、结论是什么：打开那一轮之前可能不知道 */
  passed?: number
  total: number
  result?: 'passed' | 'failed' | 'unknown' | 'open' | 'released'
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
  /** 对话的名单；首页不取，只有 tally */
  sessions: DeliverySession[]
  /** 各种状态的对话各几个，还有几项任务卡住了 */
  tally?: { running: number; waiting: number; stalled: number; offline: number; blocked: number }
  /** 有没有关联过对话 */
  linked?: boolean
  /** 已经派出去、但没有对话可看的要求 */
  dispatched?: string[]
  todos: DeliveryTodo[]
  /** 要处理的没有取全 */
  todosMore?: boolean
  pulls: DeliveryPull[]
  packages: DeliveryPackage[]
  files: DeliveryFile[]
  /** 正在看的这一层里的文件夹；不给就从文件里归 */
  folders?: { path: string; name: string; count: number }[]
  items: DeliveryItem[]
  fixes: DeliveryFix[]
  history: DeliveryRound[]
  candidate?: string
  candidateAt?: LocalText
  /** 真的发布过才有；没写日子时两种语言都是空的 */
  releasedAt?: LocalText
  /** 里程碑现在的状态；没有里程碑就不给 */
  state?: DeliveryMilestone['status']
  /** 要修 / 还差 / 下不了结论的条数 */
  n?: number
  /** 要修的条目记到哪里 */
  target?: string
  noRecord?: boolean
  /** 这一步要去的网页没有地址：不放按钮 */
  nowhere?: boolean
  /** 看不到合并请求和安装包：没有写代码仓，或（absent）云鸢里没有连接 GitHub */
  noRepo?: boolean | 'absent'
  /** 已有更新的版本，只能查看 */
  superseded?: boolean
  /** 读不到的来源；给了时间表示仍显示那时的内容 */
  failed?: Partial<Record<Source, LocalText | true>>
  loading?: boolean
  /** 首页要的都有了，正在看的这一页还没取到 */
  arriving?: boolean
  /** 不是正在看的产品：只知道有几件事要处理 */
  glance?: boolean
  /** 用户没有允许这个应用看的内容 */
  denied?: { sessions?: boolean; files?: boolean }
}
/** 历程上的一版。先有骨架（版本号、名称、状态），日期可以晚到；没有日期就是没有，界面不猜。 */
export interface DeliveryMilestone {
  id: string
  /** 三段版本号；末段不是 0 的算修复版 */
  version: string
  /** 只有发布记录的版本没有名称、目标和条数 */
  name?: LocalText
  goal?: LocalText
  /** released 只给有发布记录的；其余照里程碑写 */
  status: 'planned' | 'active' | 'suspended' | 'closed' | 'released' | 'abandoned'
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
export interface DeliveryChoices {
  milestone: { value: string; label: string }[]
  acceptance: { value: string; label: string }[]
  repo: { value: string; label: string }[]
}
export type ProductForm = Omit<DeliveryProduct, 'id' | 'versions' | 'name' | 'journey'> & { name: string }
/** 弹框保存出来的内容。 */
export type DeliverySave =
  | { kind: 'product'; id?: string; value: ProductForm; /** 打开弹框时的内容：只保存和它不一样的几项 */ was?: ProductForm }
  | { kind: 'candidate'; candidate: string; commit: string }
  | { kind: 'environment'; url: string }
  | { kind: 'remove'; /** 哪个产品 */ id: string }
  | { kind: 'fixes'; items: { id: string; text: string }[] }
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
/** 保存弹框的内容；没存上时返回原因，存好返回空串。知道是哪几条没收的，原因按条目给。 */
export type SaveDelivery = (value: DeliverySave) => Promise<string | { failed: string; items: Record<string, string> }>
