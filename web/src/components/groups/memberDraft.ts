// 拉人表单的草稿：拉一位新成员 = 新开一个对话（电脑、智能体、模型、思考深度、派活分档、角色与要求）。
import type { MemberAdd, MemberStart } from '../../api/groups'

export interface NewMemberDraft {
  machineId: string
  agent: string
  model: string
  effort: string
  tier: string
  role: string
}
export interface MemberPick {
  mode: 'new' | 'pick'
  drafts: NewMemberDraft[]
  picked: string[]
  filter: string
}
export function blankDraft(): NewMemberDraft {
  return { machineId: '', agent: '', model: '', effort: '', tier: '', role: '' }
}
export const blankPick = (rows = 1): MemberPick => ({ mode: 'new', drafts: Array.from({ length: rows }, blankDraft), picked: [], filter: '' })

/** 电脑和智能体都选了才算一位。 */
export const draftReady = (d: NewMemberDraft) => !!d.machineId && !!d.agent
export function memberCount(p: MemberPick): number {
  return p.mode === 'new' ? p.drafts.filter(draftReady).length : p.picked.length
}
/** 提交给服务端的成员：只带填了的项，空串不传（用智能体默认）。 */
export function memberAdd(p: MemberPick): MemberAdd {
  if (p.mode === 'pick') return { new: [], pick: p.picked }
  const start = (d: NewMemberDraft): MemberStart => ({
    machineId: d.machineId,
    agent: d.agent,
    ...(d.model ? { model: d.model } : {}),
    ...(d.effort ? { effort: d.effort } : {}),
    ...(d.tier ? { tier: d.tier } : {}),
    ...(d.role.trim() ? { role: d.role.trim() } : {}),
  })
  return { new: p.drafts.filter(draftReady).map(start), pick: [] }
}
