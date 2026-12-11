import { type FlowKind, type FlowNodeTier } from '../actionTimeline'
import { type ActionPlanNode, type WorkOrder } from '../../api/actionCenter'
import { t, type MessageKey } from '../../i18n'
import { effortLevelName, modelDisplayName } from '../../util/modelLabel'
import { nodeLabel } from './labels'
import { unappliedLines } from '../../util/unapplied'

export interface FlowDiffLine {
  tone: 'add' | 'del' | 'mod'
  text: string
}

export const flowRank: Record<FlowKind, number> = {
  delegate: 0,
  plan: 1,
  dispatch: 2,
  report: 3,
  verdict: 4,
  ask: 5,
  signal: 6,
  wait: 7,
  mine: 8,
  // 结论排在「已结束」之前：终局那一行是状态，结论才是产出。
  answer: 9,
  terminal: 10,
}

const circledMarks = '①②③④⑤⑥⑦⑧⑨⑩⑪⑫⑬⑭⑮⑯⑰⑱⑲⑳'

export function stepMark(index: number): string {
  return index < circledMarks.length ? circledMarks[index] : `${index + 1}.`
}

// 🔴 「第几步」只能有一个说法。时间线里那句「派给 X：⑤ 复现回执缺陷」与上面步骤清单里的
// 编号必须同源——清单按依赖排序之后，这里还按服务端返回的顺序数，同一步会顶着两个号。
/** 一张工单在时间线上叫什么：它执行的那一步的名字。 */

export function reportStepLabel(completionState: string | undefined, step: number): string {
  const state = (completionState ?? '').trim()
  if (state === 'blocked') {
    return step > 0
      ? t('actionCenter.flow.blockedStep', { n: step })
      : t('actionCenter.flow.blockedTask')
  }
  if (state === 'partial') {
    return step > 0
      ? t('actionCenter.flow.partialStep', { n: step })
      : t('actionCenter.flow.partialTask')
  }
  return step > 0
    ? t('actionCenter.flow.reportedStep', { n: step })
    : t('actionCenter.flow.reportedTask')
}

/** 名字之外的正文。名字与正文首行是同一句话时不重复说第二遍。
 *
 * 🔴 拿不准就整段留着：少显示一行重复的话，代价是用户看不到这一步到底要做什么。
 * 只有两种情况确定能丢首行——首行与名字一字不差，或名字是服务端从首行截出来的兜底
 * （尾巴带省略号，见 actionPlanNodeFallbackTitle）。 */
export function stepDetailOf(node: ActionPlanNode): string {
  const objective = (node.objective ?? '').trim()
  const title = (node.title ?? '').trim()
  if (!title) return objective
  const newline = objective.indexOf('\n')
  const head = (newline < 0 ? objective : objective.slice(0, newline)).trim()
  const rest = newline < 0 ? '' : objective.slice(newline + 1).trim()
  if (head === title) return rest
  const stem = title.replace(/…$/, '')
  if (title.endsWith('…') && stem.length > 0 && head.startsWith(stem)) return rest
  return objective
}

// 计划里的步骤按**依赖顺序**排。
//
// 🔴 服务端按节点标识排序返回（存储层要一个稳定顺序）。照那个顺序编号，用户看到的是
// 「① 恢复基线 ② 冻结契约 ③ 修复 ④ 合并 ⑤ 报告 ⑥ 复现 ⑦ 验证」——复现排在修复后面。
// 编号在这里代表的是「第几步」，那就得按真的会发生的先后来。
export function orderedPlanNodes(nodes: ActionPlanNode[]): ActionPlanNode[] {
  const byId = new Map(nodes.map((node) => [node.id, node]))
  const settled = new Set<string>()
  const out: ActionPlanNode[] = []
  const remaining = [...nodes]
  while (remaining.length > 0) {
    // 依赖都已排定的先出列；同一层保持服务端给的顺序，刷新前后不会跳来跳去。
    const ready = remaining.filter((node) => (node.dependsOn ?? []).every(
      (id) => !byId.has(id) || settled.has(id),
    ))
    // 依赖成环时服务端本就会拒收，真出现了也不能把这几步从界面上吞掉：原样接在后面。
    const batch = ready.length > 0 ? ready : [...remaining]
    for (const node of batch) {
      out.push(node)
      settled.add(node.id)
      remaining.splice(remaining.indexOf(node), 1)
    }
  }
  return out
}

// 这一步按什么跑：模型与思考深度可能来自用户在设置里选的那台机器的
// 默认，也可能是领队为这一步单独指定的。取值是那家 CLI 自己那套（`claude-opus-4.8` / `glm-5.3` …），
// 原样显示，不翻译。
//
// 🔴 已经派出去的以**工单**为准：那是派发那一刻真正定下来的值（三层取值链的结果）。
// 用户要看的是「这一步按什么跑」，不是「谁配的」——只读计划节点会让设置里选的那个值不显示，
// 界面看起来像是没生效。还没派的步骤只能说计划里写了什么，因为派到哪台机器还没定。
// 思考深度的档位名 → 文案键。
//
// 🔴 档位是**内部取值**（各家 CLI 自己那套 none/minimal/low/…/max），不是给用户读的话。
// 2026-08-25 用户实拍：界面写「用 gpt-5.6-luna · 想得深一点（medium）」——四档全念成
// 「想得深一点」（medium 明明是中档），还把 `medium` 原样摆了出来。模型标识不同：
// 那是用户自己在设置里填的、也是他要核对的东西，照旧原样显示。
// 认不出的档位一律不显示这一段（同 LEAD_PROGRESS_KEYS 的纪律：宁可这一句不说）。
// 要求了但没生效时如实说。**不能静默**：用户在机器上写了「要求调用模型 X」，
// 界面一切正常、实际从来没按他要的跑过，是这条链上最坏的结果。
export function stepUnapplied(order?: WorkOrder): string {
  const unapplied = order?.unappliedOptions ?? []
  // 电脑带了原因就按原因说；没带（老电脑）或一句也说不出来，走下面按旧码的那几句。
  if (order?.unappliedDetails?.length) {
    const lines = unappliedLines({ options: unapplied, details: order.unappliedDetails })
    if (lines.length) return lines.join(t('unapplied.join'))
  }
  if (unapplied.length === 0) return ''
  const hasModel = unapplied.includes('model')
  const hasEffort = unapplied.includes('effort')
  if (hasModel && hasEffort) return t('actionCenter.flow.stepUnappliedBoth')
  if (hasModel) return t('actionCenter.flow.stepUnappliedModel')
  if (hasEffort) return t('actionCenter.flow.stepUnappliedEffort')
  // 🔴 认不出的码一律不显示，是这个函数原本的纪律；但那条纪律有个前提——
  // **每一个服务端真的会发出来的码，这里都得认得**。不然「如实说」在服务端那侧成立、
  // 到界面这一层又变回静默。appMCP 与 images 此前正是这样漏出去的。
  if (unapplied.includes('appMCP')) return t('actionCenter.flow.stepUnappliedApps')
  if (unapplied.includes('images')) return t('actionCenter.flow.stepUnappliedImages')
  // 这台机器上取不到 GitHub 登录态：要推分支、开 PR 的步骤会做不成，
  // 而这件事此前只躺在执行体的报告正文里，卡片上一个字都没有。
  if (unapplied.includes('githubToken')) return t('actionCenter.unapplied.githubToken')
  // 这一步声明了只读，而那个智能体没有真正拦得住写的只读档：
  // 它照常跑，只是「只读」这一项没有完全生效。不说出来，用户看到的就是一个假的保证。
  if (unapplied.includes('strictReadOnly')) return t('actionCenter.unapplied.strictReadOnly')
  return ''
}

/**
 * 步骤上的「模型 · 深度」简写：模型用产品叫法，深度用智能体自己的档位名，两样都缺就是空串。
 */

export function stepRunCompact(node: ActionPlanNode, order?: WorkOrder, labels?: Readonly<Record<string, string>> | null): string {
  const model = modelDisplayName((order?.model ?? node.model) ?? '', labels)
  const effort = effortLevelName((order?.effort ?? node.effort) ?? '')
  if (model && effort) return t('actionCenter.flow.stepRunCompact', { model, effort })
  return model || effort
}

/**
 * 这一步上一次有动静是多久以前。
 *
 * 🔴 用户 2026-08-25：「这行动是卡住了么？状态依然没有任何变化，看起来还以为进行的很顺利呢」。
 * 「已用多久」只会变大，它跟「正在努力干活」长得一模一样；分得出死活的是**上一次动静**。
 *
 * 读不出来就返回空串——什么都不说，绝不编一个时间出来：一场行动最危险的状态不是失败，
 * 是「看起来在跑」，而编出来的活性信号正是在制造这种假象。
 */

// 计划改版看得出差别（[判据 C2]）：新增、去掉、改了目标各一行。
export function planDiffLines(
  previous: ActionPlanNode[],
  current: ActionPlanNode[],
): FlowDiffLine[] {
  const before = new Map(previous.map((node) => [node.id, node]))
  const after = new Map(current.map((node) => [node.id, node]))
  const lines: FlowDiffLine[] = []
  // 🔴 「第几步」只能有一个说法。
  //
  // 上面那张步骤清单按依赖排序编号（orderedPlanNodes），而这里此前按服务端返回的顺序
  // （node_id 字典序）数——两套序号撞在一起，于是生产实拍里清单写着
  // 「① 调查推进步骤码 ② 交付步骤码修复」，提示却写「第 1 步现在是『交付步骤码修复』」。
  orderedPlanNodes(current).forEach((node, index) => {
    const old = before.get(node.id)
    if (!old) {
      lines.push({
        tone: 'add',
        text: t('actionCenter.flow.diffAdded', { n: index + 1, name: nodeLabel(node) }),
      })
      return
    }
    if (old.title !== node.title) {
      lines.push({
        tone: 'mod',
        text: t('actionCenter.flow.diffChanged', { n: index + 1, name: nodeLabel(node) }),
      })
    } else if (old.objective !== node.objective) {
      // 标题没变、只是说明变了，就别说「改为」——那会让人以为这一步换成了别的事。
      lines.push({
        tone: 'mod',
        text: t('actionCenter.flow.diffObjectiveChanged', { n: index + 1, name: nodeLabel(node) }),
      })
    }
  })
  for (const node of previous) {
    if (!after.has(node.id)) {
      lines.push({ tone: 'del', text: t('actionCenter.flow.diffRemoved', { name: nodeLabel(node) }) })
    }
  }
  return lines
}

// 哪些信号文案带「哪一步」这个位：取不到步骤名时换成不带它的那一条，
// 绝不回落到节点 id 或工单号——那两个都是内部标识。
export const SIGNAL_KEYS_WITH_STEP = new Set<MessageKey>(['actionCenter.flow.stepFailed'])

export const signalLabels: Record<string, MessageKey> = {
  worker_turn_idle: 'actionCenter.flow.workerIdle',
  worker_blocked: 'actionCenter.flow.workerBlocked',
  worker_needs_review: 'actionCenter.flow.needsReview',
  // 🔴 无人值守那一步失败了要在流里看得见。
  //
  // 此前失败只写进工单状态，一条事件都不产生：生产实拍里时间线停在「派给 ubuntu · claude：
  // ⑤ 补界面与真人交接」之后一片空白，顶部还写着「执行中 · 已完成 3/7」，
  // 而链条 52 分钟前就断了。
  worker_failed: 'actionCenter.flow.stepFailed',
  work_order_failed: 'actionCenter.flow.stepFailed',
  work_order_blocked: 'actionCenter.flow.stepBlocked',
}

// 点是纯视觉，必须有文本替身：读屏用户要能知道这一条属于哪一档。
const flowNodeLabelKeys: Record<FlowNodeTier, MessageKey> = {
  you: 'actionCenter.flow.node.you',
  waiting: 'actionCenter.flow.node.waiting',
  answered: 'actionCenter.flow.node.answered',
  result: 'actionCenter.flow.node.result',
  system: 'actionCenter.flow.node.system',
}

export function flowNodeLabel(tier: FlowNodeTier): string {
  return t(flowNodeLabelKeys[tier])
}
