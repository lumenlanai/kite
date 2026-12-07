import type { WorkflowPending } from '../api/workflows'

// 受控工作流行动停下来等你的那一步（汇流 DC-2）：卡号与这一次能给的回应，口径与 relay 的 workflow_decisions.go 一致。

/** 卡号：wp_<行动编号>_<等待编号尾>；升级前落库、还没有等待编号的用 t<起始毫秒>。 */
export function workflowDecisionId(runId: string, pending: Pick<WorkflowPending, 'id' | 'since'>): string {
  const id = pending.id?.trim() ?? ''
  const tail = id ? id.replace(/^wp_/, '') : `t${Date.parse(pending.since)}`
  return `wp_${runId}_${tail}`
}

/** 这一种等待能给的回应：批计划是批准 / 打回重写 / 终止，其余都是继续 / 终止。 */
export function workflowReplyActions(kind: string): string[] {
  return kind === 'approve_plan' ? ['approve', 'revise', 'abort'] : ['continue', 'abort']
}

/** 哪些回应必须带一句说明：打回重写得说改什么；领队问的问题得有答案。 */
export function workflowReplyNeedsNote(kind: string, action: string): boolean {
  if (action === 'revise') return kind === 'approve_plan'
  if (action === 'continue') return kind === 'ask_user' || kind === 'plan_blocked'
  return false
}
