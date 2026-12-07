import { computed, ref } from 'vue'
import { canStopProject, isLeadless, terminalStates } from './labels'
import { cancelWorkOrder, deleteActionProject, errorCodeOf, fetchActionSessionReplay, fetchActionWorkOrderTurns, getActionProject, rearrangeAction, retryWorkOrder, setActionProjectState, startActionProject, type ActionProject, type ActionWorkerTurn, type DecisionInboxEvent, type WorkOrder } from '../../api/actionCenter'
import { isWorkflowRunId } from '../../api/workflows'
import { toastError, toastSuccess } from '../../composables/useToast'
import { t } from '../../i18n'
import { useRouter } from 'vue-router'
import { useActionAttentionStore } from '../../stores/actionAttention'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import { sessionPath } from '../../util/sessionRoute'
import type { useProjectLoader } from './useProjectLoader'
import type { useActionSay } from './useActionSay'
import type { ActionCenterState } from './useActionCenterState'

/** 改行动状态、重新安排、取消与重试、开终端回放等动作要用的页面状态与函数。 */
export interface ActionsDeps {
  attention: ReturnType<typeof useActionAttentionStore>
  composePrefill: ActionCenterState['composePrefill']
  confirmationBusy: ActionCenterState['confirmationBusy']
  decisions: ReturnType<typeof useDecisionsStore>
  detail: ActionCenterState['detail']
  fleet: ReturnType<typeof useFleetStore>
  inbox: ActionCenterState['inbox']
  leadUnreachableSeq: ActionCenterState['leadUnreachableSeq']
  loadProject: ReturnType<typeof useProjectLoader>['loadProject']
  machineName: (id: string) => string
  noLead: ReturnType<typeof useActionSay>['noLead']
  pendingConfirmation: ActionCenterState['pendingConfirmation']
  planRevisionNodes: ActionCenterState['planRevisionNodes']
  planRevisions: ActionCenterState['planRevisions']
  projectMutating: ActionCenterState['projectMutating']
  projects: ActionCenterState['projects']
  rearrangeBusy: ActionCenterState['rearrangeBusy']
  rearrangeOpen: ActionCenterState['rearrangeOpen']
  rearrangeTarget: ActionCenterState['rearrangeTarget']
  rearrangeWorkspace: ActionCenterState['rearrangeWorkspace']
  refreshAll: ReturnType<typeof useProjectLoader>['refreshAll']
  refreshProjects: ReturnType<typeof useProjectLoader>['refreshProjects']
  refreshWorkflows: () => Promise<void>
  replay: ActionCenterState['replay']
  requestedProjectId: ActionCenterState['requestedProjectId']
  resourceError: ActionCenterState['resourceError']
  resources: ActionCenterState['resources']
  router: ReturnType<typeof useRouter>
  say: ReturnType<typeof useActionSay>['say']
  sayText: ReturnType<typeof useActionSay>['sayText']
  selectWorkflow: (id: string) => void
  selectedId: ActionCenterState['selectedId']
  selectedProject: ActionCenterState['selectedProject']
  startNewAction: () => void
}

export function useProjectActions(deps: ActionsDeps) {
  const { attention, composePrefill, confirmationBusy, decisions, detail, fleet, inbox, leadUnreachableSeq, loadProject, machineName, noLead, pendingConfirmation, planRevisionNodes, planRevisions, projectMutating, projects, rearrangeBusy, rearrangeOpen, rearrangeTarget, rearrangeWorkspace, refreshAll, refreshProjects, refreshWorkflows, replay, requestedProjectId, resourceError, resources, router, say, sayText, selectWorkflow, selectedId, selectedProject, startNewAction } = deps

  function keepLeadShape(prev: ActionProject, next: ActionProject): ActionProject {
    if (!isLeadless(prev)) return next
    const { orchestratorProfileSnapshot: _lead, ...rest } = next
    return { ...rest, delegateMode: next.delegateMode ?? prev.delegateMode ?? 'direct' }
  }

  async function applyProjectState(project: ActionProject, state: 'running' | 'paused' | 'cancelled'): Promise<boolean> {
    if (projectMutating.value) return false
    projectMutating.value = true
    try {
      // 暂停 / 继续的回包可能带着领队快照；没有领队的行动回写时不能因此闪成「有领队」。
      const next = keepLeadShape(project, await setActionProjectState(project, state))
      // 🔴 行内 `×` 能终止**不是当前打开**的那一行：只有目标就是当前详情时才动 detail，
      // 否则会把另一场行动的项目头塞进正在看的这一场里。
      if (detail.value && detail.value.project.id === next.id) {
        detail.value = { ...detail.value, project: next }
      }
      projects.value = projects.value.map((item) => (item.id === next.id ? next : item))
      toastSuccess(
        state === 'paused'
          ? t('actionCenter.projectPaused')
          : state === 'running'
            ? t('actionCenter.projectResumed')
            : t('actionCenter.projectCancelled'),
      )
      // 暂停 / 继续 / 取消都会改变「有几件事在等你」：每一条都回一次源，让红点跟上（[判据 C4]）。
      void attention.refresh()
      if (selectedId.value === next.id) await loadProject(next.id, { silent: true })
      else await refreshProjects(true)
      return true
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
      return false
    } finally {
      projectMutating.value = false
    }
  }

  async function mutateProjectState(state: 'running' | 'paused' | 'cancelled') {
    const project = selectedProject.value
    if (!project) return
    if (state === 'cancelled') {
      pendingConfirmation.value = { kind: 'cancel-project', projectId: project.id }
      return
    }
    // 🔴 继续之前，先把输入框里那句话真的发出去。
    //
    // 页脚一直写着「已暂停 · 你说的会在继续时交给领队」，而 2026-09-03 生产实拍：
    // 在暂停态打完字点「继续这场行动」，那句话**原封不动留在输入框里**——
    // 要再点一次「发送」才进队列。界面承诺过的事没做，比不承诺更伤。
    if (state === 'running' && sayText.value.trim()) {
      await say()
      // 那句话没能发出去（网络、状态刚变）时不继续：继续之后它就不是「暂停时说的话」了，
      // 用户以为它会被带上去，而实际上它还在框里。
      if (sayText.value.trim()) return
    }
    await applyProjectState(project, state)
  }

  // 左栏行内的 `×`：终止入口最短的一条路（[判据 C2]）。走的是抬头「到此为止」同一条确认框与
  // 同一个状态迁移，不另开第二套语义。
  function stopProjectFromList(project: ActionProject) {
    if (!canStopProject(project) || projectMutating.value) return
    pendingConfirmation.value = { kind: 'cancel-project', projectId: project.id }
  }

  // 可选的机器与智能体：只列这场行动此刻**真的能用**的那些（在线且已装）。
  // 列一个用不了的目标，等于把失败推到派活那一刻才发生。
  const rearrangeTargets = computed(() =>
    (resources.value?.targets ?? [])
      .filter((target) => target.online && target.installed)
      .map((target) => ({
        value: `${target.machineId}\u0000${target.agent}`,
        label: `${machineName(target.machineId)} · ${target.agent}`,
      })),
  )

  // 改判的边界：终态的行动没什么可安排的了。
  const canRearrange = computed(() => {
    const state = selectedProject.value?.state
    return !!state && !terminalStates.includes(state)
  })

  // 「换个方式办」挂在最新那一版安排上——安排是被后一版替换的，改判作用在当前那一版。
  // 只有一版时它就是第一版，也就是判据 C4 说的那条流内第一条实质消息。
  const latestPlanEntryId = computed(() => {
    const latest = planRevisions.value.reduce(
      (max, plan) => Math.max(max, plan.revision), 0,
    )
    return latest ? `plan-${latest}` : ''
  })

  // currentArrangementLabel 是这场行动此刻真正会派给谁——改派之后它立刻变，且刷新还在。
  const currentArrangementLabel = computed(() => {
    const snapshot = selectedProject.value?.orchestratorProfileSnapshot
    if (!snapshot || noLead.value) return ''
    const machine = machineName(snapshot.machineId ?? '')
    const agent = (snapshot.agent ?? '').trim()
    return agent ? `${machine} · ${agent}` : machine
  })

  // 「刚刚变过」的两条稳定码：CAS 撞上了，重取一次版本号再提交就好。
  const staleRevisionCodes = new Set(['conflict', 'invalid_state'])

  /**
   * 带一次「重取版本号再试」的提交。
   *
   * 🔴 只重试**一次**：第二次还撞，说明状态真的在被别人连续改，那时候如实报错比默默循环好。
   * 重取用的是服务端此刻那一行，不是本地缓存——本地那份正是撞冲突的原因。
   */
  async function withFreshRevision<T>(
    project: ActionProject,
    submit: (revision: number) => Promise<T>,
  ): Promise<T> {
    try {
      return await submit(project.revision)
    } catch (e) {
      if (!staleRevisionCodes.has(errorCodeOf(e))) throw e
      const fresh = await getActionProject(project.id)
      if (detail.value && detail.value.project.id === fresh.project.id) {
        detail.value = { ...detail.value, project: fresh.project }
      }
      projects.value = projects.value.map((item) =>
        item.id === fresh.project.id ? fresh.project : item,
      )
      return await submit(fresh.project.revision)
    }
  }

  function toggleRearrange() {
    rearrangeOpen.value = !rearrangeOpen.value
    if (!rearrangeOpen.value) return
    rearrangeTarget.value = ''
    rearrangeWorkspace.value = ''
  }

  async function applyRearrange(replan: boolean) {
    const project = selectedProject.value
    if (!project || rearrangeBusy.value) return
    const [machineId = '', agent = ''] = rearrangeTarget.value
      ? rearrangeTarget.value.split('\u0000')
      : []
    const workspace = rearrangeWorkspace.value.trim()
    if (!machineId && !workspace && !replan) {
      toastError(t('actionCenter.rearrange.nothingToChange'))
      return
    }
    rearrangeBusy.value = true
    try {
      // 🔴 撞上「刚刚变过」时**自己重取一次再提交**。
      //
      // 2026-09-03 生产实拍：连点「重新拆一次」与「继续」，界面弹一条红色的
      // 「行动项目状态刚刚发生变化，请刷新后重试」，操作被丢弃、面板还开着——
      // 而行动状态每二十秒就会动一次（等待重试、进度推送），撞上是常态不是意外。
      // 用户要的是「按我说的办」，不是「你自己去刷新一下再来一遍」。
      const result = await withFreshRevision(project, (revision) => rearrangeAction(project.id, {
        revision,
        ...(machineId ? { machineId, agent } : {}),
        ...(workspace ? { workspace } : {}),
        ...(replan ? { replan: true } : {}),
      }))
      rearrangeOpen.value = false
      rearrangeTarget.value = ''
      rearrangeWorkspace.value = ''
      // 已经派出去活之后改判不是无损的：这时它按既有暂停语义停下——不再派新的，
      // 在跑的那一步跑完。如实说给用户，别让他以为什么都没发生。
      // 🔴 暂停与重拆可以同时发生，那就两件事都说。
      //
      // 2026-09-03 生产实拍：点「重新拆一次」之后只看到「已经派出去的那一步会跑完，
      // 这场行动先停下等你继续」——领队其实正在重新拆，而用户从这句话里读到的是
      // 「它只是停了」，于是以为自己什么都没触发。
      if (result.paused && result.replanning) {
        toastSuccess(t('actionCenter.rearrange.pausedAndReplanning'))
      } else if (result.paused) {
        toastSuccess(t('actionCenter.rearrange.pausedNotice'))
      } else if (result.replanning) {
        toastSuccess(t('actionCenter.rearrange.replanning'))
      } else {
        toastSuccess(t('actionCenter.rearrange.applied'))
      }
      await refreshProjects(true)
      await loadProject(project.id, { silent: true })
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
    } finally {
      rearrangeBusy.value = false
    }
  }

  async function startDraftProject() {
    const project = selectedProject.value
    if (!project || project.state !== 'draft' || projectMutating.value) return
    projectMutating.value = true
    try {
      const result = await startActionProject(project)
      detail.value = detail.value ? { ...detail.value, project: result.project } : null
      projects.value = projects.value.map((item) =>
        item.id === result.project.id ? result.project : item,
      )
      toastSuccess(t('actionCenter.draftStarted'))
      await loadProject(result.project.id, { silent: true })
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
    } finally {
      projectMutating.value = false
    }
  }

  async function deleteSelectedProject() {
    const project = selectedProject.value
    if (!project || !['completed', 'failed', 'cancelled'].includes(project.state) || projectMutating.value) {
      return
    }
    pendingConfirmation.value = { kind: 'delete-project', projectId: project.id }
  }

  async function deleteProject(project: ActionProject): Promise<boolean> {
    if (projectMutating.value) return false
    projectMutating.value = true
    try {
      await deleteActionProject(project)
      projects.value = projects.value.filter((item) => item.id !== project.id)
      toastSuccess(t('actionCenter.projectDeleted'))
      const next = projects.value[0]?.id ?? ''
      selectedId.value = next
      if (next) {
        await loadProject(next)
      } else {
        detail.value = null
        resources.value = null
        inbox.value = []
        planRevisions.value = []
        planRevisionNodes.value = {}
        resourceError.value = ''
      }
      return true
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
      return false
    } finally {
      projectMutating.value = false
    }
  }

  async function retry(order: WorkOrder) {
    const project = selectedProject.value
    if (!project) return
    try {
      await retryWorkOrder(project.id, order)
      toastSuccess(t('actionCenter.returnedToQueue'))
      await loadProject(project.id, { silent: true })
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
    }
  }

  async function cancelOrder(order: WorkOrder) {
    const project = selectedProject.value
    if (!project) return
    pendingConfirmation.value = { kind: 'cancel-order', projectId: project.id, orderId: order.id }
  }

  async function cancelOrderNow(project: ActionProject, order: WorkOrder): Promise<boolean> {
    try {
      await cancelWorkOrder(project.id, order)
      toastSuccess(t('actionCenter.orderCancelled'))
      // 一张工单进终态就可能让某条提问失去意义——服务端会重算，红点跟着回源一次（[判据 C4]）。
      void attention.refresh()
      await loadProject(project.id, { silent: true })
      return true
    } catch (e) {
      toastError(e instanceof Error ? e.message : String(e))
      return false
    }
  }

  function cancelPendingConfirmation() {
    if (!confirmationBusy.value) pendingConfirmation.value = null
  }

  async function confirmPendingAction() {
    const pending = pendingConfirmation.value
    if (!pending || confirmationBusy.value) return
    confirmationBusy.value = true
    let succeeded = false
    try {
      // 目标不一定是当前打开的那一场：左栏行内的 `×` 能终止列表里的任意一行。
      const project = selectedProject.value?.id === pending.projectId
        ? selectedProject.value
        : projects.value.find((item) => item.id === pending.projectId) ?? null
      if (!project) return
      switch (pending.kind) {
        case 'cancel-project':
          succeeded = await applyProjectState(project, 'cancelled')
          break
        case 'delete-project':
          if (terminalStates.includes(project.state)) {
            succeeded = await deleteProject(project)
          }
          break
        case 'cancel-order': {
          // 工单来自当前详情，因此这一支只在目标就是当前这一场时成立。
          if (selectedProject.value?.id !== pending.projectId) break
          const order = detail.value?.workOrders.find((item) => item.id === pending.orderId)
          if (order) succeeded = await cancelOrderNow(project, order)
          break
        }
      }
      if (succeeded) pendingConfirmation.value = null
    } finally {
      confirmationBusy.value = false
    }
  }

  async function openReplay(sessionId?: string) {
    if (!sessionId) return
    // 行动里的成员会话多半已经结束很久，不在已加载的列表里：先按编号补取，取到就直接打开它的会话。
    const live = fleet.sessions.find((session) => session.id === sessionId)
      ?? await fleet.resolveSession(sessionId).catch(() => null)
    if (live) {
      fleet.selectSession(sessionId)
      await router.push(sessionPath(sessionId))
      return
    }
    replay.value = { sessionId, events: [], error: '' }
    try {
      replay.value.events = await fetchActionSessionReplay(sessionId)
    } catch (e) {
      replay.value.error = `${e instanceof Error ? e.message : String(e)} ${t('actionCenter.replayArchiveHint')}`
    }
  }

  // ── 「它当时在干什么」──────────────────────────────
  // 只读：行动里看的是过程，真要接管它有自己的会话入口。
  const turnsPanel = ref<{
    workOrderId: string
    title: string
    attempt: number
    turns: ActionWorkerTurn[]
    loading: boolean
    error: string
  } | null>(null)

  async function openTurns(order: WorkOrder, title: string) {
    const project = selectedProject.value
    if (!project) return
    turnsPanel.value = {
      workOrderId: order.id, title, attempt: order.attempt,
      turns: [], loading: true, error: '',
    }
    try {
      const data = await fetchActionWorkOrderTurns(project.id, order.id)
      if (turnsPanel.value?.workOrderId !== order.id) return
      turnsPanel.value.turns = data.turns
      turnsPanel.value.attempt = data.attempt
    } catch (e) {
      if (turnsPanel.value?.workOrderId !== order.id) return
      turnsPanel.value.error = e instanceof Error ? e.message : String(e)
    } finally {
      if (turnsPanel.value?.workOrderId === order.id) turnsPanel.value.loading = false
    }
  }

  function closeTurns() {
    turnsPanel.value = null
  }

  // 时间线上一条还在等你的提问，在「等你决定」里对应的那张卡（卡号与服务端同一口径）。
  // 行动暂停时卡不在牌堆里，返回空：这时不给入口，继续之后卡会回来。
  function askCardOf(event: DecisionInboxEvent): string | null {
    const project = selectedProject.value
    if (!project) return null
    const id = `aq_${project.id}_${event.seq}`
    return decisions.pending.some((d) => d.id === id) ? id : null
  }

  // 联系不上领队、答复没送到（底部输入框或「等你决定」里那张卡）：在这条提问下挂出重开入口。
  function askUndelivered(event: DecisionInboxEvent): boolean {
    const project = selectedProject.value
    return leadUnreachableSeq.value === event.seq || (!!project && decisions.undelivered.includes(`aq_${project.id}_${event.seq}`))
  }

  // 领队已经不在时的重开入口：以同样的名称与目标再发起一次行动，新领队接着做。
  // 现有的「继续」只是把项目状态改回在跑，起不来一个新的领队会话，不能拿它冒充重开。
  function reopenLead() {
    const project = selectedProject.value
    if (!project) return
    const objective = project.objective
    startNewAction()
    composePrefill.value = objective
  }

  async function openPendingDecision(projectId: string) {
    if (isWorkflowRunId(projectId)) {
      selectWorkflow(projectId)
      void refreshWorkflows()
      return
    }
    if (projects.value.some((item) => item.id === projectId)) {
      await loadProject(projectId)
      return
    }
    requestedProjectId.value = projectId
    await refreshAll(true)
  }

  return { mutateProjectState, stopProjectFromList, rearrangeTargets, canRearrange, latestPlanEntryId, currentArrangementLabel, toggleRearrange, applyRearrange, startDraftProject, deleteSelectedProject, retry, cancelOrder, cancelPendingConfirmation, confirmPendingAction, openReplay, turnsPanel, openTurns, closeTurns, askCardOf, askUndelivered, reopenLead, openPendingDecision }
}
