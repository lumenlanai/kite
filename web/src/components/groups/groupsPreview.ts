// 预览用的群组状态（假数据、不接后端）：左栏卡片、群聊页、建群弹框共用同一份。
import { reactive, ref } from 'vue'
import { groups as seed, type GroupSummary } from './groupsMock'

export const groupList = reactive<GroupSummary[]>(JSON.parse(JSON.stringify(seed)))
/** 建群弹框：「新建」里的「群聊」与群聊页都从这里打开，只有一个弹框。 */
export const createGroupOpen = ref(false)

import { useFleetStore } from '../../stores/fleet'
/** 新开的成员：头像按那台电脑上报的这个智能体的种类取标识，名字用电脑名。 */
export function newMemberLook(machineId: string, agent: string): { vendor: string; machine: string } {
  const fleet = useFleetStore()
  const m = fleet.activeMachines.find((x) => x.id === machineId)
  return { vendor: m?.agents.find((a) => a.name === agent)?.vendor ?? agent, machine: fleet.machineLabel(machineId) || machineId }
}

/** 新成员的默认名：智能体 · 电脑；同一台电脑上同一种智能体已在群里，就接着编号（claude · PC-A 2），群里靠名字区分。 */
export function uniqueMemberName(base: string, taken: readonly string[]): string {
  if (!taken.includes(base)) return base
  let n = 2
  while (taken.includes(`${base} ${n}`)) n++
  return `${base} ${n}`
}

/** 拉一位新成员 = 新开一个对话：电脑、智能体、模型、思考深度、派活分档、角色与要求。 */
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
