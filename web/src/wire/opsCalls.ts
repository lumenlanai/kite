import type { LocalText, OpsRisk, OpsActor, OpsPreview } from './events'

/** 「等你决定」运维卡（kind=ops_call）与操作记录共用的一行。 */
export interface OpsCallView {
  /** 连接卡说的是哪个插件、哪家的账号。 */
  installId?: string
  connectSite?: LocalText
  /** 发起方点名的连接方式。 */
  connectMethod?: string
  callId: string
  serviceId: string
  serviceName: string
  tool: string
  toolLabel: string
  risk: OpsRisk
  status: string
  code?: string
  kind: 'call' | 'connect' | 'checkin_failed' | 'app_permission'
  who: OpsActor
  preview?: OpsPreview
  priorUnknown?: boolean
  settledBy?: string
  catalogId?: string
  serverId?: string
  createdAt: string
  decidedAt?: string
  finishedAt?: string
  expiresAt?: string
  /** 只在 kind=connect 的卡上有：智能体建议用的那份凭据（编号、名称、适用程度；没有值）。 */
  credential?: { id: string; name: string; fit: 'matched' | 'untagged' }
}
