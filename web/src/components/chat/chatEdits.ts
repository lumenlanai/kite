// 「这一次编辑」（用户评审 v5 第 3 项 / 设计 I48）：编辑、新建这类动作行展开后，每一次编辑的文件名可点，
// 打开与变更卡同一个看差异的框，显示的是这一次编辑本身——取自智能体自己的编辑记录（Claude 的 Edit 前后文本、
// Write 全文、MultiEdit；Codex 的 apply_patch），不是对比会话基线。记录里只剩路径或内容被截断：文件名不可点，
// 不估算、不拼凑。合并成一行的几次编辑逐次列出，各自可点；同一个文件改了几次，标出这是第几次。
import type { InjectionKey } from 'vue'
import type { ActionEntry } from './chatTypes'

export interface EditNth {
  i: number
  n: number
}
export interface ChatEditSource {
  open(a: ActionEntry, nth: EditNth | null, from: MouseEvent): void
}
export const chatEditsKey: InjectionKey<ChatEditSource> = Symbol('chatEdits')

/** 能不能看这一次编辑：编辑 / 新建动作，且记录里留着这次改动的完整内容。 */
export function editOpenable(a: ActionEntry): boolean {
  return (a.actionKind === 'edit' || a.actionKind === 'write' || a.actionKind === 'delete') && !!a.change && a.change.diffable === true
}

/** 一行里同一个文件被改了不止一次时，每一次是第几次；只改一次的不标。 */
export function editOrdinals(actions: ActionEntry[]): Map<string, EditNth> {
  const byPath = new Map<string, string[]>()
  for (const a of actions) {
    const p = a.change?.path ?? a.summary.path
    if (!p || (a.actionKind !== 'edit' && a.actionKind !== 'write' && a.actionKind !== 'delete')) continue
    byPath.set(p, [...(byPath.get(p) ?? []), a.id])
  }
  const out = new Map<string, EditNth>()
  for (const ids of byPath.values()) if (ids.length > 1) ids.forEach((id, k) => out.set(id, { i: k + 1, n: ids.length }))
  return out
}
