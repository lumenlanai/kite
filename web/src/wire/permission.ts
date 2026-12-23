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
