import { computed, ref } from 'vue'
import { terminalStates } from './labels'
import { loadedMarkOf, type LoadedMark } from './progressSignal'
import { getActionInbox, getActionPlanRevisionNodes, getActionPlanRevisions, getActionProject, getActionResources, listActionProjects, type ActionPlanNode, type ActionProject } from '../../api/actionCenter'
import { WORKFLOW_TERMINAL, WORKFLOW_WAITING, isWorkflowRunId } from '../../api/workflows'
import { toastError } from '../../composables/useToast'
import { t } from '../../i18n'
import type { ActionCenterState } from './useActionCenterState'

/** 读行动列表与详情要用的页面状态与几个页面函数。 */
export interface LoaderDeps {
  agentWork: ActionCenterState['agentWork']
  arrangingIds: ActionCenterState['arrangingIds']
  dataAsOf: ActionCenterState['dataAsOf']
  detail: ActionCenterState['detail']
  detailLoading: ActionCenterState['detailLoading']
  detailsPanelOpen: ActionCenterState['detailsPanelOpen']
  inbox: ActionCenterState['inbox']
  listLoadFailed: ActionCenterState['listLoadFailed']
  loadProjectImages: ActionCenterState['loadProjectImages']
  loading: ActionCenterState['loading']
  newActionRequested: ActionCenterState['newActionRequested']
  planRevisionNodes: ActionCenterState['planRevisionNodes']
  planRevisions: ActionCenterState['planRevisions']
  projects: ActionCenterState['projects']
  refreshWorkflows: () => Promise<void>
  refreshing: ActionCenterState['refreshing']
  requestedProjectId: ActionCenterState['requestedProjectId']
  resetProjectScopedState: () => void
  resourceError: ActionCenterState['resourceError']
  resourceLoading: ActionCenterState['resourceLoading']
  resources: ActionCenterState['resources']
  selectWorkflow: (id: string) => void
  selectedId: ActionCenterState['selectedId']
  selectedTaskKey: ActionCenterState['selectedTaskKey']
  selectedWorkflowId: ActionCenterState['selectedWorkflowId']
  wideDetailsDefault: ActionCenterState['wideDetailsDefault']
  /** 列表被一个一次性的筛选收窄时（/actions?machine=）：别替用户默认选中一条可能已被筛掉的行动。 */
  skipDefaultPick?: () => boolean
  workflowRuns: ActionCenterState['workflowRuns']
}

export function useProjectLoader(deps: LoaderDeps) {
  const { agentWork, arrangingIds, dataAsOf, detail, detailLoading, detailsPanelOpen, inbox, listLoadFailed, loadProjectImages, loading, newActionRequested, planRevisionNodes, planRevisions, projects, refreshWorkflows, refreshing, requestedProjectId, resetProjectScopedState, resourceError, resourceLoading, resources, selectWorkflow, selectedId, selectedTaskKey, selectedWorkflowId, wideDetailsDefault, workflowRuns, skipDefaultPick } = deps

  let projectLoadRequest = 0
  // 最近一次读完详情的摘要：推送据它判断自己是不是已经过时（见 progressSignal.ts）。
  let lastLoaded: LoadedMark | null = null

  let projectListRequest = 0

  // 行动列表按页取：刷新只取最新一页，更早的在左栏历史分组滚到底时取（loadMoreProjects）。
  // 翻页开始后，已显示过的行动在后续刷新里继续保留（刷新只带最新一页）：游标停在更早的位置，被新动静挤出第一页的行不会再被翻到。
  // 显式删除走本地 filter（deleteProject），已不在 projects 里，不会被带回来。
  const projectsNext = ref('')
  const projectsPaging = ref<'idle' | 'loading' | 'error'>('idle')
  let projectsPagingStarted = false
  function applyProjectPage(page: { projects: ActionProject[]; arranging: string[]; nextCursor?: string }) {
    const fresh = new Set(page.projects.map((item) => item.id))
    const kept = projectsPagingStarted ? projects.value.filter((item) => !fresh.has(item.id)) : []
    projects.value = kept.length ? [...page.projects, ...kept] : page.projects
    arrangingIds.value = page.arranging
    if (!projectsPagingStarted) projectsNext.value = page.nextCursor ?? ''
  }
  async function loadMoreProjects() {
    if (projectsPaging.value === 'loading' || !projectsNext.value) return
    projectsPaging.value = 'loading'
    try {
      const page = await listActionProjects(projectsNext.value)
      const have = new Set(projects.value.map((item) => item.id))
      const fresh = page.projects.filter((item) => !have.has(item.id))
      if (fresh.length) projects.value = [...projects.value, ...fresh]
      projectsPagingStarted = true
      projectsNext.value = page.nextCursor ?? ''
      projectsPaging.value = 'idle'
    } catch {
      projectsPaging.value = 'error'
    }
  }

  // 页面已离开（切到别处 / 别的会话）：之后才回来的请求结果一律不再打扰用户。
  let viewGone = false

  // 一次拉取失败要不要记成「列表没读出来」：被新请求取代、或页面已经离开的，失败不代表眼前这份数据有问题。
  function shouldReportListFailure(request: number): boolean {
    return !viewGone && request === projectListRequest
  }

  // 列表没读出来时那句话按眼前看得到什么来说：上次读到的还在 / 别的行动照常显示 / 什么都没有。
  const listFailureText = computed(() => {
    if (projects.value.length > 0) return t('actionCenter.listStale')
    if (workflowRuns.value.length > 0 || agentWork.groups.length > 0) return t('actionCenter.listPartial')
    return t('actionCenter.listUnavailable')
  })

  // 列表区里的「重试」：用户自己点的，照样不弹提示——结果就在列表里，读出来了就是列表，没读出来那句话还在。
  function retryListLoad() {
    void refreshAll()
  }

  // 一次详情最多回读几版计划的节点清单。
  //
  // 每一版的节点要单独读一次，而修订链没有硬上界——真跑上几十版时逐版回读会把一次打开变成
  // 几十个往返。取最近 8 版：更早的那些仍然出现在流里、说明照旧渲染，只是不带步骤清单，
  // 并在那条消息上写明**为什么没有**（不静默丢内容）。
  const maxRenderedPlanRevisions = 8

  async function loadPlanRevisions(id: string, latest?: ActionPlanNode[]) {
    const { revisions } = await getActionPlanRevisions(id)
    const ordered = [...revisions].sort((a, b) => a.revision - b.revision)
    const nodes: Record<number, ActionPlanNode[]> = {}
    const wanted = ordered.slice(-maxRenderedPlanRevisions)
    const newest = ordered[ordered.length - 1]
    await Promise.all(wanted.map(async (plan) => {
      // 最新那一版详情接口里已经带回来了，不必再问一次。
      if (newest && plan.revision === newest.revision && latest?.length) {
        nodes[plan.revision] = latest
        return
      }
      try {
        nodes[plan.revision] = await getActionPlanRevisionNodes(id, plan.revision)
      } catch {
        // 某一版读不到就只显示它的说明：不猜内容，也不因此让整条流打不开。
        nodes[plan.revision] = []
      }
    }))
    return { revisions: ordered, nodes }
  }

  async function loadProject(id: string, options: { silent?: boolean } = {}) {
    selectedTaskKey.value = ''
    const request = ++projectLoadRequest
    const silent = options.silent === true
    // 换到别的行动就不该再挂着上一场的任何界面状态（见 resetProjectScopedState）。
    if (selectedId.value !== id) {
      resetProjectScopedState()
      detailsPanelOpen.value = wideDetailsDefault()
    }
    newActionRequested.value = false
    selectedId.value = id
    selectedWorkflowId.value = ''
    if (!silent) {
      detailLoading.value = true
      resourceLoading.value = true
      resourceError.value = ''
      resources.value = null
    }

    const [contentResult, resourceResult] = await Promise.allSettled([
      Promise.all([getActionProject(id), getActionInbox(id)]),
      getActionResources(id),
    ])
    if (request !== projectLoadRequest || selectedId.value !== id) return

    if (contentResult.status === 'fulfilled') {
      detail.value = contentResult.value[0]
      lastLoaded = loadedMarkOf(contentResult.value[0], Date.now())
      inbox.value = contentResult.value[1]
      // 🔴 左栏那一行也得跟上。
      //
      // 实时推送打到当前打开的这个行动时走的是 loadProject，而它此前只写 detail——
      // 左栏 Current 卡片读的是 projects 列表，于是计划已经出炉、步骤已经在跑，
      // 卡片仍停在旧标题 + 「正在安排」；F5 之后立刻正确（那时列表也重新拉了）。
      // 详情里已经是这个行动最新的一份，就地同步过去，不必再多一次请求。
      syncProjectRow(
        contentResult.value[0].project,
        (contentResult.value[0].planNodes?.length ?? 0) > 0,
      )
      // 用户贴的图：不 await——一张图慢不该把整条时间线卡在加载态。
      void loadProjectImages(id, contentResult.value[0].images ?? [])
      try {
        const plans = await loadPlanRevisions(id, contentResult.value[0].planNodes)
        if (request !== projectLoadRequest || selectedId.value !== id) return
        planRevisions.value = plans.revisions
        planRevisionNodes.value = plans.nodes
      } catch {
        // 过期的那份请求什么都不许写：换行动之后旧请求才失败的话，
        // 清空的会是**当前**行动的计划，用户看到的是一条刚打开就少了半截的流。
        if (request !== projectLoadRequest || selectedId.value !== id) return
        // 没有计划的行动（委托任务、历史行动）这里就是空——不是错。
        planRevisions.value = []
        planRevisionNodes.value = {}
      }
    } else if (!silent) {
      if (!viewGone) toastError(contentResult.reason instanceof Error ? contentResult.reason.message : String(contentResult.reason))
      detail.value = null
      inbox.value = []
      planRevisions.value = []
      planRevisionNodes.value = {}
    }
    if (resourceResult.status === 'fulfilled') {
      resources.value = resourceResult.value
      resourceError.value = ''
    } else {
      resourceError.value = resourceResult.reason instanceof Error
        ? resourceResult.reason.message
        : String(resourceResult.reason)
      if (!silent) {
        resources.value = null
      }
    }

    detailLoading.value = false
    resourceLoading.value = false
    dataAsOf.value = new Date().toISOString()
  }

  // syncProjectRow 把左栏列表里那一行换成刚读到的这一份。
  //
  // 只换同 id 的那一行：列表本身的顺序、别的行动、分组全都不动。
  function syncProjectRow(project: ActionProject, hasPlan: boolean) {
    const index = projects.value.findIndex((item) => item.id === project.id)
    if (index >= 0) {
      const next = projects.value.slice()
      next[index] = project
      projects.value = next
    }
    // 🔴 「正在安排」不在项目状态里，它是另一份名单（arrangingIds），而那份名单只有
    // refreshProjects 会写。推送打到**当前打开**的这个行动时走的是 loadProject，
    // 它刻意不去拉列表（不打断正在看的详情）——于是标题跟上了、徽标还写着「正在安排」，
    // 正是 C2 那一幕的另一半。第一版计划已经落下来（或者行动已经结束），
    // 「还在安排」这个前提就不成立了，就地划掉它。
    if (!hasPlan && !['completed', 'failed', 'cancelled'].includes(project.state)) return
    if (!arrangingIds.value.includes(project.id)) return
    arrangingIds.value = arrangingIds.value.filter((id) => id !== project.id)
  }

  // refreshProjects 只把列表拉一遍：推送来自另一个行动时用它，不打断正在看的详情。
  async function refreshProjects(silent = false) {
    const request = ++projectListRequest
    try {
      const next = await listActionProjects()
      if (request !== projectListRequest) return
      applyProjectPage(next)
      listLoadFailed.value = false
      dataAsOf.value = new Date().toISOString()
    } catch {
      // 推送触发的补拉：失败了就等下一次，列表上照旧是上一次读到的那份。
      if (!silent && shouldReportListFailure(request)) listLoadFailed.value = true
    }
  }

  async function refreshAll(silent = false) {
    const request = ++projectListRequest
    if (silent) refreshing.value = true
    else loading.value = true
    let listed = false
    try {
      const [nextList] = await Promise.all([
        listActionProjects(),
        refreshWorkflows(),
        agentWork.refreshRecords(),
      ])
      if (request !== projectListRequest) return
      const nextProjects = nextList.projects
      applyProjectPage(nextList)
      listLoadFailed.value = false
      listed = true
      // 首次进入优先续上仍在办的行动；只有没有活跃行动时才落到新建。
      // 用户显式点过「新建行动」以后要保留这个选择，兜底刷新不能把半句话拽走。
      const requested = requestedProjectId.value
      if (requested && isWorkflowRunId(requested)) {
        requestedProjectId.value = ''
        selectWorkflow(requested)
        dataAsOf.value = new Date().toISOString()
        return
      }
      if (selectedWorkflowId.value || selectedTaskKey.value) {
        dataAsOf.value = new Date().toISOString()
        return
      }
      const next = requested && nextProjects.some((item) => item.id === requested)
        ? requested
        : nextProjects.some((item) => item.id === selectedId.value)
          ? selectedId.value
          : newActionRequested.value || skipDefaultPick?.()
            ? ''
            : nextProjects.find((item) => item.state === 'waiting_decision')?.id
              ?? nextProjects.find((item) => !terminalStates.includes(item.state))?.id
              ?? ''
      if (requested && next === requested) requestedProjectId.value = ''
      if (next) await loadProject(next, { silent })
      else {
        detail.value = null
        // 旧行动里没有要续上的：还在办的新行动（先看在等你的）就是落点。
        const wf = newActionRequested.value || skipDefaultPick?.()
          ? undefined
          : workflowRuns.value.find((run) => WORKFLOW_WAITING.includes(run.status))
            ?? workflowRuns.value.find((run) => !WORKFLOW_TERMINAL.includes(run.status))
        if (wf) selectWorkflow(wf.id)
      }
      dataAsOf.value = new Date().toISOString()
    } catch (e) {
      if (!shouldReportListFailure(request)) return
      // 🔴 列表这一读是页面自己发起的（进页、推送、兜底轮询、刷新键），用户没有做任何操作，
      // 失败不弹红色「操作失败」，在列表里给一个可以重试的说法（生产：列表接口间歇失败时，
      // 每撞上一次就弹一次）。静默的那几路也记下来——列表里那句话本来就不打扰人。
      if (!listed) listLoadFailed.value = true
      // 列表已经读到、之后落到某个行动上时出的错，照旧按原来的口径提示。
      else if (!silent) toastError(e instanceof Error ? e.message : String(e))
    } finally {
      if (request === projectListRequest) {
        loading.value = false
        refreshing.value = false
      }
    }
  }

  /** 这一场行动最近一次读详情读到的摘要；没读过是 null。 */
  function lastLoadedMark(): LoadedMark | null {
    return lastLoaded
  }

  /** 页面离开：之后才回来的请求结果一律不再打扰用户。 */
  function markViewGone() {
    viewGone = true
  }

  return { lastLoadedMark, listFailureText, retryListLoad, loadProject, refreshProjects, refreshAll, markViewGone, projectsNext, projectsPaging, loadMoreProjects }
}
