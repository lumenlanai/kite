// 项目页的里程碑树与判据三态（案头 PJ）。
//
// 层级只认项目管理应用的 parentId：x.y 是父节点，x.y.z 修复版挂在它下面；名字只用于显示和认出 z=0。
// 父节点下只有一个 x.y.0 时合并成只显示父节点（那一版就是 x.y 本身）。
// 判据三态原样来自项目管理应用：达成（带证据）、已转交（带接手的里程碑）、其余都是没达成。

import type { ProjectCriterion, ProjectMilestone } from '../api/projectTypes'

export type CritState = 'met' | 'handed_off' | 'pending'

export const critState = (c: ProjectCriterion): CritState => (c.met ? 'met' : c.handoffTo ? 'handed_off' : 'pending')

/** 名字里第一个「·」之前那段（版本号）；没有分隔就用整个名字。 */
export const msVersion = (m: ProjectMilestone) => m.name.split(/\s*[·•]\s*/)[0]?.trim() || m.name

const PATCH_ZERO = /^v?\d+\.\d+\.0(?![\d.])/i

export interface MsNode {
  ms: ProjectMilestone
  /** 修复版，按项目管理应用排序号从旧到新；合并了 x.y.0 时为空。 */
  kids: ProjectMilestone[]
  /** 合并进父节点、不单独显示的 x.y.0。 */
  merged?: ProjectMilestone
}

/** 顶层节点按项目管理应用排序号从新到旧。父节点不在列表里（如已放弃）的修复版按顶层显示。 */
export function milestoneTree(all: ProjectMilestone[]): MsNode[] {
  const byId = new Map(all.map((m) => [m.id, m]))
  // 往上找到顶层；多层挂靠一律挂到最顶上那一个，成环时自己算顶层。
  const rootOf = (m: ProjectMilestone): ProjectMilestone => {
    const seen = new Set([m.id])
    let cur = m
    while (cur.parentId && byId.has(cur.parentId)) {
      const up = byId.get(cur.parentId)!
      if (seen.has(up.id)) return m
      seen.add(up.id)
      cur = up
    }
    return cur
  }
  const roots: ProjectMilestone[] = []
  const kids = new Map<string, ProjectMilestone[]>()
  for (const m of all) {
    const r = rootOf(m)
    if (r === m) roots.push(m)
    else kids.set(r.id, [...(kids.get(r.id) ?? []), m])
  }
  return roots
    .sort((a, b) => b.seq - a.seq)
    .map((ms) => {
      const k = (kids.get(ms.id) ?? []).sort((a, b) => a.seq - b.seq)
      if (k.length === 1 && PATCH_ZERO.test(msVersion(k[0]))) return { ms, kids: [], merged: k[0] }
      return { ms, kids: k }
    })
}

/**
 * 节点在树上、路线与详情里显示的状态：父节点已关而合并进来的 x.y.0 还没关时，按 x.y.0 的状态显示
 * （那一版就是 x.y 本身）。
 */
const nodeStatus = (n: MsNode): ProjectMilestone['status'] =>
  n.ms.status === 'closed' && n.merged && n.merged.status !== 'closed' ? n.merged.status : n.ms.status

/** 整组还在做：显示状态没关，或任一修复版没关。分组、圆点与状态行都按这一个口径。 */
export const nodeLive = (n: MsNode) => nodeStatus(n) !== 'closed' || n.kids.some((k) => k.status !== 'closed')

/** 里程碑编号 → 显示状态（顶层节点按 nodeStatus，修复版按自己的状态）。 */
export function statusIds(tree: MsNode[]): Map<string, ProjectMilestone['status']> {
  const out = new Map<string, ProjectMilestone['status']>()
  for (const n of tree) {
    out.set(n.ms.id, nodeStatus(n))
    for (const k of n.kids) out.set(k.id, k.status)
  }
  return out
}

/** 里程碑编号 → 它在树上显示的那个节点（合并进父节点的 x.y.0 指向父节点）。 */
export function shownIds(tree: MsNode[]): Map<string, string> {
  const out = new Map<string, string>()
  for (const n of tree) {
    out.set(n.ms.id, n.ms.id)
    if (n.merged) out.set(n.merged.id, n.ms.id)
    for (const k of n.kids) out.set(k.id, k.id)
  }
  return out
}

/** 里程碑编号 → 它所在的顶层节点。 */
export function rootIds(tree: MsNode[]): Map<string, string> {
  const out = new Map<string, string>()
  for (const n of tree) {
    out.set(n.ms.id, n.ms.id)
    if (n.merged) out.set(n.merged.id, n.ms.id)
    for (const k of n.kids) out.set(k.id, n.ms.id)
  }
  return out
}
