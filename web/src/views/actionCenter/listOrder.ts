// 行动列表一个分组里的行：行动、工作流行动、行动项目混排时的统一形状。
// `at` 就是这张卡片上显示的那个时间字段（行动用 latest，工作流与项目用 updatedAt）——排序与显示读同一个值。
import type { ActionProject } from '../../api/actionCenter'
import type { WorkflowRunSummary } from '../../api/workflows'
import type { WorkGroup } from '../../stores/agentWork'
import type { GroupSummary } from '../../components/groups/groupsMock'

// sortAt：历史分组按「最近打开」排（没有就按 at）；卡片上显示的仍是 at（结束时间）。
export type ListRow =
  | { kind: 'term'; key: string; at: string; sortAt?: string; group: WorkGroup }
  | { kind: 'task'; key: string; at: string; sortAt?: string; task: WorkGroup }
  | { kind: 'workflow'; key: string; at: string; sortAt?: string; run: WorkflowRunSummary }
  | { kind: 'project'; key: string; at: string; sortAt?: string; project: ActionProject }
  | { kind: 'group'; key: string; at: string; sortAt?: string; chat: GroupSummary }

export const taskRow = (task: WorkGroup): ListRow => ({ kind: 'task', key: `task:${task.key}`, at: task.latest, sortAt: task.historyAt, task })
export const workflowRow = (run: WorkflowRunSummary): ListRow => ({ kind: 'workflow', key: `workflow:${run.id}`, at: run.updatedAt, run })
export const projectRow = (project: ActionProject): ListRow => ({ kind: 'project', key: `project:${project.id}`, at: project.updatedAt, project })

// 解析不出时间的排到最后；时间是数字比较，不比字符串（不同来源的时间串精度、时区写法不一样，字符串比会乱序）。
const instant = (v: string | undefined): number => {
  const at = v ? Date.parse(v) : NaN
  return Number.isFinite(at) ? at : -Infinity
}

/** 从新到旧；时间相同按编号（key）稳定排。 */
export function compareNewestFirst(a: { at: string; sortAt?: string; key: string }, b: { at: string; sortAt?: string; key: string }): number {
  const x = instant(a.sortAt ?? a.at)
  const y = instant(b.sortAt ?? b.at)
  if (x !== y) return x < y ? 1 : -1
  return a.key < b.key ? -1 : a.key > b.key ? 1 : 0
}

export const termRow = (group: WorkGroup): ListRow => ({ kind: 'term', key: group.key, at: group.latest, group })
// 群聊：和终端一样按时间插进同一列。
export const chatRow = (chat: GroupSummary): ListRow => ({ kind: 'group', key: `group:${chat.groupId}`, at: chat.latest, chat })

/** Insert by time while preserving the existing list's order, including priority rows. */
export function mergeByTime<T extends { at: string; key: string }>(rows: T[], additions: T[]): T[] {
  const sorted = [...additions].sort(compareNewestFirst)
  const merged: T[] = []
  let next = 0
  for (const row of rows) {
    while (next < sorted.length && instant(sorted[next]!.at) > instant(row.at)) merged.push(sorted[next++]!)
    merged.push(row)
  }
  return merged.concat(sorted.slice(next))
}
