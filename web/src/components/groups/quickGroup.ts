// 两步开群的成员小标签：预填、拉进群聊带进来的对话、拉人弹框里选的人，都收成同一种标签。
// 有 sessionId = 把这个进行中的对话拉进群；有 draft = 在 draft.machineId 上按同样的智能体、模型、深度新开一个对话入群。
import type { MemberStart } from '../../api/groups'
import type { GroupView } from '../../wire/events'
import { memberAdd, type NewMemberDraft } from './memberDraft'

export interface QuickChip {
  key: string
  label: string
  vendor: string
  machine: string
  sessionId?: string
  /** 进行中的对话所在的电脑与智能体：预填里同电脑、同智能体的那一位据此去重。 */
  at?: { machineId: string; agent: string }
  draft?: NewMemberDraft
}

/** 设置页「派活分档」里能用来推荐成员的那部分。 */
export interface TierLite {
  key: string
  agent: string
  model: string
  effort: string
  machines: { machineId: string; available: boolean }[]
}

/** 预填一：上次那组——最近一个群的成员，每位按同样的电脑、智能体、模型、深度各自新开对话。 */
export function chipsFromGroup(last: GroupView, machineLabel: (id: string) => string, agentLabel: (id: string) => string): QuickChip[] {
  return last.members.map((m) => ({
    key: `last_${m.memberId}`,
    label: `${agentLabel(m.agent)} · ${machineLabel(m.machineId)}`,
    vendor: m.vendor,
    machine: machineLabel(m.machineId),
    draft: { machineId: m.machineId, agent: m.agent, model: m.model ?? '', effort: m.effort ?? '', tier: '', role: '' },
  }))
}

/** 预填二（第一次开群）：按派活分档，取前三个有可用电脑的分档各推荐一位。 */
export function chipsFromTiers(tiers: TierLite[], machineLabel: (id: string) => string, agentLabel: (id: string) => string): QuickChip[] {
  const out: QuickChip[] = []
  for (const tier of tiers) {
    const machineId = tier.machines.find((m) => m.available)?.machineId
    if (!machineId || !tier.agent) continue
    out.push({
      key: `tier_${tier.key}`,
      label: `${agentLabel(tier.agent)} · ${machineLabel(machineId)}`,
      vendor: tier.agent,
      machine: machineLabel(machineId),
      draft: { machineId, agent: tier.agent, model: tier.model, effort: tier.effort, tier: tier.key, role: '' },
    })
    if (out.length === 3) break
  }
  return out
}

/** 「拉进群聊」带进来的对话排第一位；预填里与它同电脑、同智能体的那一位去掉。 */
export function withSeed(seed: QuickChip | null, chips: QuickChip[]): QuickChip[] {
  if (!seed) return chips
  const same = (c: QuickChip) => !!c.draft && !!seed.at && c.draft.machineId === seed.at.machineId && c.draft.agent === seed.at.agent
  return [seed, ...chips.filter((c) => !same(c))]
}

/** 提交给服务端的成员：新开的按草稿，进行中的对话按编号。 */
export function chipsToMembers(chips: QuickChip[]): { new: MemberStart[]; pick: string[] } {
  const drafts = chips.filter((c) => c.draft)
  return {
    new: memberAdd({ mode: 'new', drafts: drafts.map((c) => c.draft!), picked: [], filter: '' }).new,
    pick: chips.flatMap((c) => (c.sessionId ? [c.sessionId] : [])),
  }
}

/** 群名取话题前 18 个字。 */
export const groupNameOf = (topic: string): string => {
  const chars = [...topic.trim()]
  return chars.length > 18 ? `${chars.slice(0, 18).join('')}…` : chars.join('')
}
