// 决策卡的两组结构（与 events.ts 的 DecisionView 配套）：统一发卡的事实与种类，提问卡「要定的点」。events.ts 已超行数上限，新增的放这里。

/** 统一发卡的种类：前面是已知的，以后加的新种类也是字符串，卡面显示服务端的问题原文（裁定 #24）。 */
export type ApprovalKind =
  | 'start_member' | 'raise_concurrency' | 'defaults_widen' | 'group_add_member'
  | 'action_launch' | 'action_resume' | 'action_handoff' | 'action_end' | 'action_adopt' | 'dossier_change'
  | 'companion_start' | 'session_start' | 'session_close' | 'session_remove'
  | 'dispatch_policy' | 'dispatch_grant' | 'bot_delete' | 'bot_write' | 'agent_install'
  | 'machine_update' | 'machine_restart' | 'machine_settings' | 'machine_purpose' | 'authz_revoke' | 'ssh_server'
  | 'app_action'
  | (string & {})

/** 应用卡来自哪个应用：显示名与是否第三方。 */
export interface DecisionApprovalApp {
  title: string
  thirdParty: boolean
}

/** 卡上的一条事实：code 查文案，params 填空；tone=warn 的是会打断别人、删掉东西、花掉名额这类要你特别看一眼的。 */
export interface ApprovalFact {
  code: string
  params?: Record<string, string | number>
  tone?: 'warn'
}

/** 提问卡里要用户定的一点：一句话说要定什么，一句推荐，1–3 条依据。 */
export interface DecisionPoint {
  point: string
  recommend: string
  basis: string[]
}

export interface DecisionBrief {
  points: DecisionPoint[]
  /** 补充说明（可选，发问方的自由文字）。有 brief 的卡上 context 是给旧客户端看的扁平全文，界面不读它。 */
  note?: string
}

/** 「都按推荐」按钮回给服务端的码；服务端把它换成逐条写明的答复原文再交给发问方。 */
export const BRIEF_ACCEPT_CODE = 'brief.accept'
