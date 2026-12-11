// 预览用的群组状态（假数据、不接后端）：左栏卡片、群聊页、建群弹框共用同一份。
import { reactive, ref } from 'vue'
import { groups as seed, type GroupSummary, type MemberState } from './groupsMock'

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

/** 成员头像的状态边框：在想、正在入群 = 工作中（细光绕边）；没开起来 = 出错（朱红）；其余不画。 */
export function memberRing(state: MemberState): '' | 'run' | 'attn' | 'bad' {
  if (state === 'thinking' || state === 'joining') return 'run'
  if (state === 'joinFailed') return 'bad'
  return ''
}

/** 左栏会话 / 行动卡片的状态边框：沿用原来那一个点的取值，只换一种画法。 */
export function ringOfDot(dot: string): '' | 'run' | 'attn' | 'bad' {
  if (dot === 'running') return 'run'
  if (dot === 'waiting') return 'attn'
  if (dot === 'failed') return 'bad'
  return ''
}

/**
 * 两步开群：新建输入框选「群聊」（或对话页头「拉进群聊」）→ 写话题回车。
 * 成员以小标签预填：上次那组；第一次用按派活分档推荐的三位。可以删、可以加。
 */
export interface QuickChip {
  key: string
  label: string
  vendor: string
  agent: string
  machine: string
  /** 有 = 把这个进行中的对话拉进来；没有 = 在 machine 上按同样的智能体新开一个对话。 */
  sessionId?: string
  tier?: string
}
export const quickGroup = reactive<{ open: boolean; seed: QuickChip[] }>({ open: false, seed: [] })

// i18n-allow-block: 预览里的推荐成员是演示数据
const firstTimeTrio: QuickChip[] = [
  { key: 'rec_codex', label: 'codex · PC-B', vendor: 'codex', agent: 'Codex', machine: 'PC-B', tier: 'impl' },
  { key: 'rec_ds', label: 'DeepSeek · PC-C', vendor: 'deepseek-harness', agent: 'DeepSeek', machine: 'PC-C', tier: 'chore' },
  { key: 'rec_agy', label: 'Antigravity · PC-D', vendor: 'antigravity', agent: 'Antigravity', machine: 'PC-D', tier: 'review' },
]
// i18n-allow-block-end

/** 预填：上次那组（最近一个群的成员，同样的智能体与电脑，各自新开对话）；没建过群（或地址带 groupFirst=1）用推荐的三位。 */
export function defaultQuickChips(): QuickChip[] {
  const first = new URLSearchParams(window.location.search).get('groupFirst') === '1'
  const last = [...groupList].sort((a, b) => b.latest.localeCompare(a.latest))[0]
  if (first || !last) return firstTimeTrio.map((c) => ({ ...c }))
  return last.members.map((m) => ({ key: `last_${m.memberId}`, label: `${m.agent} · ${m.machine}`, vendor: m.vendor, agent: m.agent, machine: m.machine }))
}

/** 打开两步开群；seed 是「拉进群聊」带进来的那个对话，排在第一位。 */
export function openQuickGroup(seed?: QuickChip) {
  const chips = defaultQuickChips()
  quickGroup.seed = seed ? [seed, ...chips.filter((c) => c.agent !== seed.agent || c.machine !== seed.machine)] : chips
  quickGroup.open = true
}
