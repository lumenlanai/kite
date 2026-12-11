import { computed, ref, type Ref } from 'vue'
import { actionCenterShortLabel, nodeLabel, projectWaitingOnHuman, stepIsLive, translatedValue, workOrderReasonLabel } from './labels'
import { durationText } from './leadCallText'
import { sameHumanCopy, splitMachinePayload } from './machinePayload'
import { SIGNAL_KEYS_WITH_STEP, flowRank, orderedPlanNodes, planDiffLines, reportStepLabel, signalLabels, stepDetailOf, stepMark, stepRunCompact, stepUnapplied, type FlowDiffLine } from './stepText'
import { clockTime } from './timeText'
import { waitHeadline } from './waitText'
import { flowNodeTier, type FlowKind, type FlowNodeTier, type FlowWho } from '../actionTimeline'
import { type ActionPlan, type ActionPlanNode, type LeadInvocation, type ActionPlanTarget, type ActionProject, type ActionProjectDetail, type DecisionInboxEvent, type HeadlessCall, type WorkOrder, type WorkReport } from '../../api/actionCenter'
import { t, type MessageKey } from '../../i18n'
import { askText } from '../../util/actionAsk'
import { useModelLabels } from '../../composables/useModelLabels'

// ── 计划：树进右栏抽屉，说明与步骤清单进流 ────────────────────────────────────
export interface PlanNodeRow {
  /** 空 = 这张工单不属于任何计划节点（委托任务与历史行动）。 */
  node?: ActionPlanNode
  order?: WorkOrder
  dependsOnLabels: string[]
}

export interface FlowStep {
  mark: string
  /** 这一步是计划里的哪个节点。右栏点一行滚到这里来。 */
  nodeId: string
  /** 这一步的名字（领队单独起的短名）。 */
  name: string
  /** 名字之外的正文：背景、验收细节。名字已经说过的那一行不重复。 */
  detail: string
  /** 交给谁：已经派出去的是实际目标，还没派的是计划里写的目标。 */
  target: string
  /** target 说的是「计划交给谁」而不是「正在谁那儿做」。 */
  planned: boolean
  /** 备选目标（悬停可见），没有就是空串。 */
  fallbacks: string
  state: string
  stateLabel: string
  /** 这一步此刻正在做：界面上要有活着的动静，而不是一个静止的词。 */
  live: boolean
  /** 这一步是什么时候开工的，用来显示「已用多久」。没派出去时是空串。 */
  startedAt: string
  /** 用了什么模型、想多深。没要求时是空串。 */
  /** 「按什么跑」：模型与思考深度，跟在标题那一行。 */
  runCompact: string
  /** 上一次有动静是多久以前。空 = 说不出来，那就什么都不说。 */
  lastSign: string
  /** 要求了但那台机器上的这一家做不到——如实说，不假装生效。 */
  unapplied: string
  /** 这一步为什么停下了 / 为什么没做成。空串表示没有这回事。 */
  failure: string
  /** 展开之后有没有东西可看：全空的步骤不给展开记号。 */
  hasMore: boolean
  /**
   * 这一步此刻那张工单。没有 = 还没派出去。
   *
   * 🔴 它是「这一步卡住了我能做什么」的出口所在。2026-09-04：一步在
   * 「正在安排」上停了 20 分钟，而计划里那一行只有一个状态芯片——取消与重试当时
   * 只挂在报告卡与无计划工单上，用户看得见问题、碰不到出口，最后只能结束整场行动。
   */
  order?: WorkOrder
  /**
   * 这一步被归成哪一类活。悬停可见，不占正文行——
   * 类别是给调度看的（对上机器设置里写的「擅长 / 避免」），不是给人读的主线索。
   * 领队从用户自己的词表里选，所以**原样显示、不翻译**。没标时是空串。
   */
  kind: string
}

export interface FlowEntry {
  id: string
  kind: FlowKind
  at: number
  rank: number
  time: string
  who: FlowWho
  /** 竖轴上那个点的档位（[判据 C7]）。派生自 kind / who / 是否已答复。 */
  node: FlowNodeTier
  whoName: string
  meta: string
  say: string
  machine: string
  steps: FlowStep[]
  diff: FlowDiffLine[]
  chips: string[]
  note: string
  // 等待条目下面摊开的阻塞明细，每行一条候选目标。
  extraLines?: string[]
  tone: '' | 'warn'
  /**
   * 这段正文按 Markdown 渲染。
   *
   * 只给**agent 自己写的成品文本**开：执行体的报告与领队的结论本来就是 Markdown——
   * 生产实拍里 `**加粗**` 显示成字面星号、反引号满屏、`-` 列表不成列表，最要命的是链接：
   * `[示例 PR](https://github.com/example/planner/pull/1)` 整串裸露，最该点开的东西点不了。
   * 云鸢自己组的句子、用户自己说的话不走这条——它们是纯文本，按 Markdown 解析只会
   * 把无意的星号和下划线吃掉。
   */
  markdown?: boolean
  /** 报告被截断时，截断前有多少字（0 / 缺省 = 没截断）。 */
  truncatedTotal?: number
  event?: DecisionInboxEvent
  /** 「需要你本人点头」那一行对应的、还在等的提问：挂它在牌堆里那张卡的入口。 */
  waitAsk?: DecisionInboxEvent
  order?: WorkOrder
  report?: WorkReport
}
/** 时间线要读的外部状态与文案函数：都由行动中心页面提供。 */
export interface TimelineDeps {
  detail: Readonly<Ref<ActionProjectDetail | null>>
  inbox: Readonly<Ref<DecisionInboxEvent[]>>
  planRevisions: Readonly<Ref<ActionPlan[]>>
  planRevisionNodes: Readonly<Ref<Record<number, ActionPlanNode[]>>>
  selectedProject: Readonly<Ref<ActionProject | null>>
  leadInvocations: Readonly<Ref<LeadInvocation[]>>
  nowTick: Readonly<Ref<number>>
  projectRunningCalls: Readonly<Ref<HeadlessCall[]>>
  fromOtherProduct: Readonly<Ref<boolean>>
  delegateSourceName: Readonly<Ref<string>>
  machineName: (id: string) => string
  nodeBlockedOnHuman: (state: string) => boolean
  liveNodeStateText: (node: { state: string; workOrderId?: string }, order?: WorkOrder) => string
  nodeStateText: (node: { state: string; workOrderId?: string }) => string
  waitNote: (reason?: string, detail?: string) => string
  waitBlockerSummary: () => string[]
  quotaPauseNotice: Readonly<Ref<string>>
   flowEl: Readonly<Ref<HTMLElement | null>>
  askCardOf: (event: DecisionInboxEvent) => string | null
}

export function useActionTimeline(deps: TimelineDeps) {
  const { labelsFor } = useModelLabels()
  const { detail, inbox, leadInvocations, planRevisions, planRevisionNodes, selectedProject, nowTick, projectRunningCalls, fromOtherProduct, delegateSourceName, machineName, nodeBlockedOnHuman, liveNodeStateText, nodeStateText, waitNote, waitBlockerSummary, quotaPauseNotice, flowEl, askCardOf } = deps

  const inboxReasonByOrder = computed(() => {
    const out = new Map<string, { reason: string; attempt?: number }>()
    for (const event of inbox.value) {
      if (event.workOrderId && event.payload.reason && !event.ackedAt) {
        out.set(event.workOrderId, { reason: event.payload.reason, attempt: event.attempt })
      }
    }
    return out
  })

  // 🔴 失败原因只跟着**这一次尝试**走。
  //
  // 2026-09-05 生产实拍：第 ② 步返工后已经交回、领队也验收了，步骤行上却还挂着上一次
  // 「用满了时间上限被中止」的红字——那条信号属于第 1 次尝试，工单已经是第 2 次了。
  // 服务端在派出新尝试时会结清旧信号；这里再按尝试次数过滤一遍，推送慢一步也不会说错话。
  function stepFailureReason(order?: WorkOrder): string {
    if (!order) return ''
    const entry = inboxReasonByOrder.value.get(order.id)
    if (!entry) return ''
    if (entry.attempt !== undefined && entry.attempt !== order.attempt) return ''
    return entry.reason
  }

  const planNodes = computed(() => detail.value?.planNodes ?? [])

  const orderByNodeId = computed(() => {
    const out = new Map<string, WorkOrder>()
    for (const order of detail.value?.workOrders ?? []) {
      if (!order.planNodeId) continue
      const previous = out.get(order.planNodeId)
      // 一个节点可以有多张工单（重试、换降级目标各一张）：显示最新那张。
      if (!previous || order.createdAt > previous.createdAt) out.set(order.planNodeId, order)
    }
    return out
  })

  // 批次 = 依赖深度：同一深度的节点是「能一起做的一批」。这不是服务端的概念，是把 dependsOn
  // 画给人看的方式——用户看到的「第 2 批」就是「等第 1 批做完才能开始的那些」。
  const planBatches = computed(() => {
    const nodes = planNodes.value
    if (nodes.length === 0) return [] as Array<{ index: number; rows: PlanNodeRow[] }>
    const byId = new Map(nodes.map((node) => [node.id, node]))
    const depth = new Map<string, number>()
    const resolve = (id: string, visiting: Set<string>): number => {
      const cached = depth.get(id)
      if (cached !== undefined) return cached
      // 环在服务端建计划时就被拒了；这里只是不让界面死循环。
      if (visiting.has(id)) return 0
      visiting.add(id)
      const deps = byId.get(id)?.dependsOn ?? []
      const value = deps.length === 0 ? 0 : Math.max(...deps.map((dep) => resolve(dep, visiting))) + 1
      visiting.delete(id)
      depth.set(id, value)
      return value
    }
    const batches = new Map<number, PlanNodeRow[]>()
    for (const node of nodes) {
      const level = resolve(node.id, new Set())
      // 依赖显示成它的目标，不是节点 id——id 是内部标识，用户看了做不了任何事。
      const dependsOnLabels = node.dependsOn.map((dep) => {
        const target = byId.get(dep)
        return target ? nodeLabel(target) : dep
      })
      const row: PlanNodeRow = { node, order: orderByNodeId.value.get(node.id), dependsOnLabels }
      batches.set(level, [...(batches.get(level) ?? []), row])
    }
    return [...batches.entries()]
      .sort((a, b) => a[0] - b[0])
      .map(([level, rows]) => ({ index: level + 1, rows }))
  })

  // 不属于任何计划节点的工单：委托任务与本版之前的历史行动。它们仍要看得见，
  // 只是不进批次视图——硬塞进去会让「第几批」变成一句谎话。
  const unplannedRows = computed<PlanNodeRow[]>(() =>
    (detail.value?.workOrders ?? [])
      .filter((order) => !order.planNodeId)
      .map((order) => ({ order, dependsOnLabels: [] })),
  )

  const planProgress = computed(() => detail.value?.planProgress ?? null)

  const leadInvocationRows = computed(() => {
    const byId = new Map(planNodes.value.map((node) => [node.id, nodeLabel(node)]))
    return leadInvocations.value.map((invocation) => ({
      invocation,
      nodeLabels: (invocation.nodeIds ?? []).map((id) => byId.get(id) ?? id),
    }))
  })

  // 哪几步被展开了。
  //
  // 🔴 默认全收起。六步各带两行正文，一屏就被计划吃掉大半——而用户来这一页多半是想
  // 看「到哪一步了」，不是逐字读每一步的交待。正文一直都在，点开就是，不必先滚过去。
  const expandedSteps = ref<Set<string>>(new Set())

  function toggleStep(nodeId: string): void {
    const next = new Set(expandedSteps.value)
    if (next.has(nodeId)) next.delete(nodeId)
    else next.add(nodeId)
    expandedSteps.value = next
  }

  // 右栏点一行，滚到主区那一步。
  //
  // 右栏是索引，详情在主区——点了要真的到得了，否则「只放名字」就成了把信息藏起来。
  // 那一步可能还没渲染出来（时间线是懒加载的），找不到就什么都不做，不弹错。
  function focusPlanStep(nodeId: string): void {
    // 从右栏索引点过来的人是想看这一步的细节：顺手展开它，否则跳过去只看到一行标题。
    if (!expandedSteps.value.has(nodeId)) toggleStep(nodeId)
    const target = document.querySelector<HTMLElement>(`.ac-step[data-node="${CSS.escape(nodeId)}"]`)
    if (!target) return
    target.scrollIntoView({ behavior: 'smooth', block: 'center' })
    target.classList.add('flash')
    window.setTimeout(() => target.classList.remove('flash'), 1200)
  }

  // 首屏只渲染前三行，其余折叠。
  //
  // 🔴 「要不要折」由**实测**说了算，不由字数猜。按字数猜有两个必错的方向：中文一行放得下约 42 字、
  // 英文约 72 个字符，取任何一个常数在另一种语言上都会错；而窗口一窄，同一段话的行数还会变。
  // 所以：正文一律先按三行夹住，再量一次「夹住之后有没有被截掉」——被截掉才给展开按钮。
  const clipOverflow = ref<Record<string, boolean>>({})

  function measureClips() {
    const host = flowEl.value
    if (!host) return
    const next = { ...clipOverflow.value }
    let changed = false
    for (const node of host.querySelectorAll<HTMLElement>('.ac-say.clip')) {
      const id = node.dataset.sayId
      if (!id) continue
      const overflowing = node.scrollHeight - node.clientHeight > 1
      if (next[id] !== overflowing) {
        next[id] = overflowing
        changed = true
      }
    }
    if (changed) clipOverflow.value = next
  }

  // ── 时间线（[判据 C3]）────────────────────────────────────────────────────────
  //
  // 素材全部来自现有的五个读接口，由 web 归并成一条按时间排的消息序列（**不新增行动侧读接口**，
  // 服务端投影是三期）。同一时刻的事件按固定 rank 定序，保证同一份数据每次渲染顺序一致——
  // 顺序会抖的流不叫叙事。
  //
  // 🟡 投影本身一个字不动，只多派生一个「节点档位」：
  // 左侧那条竖轴上的点分四档，档位从 kind / who / 是否已答复推得出来，不需要任何新数据。
  // FlowKind / FlowWho 的定义随之搬进 ./actionTimeline，好让分档函数在单测里直接验。


  function flowEntry(kind: FlowKind, id: string, at: string, patch: Partial<FlowEntry>): FlowEntry {
    const parsed = Date.parse(at)
    const merged: FlowEntry = {
      id, kind,
      at: Number.isFinite(parsed) ? parsed : 0,
      rank: flowRank[kind],
      time: clockTime(at),
      who: 'system', node: 'system', whoName: '', meta: '', say: '', machine: '',
      steps: [], diff: [], chips: [], note: '', extraLines: [], tone: '',
      markdown: false, truncatedTotal: 0,
      ...patch,
    }
    // 档位在这里一次算完：投影里每条消息的构造都要经过这个口子，漏不掉一条。
    merged.node = flowNodeTier(kind, merged.who, Boolean(merged.event?.ackedAt))
    return merged
  }

  function orderLabel(order: WorkOrder): string {
    const node = planNodes.value.find((item) => item.id === order.planNodeId)
    return node ? nodeLabel(node) : actionCenterShortLabel(order.objective)
  }

  // reportStepLabel 写报告卡的那句标题：blocked / partial 不说「做完了」。
  // liveCallOf 取这张工单此刻那次在途调用。没有 = 这一步此刻没有进程在跑。
  function liveCallOf(order: WorkOrder | undefined): HeadlessCall | undefined {
    if (!order) return undefined
    return projectRunningCalls.value.find((call) => call.workOrderId === order.id)
  }

  /**
   * attemptStartedAt 取**这一次尝试**真正开始的时刻。
   *
   * 🔴 同一张工单被打回返工后，第二次尝试与第一次共用一个 createdAt。
   *
   * 把计时的首选换成了在途调用（那是最准的），但兜底仍然落在建单时刻——
   * 而返工恰恰最容易走到兜底：在途调用要等下一轮刷新才出现在列表里。
   * 2026-09-04 （ap_a350fe65 / wo_a60d92b7）：第二次尝试 14:28:14 起，
   * 两分钟后那一行写着「已用 29m 9s」——从第一次尝试的建单时刻算起。
   *
   * 回执按 (workOrderId, attempt) 记着每一次真正的开始时刻，正是这里缺的那个值。
   */
  function attemptStartedAt(order: WorkOrder | undefined): string {
    if (!order) return ''
    const receipt = (detail.value?.attemptReceipts ?? []).find(
      (item) => item.workOrderId === order.id && item.attempt === order.attempt,
    )
    return receipt?.startedAt ?? ''
  }

  function stepNumberOf(nodeId?: string): number {
    if (!nodeId) return 0
    const index = orderedPlanNodes(planNodes.value).findIndex((node) => node.id === nodeId)
    return index < 0 ? 0 : index + 1
  }

  /** 一个计划目标写成「机器 · 智能体」。 */
  function targetLabel(target: ActionPlanTarget): string {
    return t('actionCenter.flow.stepTarget', {
      machine: machineName(target.machineId), agent: target.agent,
    })
  }

  function stepLastSign(order?: WorkOrder): string {
    if (!order) return ''
    const raw = detail.value?.lastTurnAt?.[order.id]
    if (!raw) return ''
    const at = Date.parse(raw)
    if (!Number.isFinite(at)) return ''
    return durationText((nowTick.value - at) / 1000)
  }

  /**
   * 把一版计划里的步骤渲染成流里的卡片。
   *
   * frozen=true 表示这是**历史版本**：它是一张过去的快照，不是此刻的状态。
   *
   * 🔴 不冻结的后果是历史卡片永远在计时：2026-09-03 生产实拍，
   * 一场已经「已完成」的行动里，第 1 版计划卡上那一步还写着「进行中 · 已用 39m15s」
   * 并继续往上涨——它当时确实是 running，而那一版再也不会更新了。
   */
  function planStepsOf(nodes: ActionPlanNode[], frozen = false): FlowStep[] {
    return orderedPlanNodes(nodes).map((node, index) => {
      const stuck = nodeBlockedOnHuman(node.state)
      const order = orderByNodeId.value.get(node.id)
      const planned = (node.recommendedTargets ?? [])[0]
      const fallbacks = [
        ...(node.recommendedTargets ?? []).slice(1),
        ...(node.fallbackTargets ?? []),
      ]
      // 已经派出去了就说「在谁那儿做」；还没派就说「打算交给谁」——这是计划的一部分，
      // 用户要能在开工前就看见，而不是等派完了才知道。
      let target = t('actionCenter.flow.stepPending')
      if (order) {
        target = t('actionCenter.flow.stepTarget', {
          machine: machineName(order.targetMachine), agent: order.targetAgent,
        })
      } else if (planned) {
        target = t('actionCenter.flow.stepPlanned', { target: targetLabel(planned) })
      }
      return {
        mark: stepMark(index),
        nodeId: node.id,
        name: nodeLabel(node),
        detail: stepDetailOf(node),
        target,
        planned: !order && Boolean(planned),
        fallbacks: fallbacks.length > 0
          ? t('actionCenter.flow.stepFallbacks', {
            targets: fallbacks.map(targetLabel).join('、'),
          })
          : '',
        // 已交回的步骤不再算「进行中」那一态：标签后面不该再跟着「说到一半」的省略号。
        state: !frozen && order?.state === 'reported' && node.state === 'running' ? 'reported' : node.state,
        stateLabel: frozen ? nodeStateText(node) : liveNodeStateText(node, order),
        // 历史版本不计时（见函数头），排队等派的也不算「正在做」。
        live: !frozen && !stuck && stepIsLive(node, order),
        // 🔴 计时的起点是**这一次执行**，不是这张工单第一次被建出来的时刻。
        //
        // 在途调用知道得最准：它就是此刻那一次。2026-09-04 ——领队把一步打回返工、
        // 第二次尝试刚建出来，界面上那一步却写着「已用 19m 35s」（从第一次算起），
        // 而此刻根本没有进程在跑。
        //
        // 🔴 回落到建单时刻**不能去掉**：有人值守那条路（PTY 会话）不走一次性调用，
        // 它的工单在跑时压根没有 in-flight call。只认 call 会让那一整条路的计时消失——
        // 单测当场拦下了这一处（「说不出上一次动静时一个字都不说」那两条）。
        //
        // 🔴 但建单时刻不能是**第二顺位**：同一张工单返工时它跨越了上一次尝试。
        // 中间垫一层「这一次尝试的回执开始时刻」——它按 (工单, attempt) 记，返工后就是新的那个；
        // 回执也拿不到时才落到建单时刻，PTY 那条路照旧。
        startedAt: liveCallOf(order)?.startedAt
          || attemptStartedAt(order)
          || order?.createdAt
          || '',
        runCompact: stepRunCompact(node, order, labelsFor(order?.targetMachine, order?.targetAgent)),
        lastSign: stepLastSign(order),
        unapplied: stepUnapplied(order),
        // 原因此前只在右栏那一坨里出现过；右栏收成索引之后，它必须跟着这一步走——
        // 「这一步没成」而不说为什么，是这一版要收的问题本身。
        failure: stepFailureReason(order) ? workOrderReasonLabel(stepFailureReason(order)) : '',
        hasMore: Boolean(
          stepDetailOf(node)
          || stepUnapplied(order)
          || stepFailureReason(order),
        ),
        kind: (node.taskKind ?? '').trim(),
        // 历史版本的计划不给出口：那些步骤属于过去那一版，动它没有意义。
        order: frozen ? undefined : order,
      }
    })
  }

  function orderOf(orderId?: string) {
    return (detail.value?.workOrders ?? []).find((item) => item.id === orderId)
  }

  function machineOfOrder(orderId?: string): string {
    const order = orderOf(orderId)
    return order ? machineName(order.targetMachine) : ''
  }

  // stepTitleOfOrder 取这张工单对应的那一步在计划里的标题。
  //
  // 🔴 拿不到就返回空串，由调用方换一句不带步骤名的话——**绝不回落到节点 id 或工单号**，
  // 那两个都是内部标识，摆给用户看等于什么都没说。
  function stepTitleOfOrder(orderId?: string): string {
    const order = orderOf(orderId)
    if (!order?.planNodeId) return ''
    const node = (detail.value?.planNodes ?? []).find((item) => item.id === order.planNodeId)
    return (node?.title ?? '').trim()
  }

  // planScaleLabel 把领队这版安排的规模说成一句人话：要几步、用几台机器（[判据 C4]）。
  //
  // 三种情形要分清：这一版的节点还没拉回来（说不出规模，如实说省略了）、真的零步
  //（领队认为不用派活，产出就是那段话本身）、以及正常的 N 步。
  function planScaleLabel(revision: number, nodes: ActionPlanNode[]): string {
    if (!(revision in planRevisionNodes.value)) return t('actionCenter.flow.planStepsOmitted')
    if (nodes.length === 0) return t('actionCenter.flow.planNoSteps')
    const machines = new Set<string>()
    for (const node of nodes) {
      for (const target of node.recommendedTargets ?? []) machines.add(target.machineId)
    }
    return machines.size
      ? t('actionCenter.flow.planScale', { steps: nodes.length, machines: machines.size })
      : t('actionCenter.flow.planScaleSteps', { steps: nodes.length })
  }

  const timeline = computed<FlowEntry[]>(() => {
    const project = selectedProject.value
    if (!project) return []
    const terminal = ['completed', 'failed', 'cancelled'].includes(project.state)
    const entries: FlowEntry[] = []

    // ① 发起 / 委托。brief 优先（委托方给的人话），没有就从机读任务书里收敛。
    const source = splitMachinePayload(project.brief ? project.brief : project.objective)
    const objectivePayload = project.brief
      ? splitMachinePayload(project.objective)
      : { human: '', machine: source.machine }
    const objectiveHuman = project.brief && sameHumanCopy(source.human, objectivePayload.human)
      ? ''
      : objectivePayload.human
    entries.push(flowEntry('delegate', 'delegate', project.createdAt, {
      who: 'app',
      // 其它产品委托来的、却没带来源名：写「其它产品」，不写成「你自己发起」，也不拿内部标识兜底。
      whoName: delegateSourceName.value || (fromOtherProduct.value ? t('actionCenter.flow.otherProduct') : t('actionCenter.flow.you')),
      meta: delegateSourceName.value || fromOtherProduct.value
        ? t('actionCenter.flow.startedByApp')
        : t('actionCenter.flow.startedBySelf'),
      say: source.human,
      // brief 在时，机读任务书整份都进附件；没有 brief 时，收敛剩下的那部分进附件。
      machine: project.brief
        ? [objectiveHuman, objectivePayload.machine].filter(Boolean).join('\n')
        : source.machine,
    }))

    // ② 领队的安排：每一版的说明 + 该版节点清单 + 与上一版的差别。
    const revisions = [...planRevisions.value].sort((a, b) => a.revision - b.revision)
    revisions.forEach((plan, index) => {
      const nodes = planRevisionNodes.value[plan.revision] ?? []
      const previous = index > 0
        ? planRevisionNodes.value[revisions[index - 1].revision] ?? []
        : []
      const detailText = splitMachinePayload(plan.originDetail)
      entries.push(flowEntry('plan', `plan-${plan.revision}`, plan.createdAt, {
        who: 'lead',
        whoName: t('actionCenter.flow.lead'),
        meta: index === 0
          ? t('actionCenter.flow.planArranged')
          : t('actionCenter.flow.planRevised'),
        say: detailText.human,
        machine: detailText.machine,
        steps: planStepsOf(nodes, index < revisions.length - 1),
        diff: previous.length && nodes.length ? planDiffLines(previous, nodes) : [],
        // 领队这版安排的规模：要几步、用几台机器（[判据 C4]）。数据现成，此前没人讲。
        chips: [planScaleLabel(plan.revision, nodes)],
        note: '',
      }))
    })

    // ③ 派单。
    for (const order of detail.value?.workOrders ?? []) {
      const step = stepNumberOf(order.planNodeId)
      entries.push(flowEntry('dispatch', `dispatch-${order.id}`, order.createdAt, {
        who: 'system',
        say: t('actionCenter.flow.dispatched', {
          machine: machineName(order.targetMachine),
          agent: order.targetAgent,
          name: step > 0 ? `${stepMark(step - 1)} ${orderLabel(order)}` : orderLabel(order),
        }),
      }))
    }

    // ④ 执行体交回来的东西。
    for (const report of detail.value?.workReports ?? []) {
      const order = (detail.value?.workOrders ?? []).find((item) => item.id === report.workOrderId)
      if (!order) continue
      const step = stepNumberOf(order.planNodeId)
      const body = splitMachinePayload(report.summary)
      // 修订号也进 id：同一次执行可以交回多份报告（返工），只按工单 + 次数会撞出重复的 key。
      const id = `report-${report.workOrderId}-${report.attempt}-${report.revision}`
      entries.push(flowEntry('report', id, report.createdAt, {
        who: 'worker',
        whoName: t('actionCenter.flow.stepTarget', {
          machine: machineName(order.targetMachine), agent: order.targetAgent,
        }),
        // 🔴 标题要按**这份报告说自己做成了什么**写，不能一律写「做完了」。
        //
        // 2026-09-04：执行体如实交回 blocked（「授权等待超时，未删除任何分支」），
        // 而卡片标题写着「做完了第 1 步」。用户扫一眼会以为这一步成了——报告正文里那句
        // 「一件事都没做」要往下读两行才看得到。
        meta: reportStepLabel(report.completionState, step),
        say: body.human,
        machine: body.machine,
        // 执行体的报告本来就是 Markdown。
        markdown: true,
        // 被截断过就说一句——用当前语言。
        truncatedTotal: report.summaryTotalRunes ?? 0,
        // 变更**说的是什么**，不是它的引用串：commit sha 与证据路径属于排障材料，
        // 用户在这里要读的是「它改了什么」。真要看引用，「看过程」里有。
        chips: report.changes.map((change) => change.summary).filter(Boolean),
        order,
        report,
      }))
    }

    // ⑤ 领队的裁决进流：此前它被当成「只给领队看的」过滤掉，而打回的理由正是用户最想看的一句。
    for (const event of inbox.value) {
      if (event.type === 'work_report_accepted' || event.type === 'changes_requested') {
        // 🔴 不是每一条验收通过都是领队看过的。
        //
        // 动作面整组可逆的步骤由云鸢按规则直接放行，不起领队复核。那种情况下：
        //   · 不能署名「领队」——那是把没发生的事说成发生了；
        //   · reason 是个内部码（auto.verdict.*），**绝不能原样显示**，
        //     文案键漏到界面上本身就是缺陷。
        const rawReason = event.payload.reason ?? ''
        const autoVerdict = rawReason.startsWith('auto.verdict.')
        entries.push(flowEntry('verdict', `verdict-${event.id}`, event.createdAt, {
          who: autoVerdict ? 'system' : 'lead',
          // system 条目不显示署名（模板走 .ac-sys 那一支），whoName 留空即可——
          // 关键是**不署名领队**：那一步领队确实没看过。
          whoName: autoVerdict ? '' : t('actionCenter.flow.lead'),
          meta: event.type === 'work_report_accepted'
            ? t('actionCenter.flow.accepted')
            : t('actionCenter.flow.changesRequested'),
          say: autoVerdict ? t('actionCenter.flow.autoVerdictNote') : rawReason,
        }))
        continue
      }
      if (event.type === 'decision_requested') {
        const asker = event.workOrderId ? machineOfOrder(event.workOrderId) : ''
        entries.push(flowEntry('ask', `ask-${event.id}`, event.createdAt, {
          who: event.workOrderId ? 'worker' : 'lead',
          whoName: asker || t('actionCenter.flow.lead'),
          // 前提已经消失、被云鸢作废掉的那条：说清「不必再答」。
          // 它跟「有人答过」都表现为已结清，但意思完全不同——不说明白，用户会以为自己漏答了。
          meta: event.payload.superseded
            ? (event.payload.reason === 'worker_gave_up'
              ? t('actionCenter.flow.askGaveUp')
              : t('actionCenter.flow.askSuperseded'))
            // 已经结清的就别再说「在等你回复」（汇流 DC-1 复审 W2）：答过的、随那一步失效的都是「问过你」。
            : event.ackedAt ? t('actionCenter.flow.askedYou') : t('actionCenter.flow.asking'),
          // 有码就按码组句（云鸢自己发的问）；没码才用原文（领队/执行体写的问话）。
          say: askText(event.payload),
          event,
        }))
        continue
      }
      if (event.type === 'user_message') {
        // 🔴 还在排队、没交出去的那句**不进时间线**。
        //
        // 时间线讲的是**已经发生的事**：它上面的每个节点都是既成事实，可以被跳转、被回看。
        // 而排队中的那句是**还没交付的意图**——它可改可撤。让一个能被编辑的东西出现在历史里，
        // 用户看到的就是「历史会自己变」。它此刻在输入区上方那一行里，那里才是它的位置。
        // 交给领队的那一刻（等你回复时立刻交、在跑时本轮结束带上去）它才进流。
        //
        // 唯一的例外是行动已经结束：那时输入区整块收起，没交出去的那句话不该凭空消失——
        // 它确实说过，只是这场行动结束前没能被读到，如实说出来。
        if (!event.ackedAt && !terminal) {
          continue
        }
        entries.push(flowEntry('mine', `mine-${event.id}`, event.createdAt, {
          who: 'me',
          whoName: t('actionCenter.flow.you'),
          say: event.payload.text ?? '',
          note: event.ackedAt
            ? t('actionCenter.flow.reachedLead')
            : t('actionCenter.flow.neverReachedLead'),
          event,
        }))
        continue
      }
      const signal = signalLabels[event.type]
      if (signal) {
        // 🔴 说清是**谁的哪一步**。
        //
        // owner 2026-09-02：「应该是具体哪个智能体的哪个任务没做成。」
        // 此前这行只带机器名（「ubuntu 上那一步没做成」），而旁边的计划卡片里
        // 明明有第几步、哪一家——用户扫时间线时却看不出来。
        const failedOrder = orderOf(event.workOrderId)
        const params = {
          machine: machineOfOrder(event.workOrderId) || '—',
          agent: failedOrder?.targetAgent || '—',
          step: stepTitleOfOrder(event.workOrderId),
        }
        // 只有失败那条有「说不出是哪一步」的备用文案；其余信号照旧用自己的那一条。
        const key = !params.step && SIGNAL_KEYS_WITH_STEP.has(signal)
          ? (`${signal}NoStep` as MessageKey)
          : signal
        entries.push(flowEntry('signal', `signal-${event.id}`, event.createdAt, {
          who: 'system',
          say: t(key, params),
          note: event.payload.reason ? workOrderReasonLabel(event.payload.reason) : '',
          tone: 'warn',
        }))
      }
    }

    // ⑥ 等名额与额度暂停：说清等谁、等多久。
    //
    // 🔴 永久阻塞现在落在 `waiting_decision` 上（见 projectWaitingOnHuman）。
    // 只认 `waiting_resource` 的话，那句说真因的主句会随着服务端改状态一起消失——
    // 剩下的只有一句「你想怎么办」，而用户读不到「为什么」。
    if (project.state === 'waiting_resource' || projectWaitingOnHuman(project)) {
      // 🔴 [汇流 DC-1 复审 W3] 金色是「等人」的信号，只给牌堆里真有一张在等的卡时用：
      // 说「需要你本人点头」的这一行挂上那张卡的入口，答复只在卡上；对不上卡的（那张卡已经答过、
      // 或者等的只是名额与额度）就是一条过程记录，用中性灰，不再喊你。
      const waitingOnHuman = projectWaitingOnHuman(project)
      const openAsk = waitingOnHuman
        ? inbox.value.find((event) => event.type === 'decision_requested' && !event.ackedAt && askCardOf(event))
        : undefined
      entries.push(flowEntry('wait', 'wait-resource', project.resourceWaitSince || project.updatedAt, {
        who: 'system',
        // 主句以前是写死的「没有空闲的执行名额……会在腾出名额后自动接着做」，
        // 不管真因是什么都这么说。实拍两次：一次真因是要人拍板（永远不会自愈），
        // 一次是额度，两次都说"等名额"，用户据此去调并发上限，调多少都没用。
        //
        // 🔴 上一版只分了「永久 / 临时」两支，**临时那一支仍然写死"等名额"**。
        // 2026-08-27 又实拍到同一种错：真因是额度数据太旧（`agent_quota_stale`），
        // 主句照样说「没有空闲执行名额」，而同一屏的明细写着「4 still free」、余量还有 69%。
        // 服务端码是对的、附注也是对的，**错的是最显眼的那一句**——用户先读它，
        // 于是又一次去调并发数。真因既然认得出来，就该由它来当主句。
        say: waitHeadline(project.resourceWaitReason),
        // 主句已经说了真因，附注只留数字明细，不重复同一句话。
        note: waitNote(project.resourceWaitReason, project.resourceWaitDetail),
        // 把 relay 算好的阻塞明细一并摊开：卡在哪一层、限额多少、已用几个。
        extraLines: waitBlockerSummary(),
        tone: openAsk || !waitingOnHuman ? 'warn' : '',
        waitAsk: openAsk,
      }))
    }
    if (quotaPauseNotice.value && project.quotaPausedAt) {
      entries.push(flowEntry('wait', 'wait-quota', project.quotaPausedAt, {
        who: 'system',
        say: quotaPauseNotice.value,
        tone: 'warn',
      }))
    }

    // ⑦ 终局的结论：领队交给用户的那段话。
    //
    // 🔴 它排在「已结束」那一行**之前**，而且署名领队：这是这场行动的产出，
    // 不是一条系统状态。此前它根本不存在——一场 43 分钟、三步全过的行动，终局只有
    // 计划卡片加一句「这个行动已经结束」，真正的结论要用户自己去读三份报告拼出来。
    const finalAnswer = (project.finalAnswer ?? '').trim()
    if (terminal && finalAnswer) {
      const answerBody = splitMachinePayload(finalAnswer)
      entries.push(flowEntry('answer', 'final-answer', project.updatedAt, {
        who: 'lead',
        whoName: t('actionCenter.flow.lead'),
        meta: t('actionCenter.flow.finalAnswer'),
        say: answerBody.human,
        machine: answerBody.machine,
        markdown: true,
      }))
    }

    // ⑧ 终态：做完了什么 / 为什么停。
    if (terminal) {
      // 没收口又没留下一句话时，终态那一句要把「往哪看」也说了。
      //
      // 2026-08-30 生产实况：一场跑了 1 小时 34 分、真产出三个 commit 的行动，
      // 终局只有一个孤零零的「失败」——用户看不到活干到哪了、下一步该做什么。
      // 🔴 这句话在界面出、不在服务端拼：结论位装的是领队写给用户的话，
      // 而服务端没有账号语言这个概念，那边拼出来的中文会原样出现在英文界面上。
      // 并进终态那一条而不是另起一条：另起一条会排在终态之前，
      // 读起来变成「没有收尾说明」在「这场行动没有全做完」之前，语序是反的。
      const failedKey = finalAnswer
        ? 'actionCenter.flow.finishedFailed'
        : 'actionCenter.flow.finishedFailedNoNote'
      entries.push(flowEntry('terminal', 'terminal', project.updatedAt, {
        who: 'system',
        say: translatedValue(
          project.state,
          {
            completed: 'actionCenter.flow.finishedCompleted',
            failed: failedKey,
            cancelled: 'actionCenter.flow.finishedCancelled',
          },
          'actionCenter.flow.finishedCompleted',
        ),
      }))
    }

    return entries.sort((a, b) => (a.at - b.at) || (a.rank - b.rank) || a.id.localeCompare(b.id))
  })

  // ── 说话：一个输入框，状态决定这句话怎么走（[判据 C6 / C6.1]）──
  //
  // 🔴 上一版在跑时把输入框收起来，让用户「先暂停才能说」。那是把一个实现约束原样翻译成了
  // 用户动作。现在照收：默认排在这一轮之后，要它立刻生效就从发送旁边选「立即发送，打断本轮」。

  return { planBatches, unplannedRows, planProgress, leadInvocationRows, expandedSteps, toggleStep, focusPlanStep, clipOverflow, measureClips, stepNumberOf, timeline }
}
