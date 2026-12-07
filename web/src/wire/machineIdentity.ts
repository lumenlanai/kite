// 移除 / 合并旧电脑的网页契约形态。
// 真实接口以 relay 为准；这里只描述网页读到的字段，缺字段一律按「没有」处理，界面不猜。

/** 预览里一台电脑的简况。 */
export interface MachineBrief {
  id: string
  name: string
  online?: boolean
  lastSeen?: string
}

/** GET /v1/machines/:id/removal-preview */
export interface RemovalPreview {
  machine: MachineBrief & { possiblyReplacedBy?: MachineBrief | null }
  /** 会随之清掉的对话条数。 */
  sessions: number
  /** 派活授权条数。 */
  grants: number
  /** 其中随它一起撤回、需要重新授权的「接管」授权条数。 */
  attachGrants?: number
  credentials: { affected: number; willExhaust: number }
  delegations: number
  previewHash: string
}

/** 合并时两边都有、只能留一份的项：保留新电脑那一份。 */
export interface MergeConflict {
  kind?: string
  /** 新电脑上保留的值。 */
  into?: string
  /** 旧电脑上被放弃的值。 */
  from?: string
}

/** GET /v1/machines/:from/merge-preview?into= */
export interface MergePreview {
  from: MachineBrief
  into: MachineBrief
  carry: { sessions: number; grants: number; delegations: number; commandRules: number }
  conflicts: MergeConflict[]
  previewHash: string
}

// 决策卡（`mr_` 移除 / `mg_` 合并）：kind 为 'machine_removal' | 'machine_merge'，载荷就是上面对应预览的原样字段
// （DecisionView.machineRemoval = RemovalPreview，DecisionView.machineMerge = MergePreview）；
// 卡的状态沿用决策卡自己的 status，不另设一套。
