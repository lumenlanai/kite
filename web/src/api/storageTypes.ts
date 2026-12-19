// 存储的数据形状里核心也要读的那几个：行动文件页按层列文件（StorageFilePage）与删除对象（StorageSelection）、「等你决定」里的清理建议（Cleanup）。
// 从 api/storage.ts 原样搬来，字段与服务端逐字段一致；api/storage.ts 照旧把它们转出去，调用方不用改。

export type CleanupMode = 'trash' | 'purge'

/** 谁在引用这个文件：criterion_evidence / submission / lane_brief / lane_report / doc_link / robin_criterion。 */
export interface StorageRef {
  kind: string
  id: string
  version: number
  path?: string
}

export interface StorageFolder {
  /** 本页目录对应的真实标题；path/name 仍是稳定的导航键。空值表示名称暂不可用。 */
  displayName?: string
  totalsComplete?: boolean
  name: string
  /** 再往下列这一层时作为 dir 传回去（我的文件、项目资产里是编号，按路径分层的分组里是路径前缀）。 */
  path: string
  id?: string
  count: number
  bytes: number
  /** 我的文件：改名 / 移动要带的版本号。 */
  version?: number
  /** 创作产出这一组：条目类别（hosted_run_output）；服务端补了文件夹这一级的类别就按它认。 */
  kind?: string
  /** 创作产出里「每次运行」的子文件夹：这次运行的开始时间（毫秒）。 */
  runStartedAt?: number
  /** 只在会话档案的会话一级行带：这个会话的档案用量状态（ok / near / full），大小列据此换色。 */
  dossierState?: 'ok' | 'near' | 'full'
}

/** 列表里的一个文件（回收站同形，state 为 trashed / purging）。大小字段是 bytes。 */
export interface StorageFile {
  /** custom / action_file / archive / project_object / deerlight_asset。 */
  kind: string
  id: string
  actionId?: string
  path: string
  version: number
  bytes: number
  /** active / trashed / purging。 */
  state: string
  refs: StorageRef[]
  name: string
  updatedAt: string
  versionCount: number
  refCount: number
  /** false = 这份文件的引用还没核对完，不能当成没有引用。 */
  refsComplete?: boolean
  downloadPath?: string
  /** 我的文件：folder / file（回收站里能分清是文件还是文件夹）。 */
  nodeKind?: string
  /** 回收站：到这个时刻自动永久删除。 */
  purgeAfter?: string
  /** 创作产出（kind=hosted_run_output）：这次运行的开始时间（毫秒）。 */
  runStartedAt?: number
  /** 只在按大小列会话档案时带：这个路径在用、且早于最新版的版本号（升序，最多 100 个，最旧的先），原样作为「只删旧版本」的选择。 */
  oldVersions?: number[]
  /** 上面这些旧版本的大小合计。 */
  oldBytes?: number
  /** 旧版本超过 100 个，只列了最旧的 100 个。 */
  oldVersionsTruncated?: boolean
}

export interface StorageFilePage {
  currentAssetBytes?: number
  folders: StorageFolder[]
  files: StorageFile[]
  nextAfter?: string
}

/** 预览票冻结的一个具体条目。 */
export interface CleanupItem {
  kind: string
  id: string
  actionId?: string
  path: string
  version: number
  bytes: number
  state: string
  refs: StorageRef[]
  nodeKind?: string
  purgeAfter?: string
}

/**
 * 作业：state 只有 done / partially_failed / failed / executing。count = 已经放进最近删除或已永久删除的条数，
 * failed = 其余还没处理完的（含排队、执行中），两者之和是具体条目数。两个失败状态都不代表「还在清理」——
 * 还会不会再试只看逐项结果（CleanupResultItem）。
 */
export interface CleanupJob {
  id: string
  state: 'done' | 'partially_failed' | 'failed' | 'executing' | (string & {})
  /** 实际腾出的字节；放进最近删除时为 0：账号存储空间 30 天后才释放，会话档案空间立即腾出。 */
  freedBytes: number
  count: number
  failed: number
}

/** 逐项结果：有 nextAttemptAt 且没有 exhausted = 会自动再试；exhausted = 试满了，不会再自动试。 */
export interface CleanupResultItem {
  kind: string
  id: string
  path: string
  version: number
  /** 这一项的状态：trashed / purged 为成功，其余为还没成功。 */
  state: string
  error?: string
  freedBytes: number
  attempts: number
  nextAttemptAt?: string
  exhausted?: boolean
}

/** 同一次删电脑里同一账号的各批票合起来的总数；卡上的条目与结果最多 100 条，总数看这里。 */
export interface StorageCleanupGroup {
  id: string
  tickets: number
  items: number
  bytes: number
}

/** 预览票（本人在网页里预览的是 previewed，智能体发起、等你确认的是 awaiting_user）。 */
export interface Cleanup {
  id: string
  /** 智能体发起，或删电脑时勾选清除时，等于卡号（「等你决定」里那张卡）；本人在网页里预览时为空。 */
  decisionId: string
  mode: CleanupMode
  /** previewed / awaiting_user / confirmed / executing / done / partially_failed / failed / rejected / expired / stale。 */
  state: string
  items: CleanupItem[]
  /** 预览时冻结的合计；不是实际腾出的空间。 */
  bytes: number
  /** 项目里的判据读不到，没法确认有没有引用：永久删除时要多勾一项。 */
  externalRefsUnknown: boolean
  expiresAt: string
  createdAt: string
  /** 这张票当初选了什么：过期 / 文件变了之后，「按现在的文件重列」按它重新出预览。 */
  selections: StorageSelection[]
  results: CleanupResultItem[]
  confirmedAt?: string
  job?: CleanupJob
  /** 合计：组票（删电脑时勾选清除）与决策视图里的单票都带；没有时按 items 的条数算。 */
  group?: StorageCleanupGroup
}

/** 一次删除 / 清理要动的对象。 */
export interface StorageSelection {
  kind: 'action_file' | 'action_folder' | 'action_file_versions' | 'archive' | 'custom' | 'trash' | 'project_purge' | 'deerlight_upload' | 'hosted_run_output'
  id?: string
  actionId?: string
  path?: string
  versions?: number[]
}
