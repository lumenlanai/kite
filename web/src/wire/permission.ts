/** 会话视图里的 permissionControl：对话中换权限的现状。 */
export interface SessionPermissionControl {
  /** 批准过的档；default = 默认。 */
  approved: string
  /** 这个对话能不能换权限。 */
  available: boolean
  /** available 但此刻换不了的原因码。 */
  blocked?: string
  /** 智能体自己设的定时换档后可能不再触发。 */
  ownTimers?: boolean
  pending?: SessionPermissionRequest
  last?: SessionPermissionRequest
}

/** 一次换权限请求（pending 或最近一次结束的 last）。 */
export interface SessionPermissionRequest {
  requestId: string
  mode: string
  from: string
  when: 'after_turn' | 'now'
  state: 'queued' | 'applying' | 'applied' | 'failed' | 'cancelled' | 'unconfirmed'
  reason?: string
  at: string
}

/** 本机权限：只看不改 / 能改文件、运行命令。 */
export type BotFiles = 'readOnly' | 'write'
/** 通知：每次跑完 / 有异常才 / 不通知结果（没跑成、错过、暂停总会通知）。 */
export type BotNotifyWhen = 'always' | 'issues' | 'never'
/** 那台电脑上报的这家智能体做自动化时能做到什么；界面能力行、模型下拉、「能用的服务」都据它写。 */
export interface AgentAutomationCap {
  carrier: 'oneshot' | 'acp'
  /** automation 里是 readOnly，automationWrite.cap 里是 write。 */
  files: BotFiles
  tools: boolean
  cost: boolean
  model: boolean
  effort: boolean
  resume: boolean
}
/** 这家能不能当「能改文件」的自动化用；旧电脑端整项不报（界面提示先更新）。 */
export interface AgentAutomationWriteCap {
  /** 能选「可以改」时给出。 */
  cap?: AgentAutomationCap
  /** cap 缺省时的原因码：no_unattended_write。 */
  reason?: string
  /** 不能选「只看不改」时的原因码：no_read_only。 */
  readOnlyReason?: string
}
