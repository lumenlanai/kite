import type { DecisionView } from '../wire/events'

// 账号运营发来、要你本人确认的事（汇流 DC-3）在「等你决定」里是一张卡。
//
// 这类提醒由账号服务写进本人的统一通知（admin_op.pending），relay 看不到，所以卡只在网页里合成：
// 不进 decisions store、不走 /v1/decisions，wire 帧契约里也没有这一种。卡号 `ao_<请求编号>` 只在网页内用
// （牌堆定位、到达提示的「提示过没」）。卡上只去确认页，确认在那边由本人完成；处理好、撤回或过期时
// 通知状态流把这一行拿掉，卡随之离场。

const ADMIN_OP_KIND = 'admin_op'
const ADMIN_OP_PREFIX = 'ao_'

export interface AdminOpDecision extends DecisionView {
  kind: typeof ADMIN_OP_KIND
  adminOp: { requestId: string }
}

function adminOpDecisionId(requestId: string): string {
  return ADMIN_OP_PREFIX + requestId
}

export function isAdminOpDecision(d: Pick<DecisionView, 'kind'>): d is AdminOpDecision {
  return d.kind === ADMIN_OP_KIND && !!(d as Partial<AdminOpDecision>).adminOp?.requestId
}

/** 一行待确认项投成一张卡。标题是登记里的操作标题（不含任何智能体写的文字），可能为空，卡上用兜底叫法。 */
export function adminOpDecisionOf(row: { requestId: string; title: string; createdAt: string; expiresAt: string | null }): AdminOpDecision {
  return {
    id: adminOpDecisionId(row.requestId),
    kind: ADMIN_OP_KIND,
    status: 'pending',
    question: row.title,
    asker: { kind: 'agent', name: '' },
    createdAt: row.createdAt,
    ...(row.expiresAt ? { expiresAt: row.expiresAt } : {}),
    adminOp: { requestId: row.requestId },
  }
}
