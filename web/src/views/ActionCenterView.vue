<script setup lang="ts">
// 行动中心 · 一场可以插话的对话。
//
// 🔴 这一版换的是**表达**。上一版修的是承载——让无人值守的活跑得完、看得见；而用户 2026-08-17
// 打开行动中心，看到的仍是一屏没有换行的机读任务书和七张拼不出一句话的卡片，他的原话是
// 「行动内容里乱七八糟」。
//
// 于是：七张常驻卡片塌缩成**一条按时间排的流**，底部永远有一个输入框（能不能说话由这场行动
// 此刻的状态决定），仪表盘降级成右栏按需展开的细节。**没有一条信息被删掉**，只是换了位置。
//
// 这不违反架构硬门 G3。G3 说的是会话层：单个智能体的交互必须是原生 TUI 进 PTY、裸字节镜像到
// 网页，不能用 stream-json 重画一个聊天界面。本页动的是**编排层**——一场行动横跨好几台机器上
// 的好几个 TUI，没有任何一个终端能讲清它。右栏仍然是真 TUI 镜像，流上每一步都能点进那条会话
// 的原生终端。**不给执行体做第二套聊天入口**：要跟某个智能体说话，就去它的终端里说。
// 🟡 外壳换成**左栏列表 + 右栏主区**：
// 新建不再是弹窗，而是右栏的未选中态；左栏只分「当前 / 历史」两组，等你回复靠一个点区分并置顶；
// 终止入口位于操作行，时间线和详细信息分别由现有组件呈现。
import { getTaskRecord } from '../api/tasks'
import TerminalCard from '../components/agentloop/TerminalCard.vue'
import GroupCard from '../components/groups/GroupCard.vue'
import GroupQuickComposer from '../components/groups/GroupQuickComposer.vue'
import '../components/groups/statusRing.css'
import GroupPane from '../components/groups/GroupPane.vue'
import GroupCreateDialog from '../components/groups/GroupCreateDialog.vue'
import PreviewThemeChip from '../components/groups/PreviewThemeChip.vue'
import { groupList, openQuickGroup, quickGroup, ringOfDot } from '../components/groups/groupsPreview'
import { groupsMessages } from '../components/groups/groupsCopy'
import { actionProgressMock, type GroupSummary } from '../components/groups/groupsMock'
import { registerMessages } from '../i18n'
import TerminalPane from '../components/agentloop/TerminalPane.vue'
import { terminalOpen } from '../stores/terminalDock'
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import KSelect, { type KOption } from '../components/ui/KSelect.vue'
import RefreshIcon from '../components/icons/RefreshIcon.vue'
import { SURFACE, surfaceComponent, topbarEntryVisible } from '@lumenlanai/kite-web/surface'
import PagerFooter from '../components/PagerFooter.vue'
import WaitingEntry from '../components/agentloop/WaitingEntry.vue'
import MarkdownRenderer from '../components/MarkdownRenderer.vue'
import { useFleetStore } from '../stores/fleet'
import { type ActionProject } from '../api/actionCenter'
import { flowNodeClickable } from './actionTimeline'
import NewWorkComposer from '../components/NewWorkComposer.vue'
import { useLandOnNewSession } from '../composables/useLandOnNewSession'
import { updateMachineLocation } from '../composables/useGoUpdateMachine'
import WorkflowRunPanel from '../components/workflow/WorkflowRunPanel.vue'
import TaskConversationList from '../components/agentloop/TaskConversationList.vue'
import CompanionTaskPanel from '../components/agentloop/CompanionTaskPanel.vue'
import HistoryRecordView from '../components/history/HistoryRecordView.vue'
import HistorySearch from '../components/history/HistorySearch.vue'
import HistoryRecordOnly from '../components/history/HistoryRecordOnly.vue'
import { locateArchive, type HistorySearchItem } from '../api/history'
import ActionCodenamePage from '../components/agentloop/ActionCodenamePage.vue'
import LightActionPage from '../components/agentloop/LightActionPage.vue'
import ZeroSessionPanel from '../components/agentloop/ZeroSessionPanel.vue'
import { launchedByText } from '../util/launchSource'
import { groupAlive, groupHasNoSession, groupLaunchClient, groupSource, actionSection, compareAgentWork, type WorkGroup } from '../stores/agentWork'
import { toast } from '../composables/useToast'
import {
  WORKFLOW_TERMINAL,
  WORKFLOW_WAITING,
  type WorkflowRun,
  type WorkflowRunSummary,
} from '../api/workflows'
import { useWorkflowPushStore } from '../stores/workflowPush'
import { useSessionDraftsStore } from '../stores/sessionDrafts'
import { hasOtherDraft } from '../util/draftBadge'
import { setViewingSession } from '../util/viewingSession'
import { useActionAlertsStore } from '../stores/actionAlerts'
import { useDecisionsStore } from '../stores/decisions'
import { useActionAttentionStore } from '../stores/actionAttention'
import { locale, t } from '../i18n'
import { chatMessages } from '../i18n/chat'
import { answerText } from '../util/actionAsk'
import { accountUsageText, canCancel, canRetry, canStopProject, hasTerminal, joinForLocale, nodeLabel, orderStateLabel, projectDot, projectDotLabel, projectDotStill, projectStateLabel, targetOtherRunning, targetQuotaAsOf, targetSlotLabel, targetStatusLabel, taskDot, taskDotLabel, taskKindLabel, taskShowsCrew, taskStateText, terminalStates, workflowDot, workflowStateText, workspaceOriginLabel } from './actionCenter/labels'
import { runningCallProgress, runningCallSteps } from './actionCenter/leadCallText'
import { payloadSizeLabel, reportSummaryCap } from './actionCenter/machinePayload'
import { flowNodeLabel, stepMark } from './actionCenter/stepText'
import { dateTime, fullTime, listTime } from './actionCenter/timeText'
import { chatRow, compareNewestFirst, mergeByTime, projectRow, taskRow, termRow, workflowRow, type ListRow } from './actionCenter/listOrder'
import { askGaveUpBody } from './actionCenter/waitText'
import { useActionTimeline } from './actionCenter/useActionTimeline'
import { shouldReloadOnProgress } from './actionCenter/progressSignal'
import { useActionSay } from './actionCenter/useActionSay'
import { useFlowScroll } from './actionCenter/useFlowScroll'
import { useRunningCalls } from './actionCenter/useRunningCalls'
import { useActionCenterState } from './actionCenter/useActionCenterState'
import { useProjectLoader } from './actionCenter/useProjectLoader'
import { useWorkflowRuns } from './actionCenter/useWorkflowRuns'
import { useActionTexts } from './actionCenter/useActionTexts'
import { useProjectActions } from './actionCenter/useProjectActions'

const router = useRouter()
const route = useRoute()
const fleet = useFleetStore()
const sessionDrafts = useSessionDraftsStore()
const alerts = useActionAlertsStore()
const decisions = useDecisionsStore()
const attention = useActionAttentionStore()
const workflowPush = useWorkflowPushStore()

const { wideDetailsDefault, workflowRuns, selectedWorkflowId, agentWork, selectedTaskKey, selectedTaskSession, conversationListOpen, projects, selectedId, detail, resources, inbox, planRevisions, planRevisionNodes, loading, refreshing, listLoadFailed, detailLoading, resourceLoading, resourceError, leadUnreachableSeq, requestedProjectId, newActionRequested, dataAsOf, replay, projectMutating, expandedText, expandedAttachment, openDrawers, detailsPanelOpen, pendingConfirmation, confirmationBusy, projectImages, projectImageURLs, releaseProjectImageURLs, loadProjectImages, composePrefill, arrangingIds, rearrangeOpen, rearrangeTarget, rearrangeWorkspace, rearrangeBusy, selectedProject, leadInvocations, syncDetailsWidth } = useActionCenterState()
const workflowPager = useWorkflowRuns(workflowRuns)

const { fromOtherProduct, delegateSourceName, dataAsOfLabel, machineName, projectStateText, nodeBlockedOnHuman, liveNodeStateText, nodeStateText, leadPurposeLabel, otherRunningTotal, waitNote, waitBlockerSummary, quotaPauseNotice } = useActionTexts({ arrangingIds, dataAsOf, fleet, resources, selectedProject })
// 这个行动名下**此刻还在跑**的会话数（领队 + 各执行体）。取消会连它们一起结束，
// 所以在确认框里必须先如实报数——否则用户是在不知道会掐掉什么的情况下点确认。
const liveProjectSessions = computed(() => {
  // 行内 `×` 可以终止**不是当前选中**的那一行，所以报数要跟着确认框的目标走，不跟着选中项走。
  const projectId = pendingConfirmation.value?.projectId ?? selectedProject.value?.id
  if (!projectId) return 0
  return fleet.sessions.filter((s) => s.running && s.actionProjectId === projectId).length
})

const confirmationCopy = computed(() => {
  switch (pendingConfirmation.value?.kind) {
    case 'cancel-project':
      return {
        title: t('actionCenter.confirmCancelProjectTitle'),
        // 有会话在跑时把代价说全：会掐掉几个、以及做到一半的东西找不回来。
        // 没有在跑的会话就不吓唬人，用原来的简短说法。
        message: liveProjectSessions.value > 0
          ? t('actionCenter.confirmCancelProjectLive', { count: liveProjectSessions.value })
          : t('actionCenter.confirmCancelProject'),
        confirmLabel: t('actionCenter.cancelProject'),
      }
    case 'delete-project':
      return {
        title: t('actionCenter.confirmDeleteProjectTitle'),
        message: t('actionCenter.confirmDeleteProject'),
        confirmLabel: t('actionCenter.deleteProject'),
      }
    case 'cancel-order':
      return {
        title: t('actionCenter.confirmCancelOrderTitle'),
        message: t('actionCenter.confirmCancelOrder'),
        confirmLabel: t('actionCenter.confirmCancellation'),
      }
    default:
      return { title: '', message: '', confirmLabel: '' }
  }
})

// ── 长文本：两层，与标题位同款结构（[判据 C1]）───────────────────────────────
//
// 🔴 硬防线在渲染层。行动详情此前把 objective 全量铺在正文位，而调用方按契约往里写整份结构化
// 任务书是**对的**——于是一屏都是机读载荷，标题还取的是同一段话的前 48 字。软约束（新增的
// brief 字段）负责让来源本身就好读，但软约束是请求不是保证：真正保证界面可读的只有这一层。

// ── 布局与滚动归属：整页不滚，只在流内滚，且不抢用户正在上翻的位置 ────────────
//
// 🔴 这一页要把余下的视口正好填满：流在自己的容器里滚，输入框永远贴着底边。
// 顶栏与状态横幅的高度会随内容变化，所以 CSS 里写不出那个差值——
// 实测一次比猜一个数字可靠。首帧先用 CSS 兜底值，挂载后由这里校正。
const pageEl = ref<HTMLElement | null>(null)
const flowEl = ref<HTMLElement | null>(null)

const { stoppingCallId, stopCallError, nowTick, projectRunningCalls, leadEvaluating, refreshRunningCalls, stopRunningCall, runningCallLabel, runningCallMeta, elapsedText, startCallClock, stopCallClock } = useRunningCalls({ leadInvocations, machineName, selectedId })

const { lastLoadedMark, markViewGone, listFailureText, retryListLoad, loadProject, refreshProjects, refreshAll, projectsNext, projectsPaging, loadMoreProjects } = useProjectLoader({ agentWork, arrangingIds, dataAsOf, detail, detailLoading, detailsPanelOpen, inbox, listLoadFailed, loadProjectImages, loading, newActionRequested, planRevisionNodes, planRevisions, projects, refreshWorkflows, refreshing, requestedProjectId, resetProjectScopedState, resourceError, resourceLoading, resources, selectWorkflow, selectedId, selectedTaskKey, selectedWorkflowId, wideDetailsDefault, workflowRuns, skipDefaultPick: () => !!machineFilter.value })

const { sayMode, sayOpen, sayText, saying, sendMenuOpen, stopIsPrimary, sendHasChoices, sayPlaceholder, noLead, sayHint, pendingSayEntries, editingSeq, editingText, pendingBusySeq, startEditPending, cancelEditPending, savePendingEdit, withdrawPending, say, onSayKeydown } = useActionSay({ attention, inbox, leadUnreachableSeq, loadProject, projectRunningCalls, refreshRunningCalls, selectedProject })

const { mutateProjectState, stopProjectFromList, rearrangeTargets, canRearrange, latestPlanEntryId, currentArrangementLabel, toggleRearrange, applyRearrange, startDraftProject, deleteSelectedProject, retry, cancelOrder, cancelPendingConfirmation, confirmPendingAction, openReplay, turnsPanel, openTurns, closeTurns, askCardOf, askUndelivered, reopenLead, openPendingDecision } = useProjectActions({ attention, composePrefill, confirmationBusy, decisions, detail, fleet, inbox, leadUnreachableSeq, loadProject, machineName, noLead, pendingConfirmation, planRevisionNodes, planRevisions, projectMutating, projects, rearrangeBusy, rearrangeOpen, rearrangeTarget, rearrangeWorkspace, refreshAll, refreshProjects, refreshWorkflows, replay, requestedProjectId, resourceError, resources, router, say, sayText, selectWorkflow, selectedId, selectedProject, startNewAction })
// 「换个方式办」的目标下拉：第一项「保持现状」是空值。
const rearrangeSelectOptions = computed<KOption[]>(() => [
  { value: '', label: t('actionCenter.rearrange.keep') },
  ...rearrangeTargets.value.map((o) => ({ value: o.value, label: o.label })),
])
const { planBatches, unplannedRows, planProgress, leadInvocationRows, expandedSteps, toggleStep, focusPlanStep, clipOverflow, measureClips, stepNumberOf, timeline } = useActionTimeline({ detail, inbox, leadInvocations, planRevisions, planRevisionNodes, selectedProject, nowTick, projectRunningCalls, fromOtherProduct, delegateSourceName, machineName, nodeBlockedOnHuman, liveNodeStateText, nodeStateText, waitNote, waitBlockerSummary, quotaPauseNotice, flowEl, askCardOf })

const { axisNudge, syncAxisPixel, onFlowScroll, scrollFlowToBottom, unseenCount, freshFlowIds, flashFlowId, waitingOutside, waitingHeadEntryId, updateFlowHints, jumpToFlowEntry, jumpToWaiting, jumpToLatest, resetFlowState, disposeFlow } = useFlowScroll({ flowEl, measureClips, pageEl, resetProjectScopedState, selectedId, timeline })
// ── 长流四条规则────────────────────────────────────────
//
// ① 打开停在最新（上面那两个函数 + selectedId 的 watch）；
// ② 上翻时新消息不抢视线 —— 不吸底，底部贴一条「N 条新消息」，点了才过去；
// ③ 需要你的地方滚出视口时贴边提示 —— 节点会随内容滚走，这两条提示不会；
// ④ 滚动只发生在流内 —— 页面高度由 useFitViewportHeight 钉死，抬头与输入框始终在视口内。

let refreshTimer: number | undefined

// ── 列表筛选（只存在这台浏览器里，读写都包 try/catch）──
//   列表固定是全部行动（含终端会话，小字标「终端」）；凭据起的行动可按来源筛。
const FILTER_KEY = 'kite.actions.listFilter'
function readJSON<T>(key: string, fallback: T): T {
  try {
    const raw = localStorage.getItem(key)
    return raw ? (JSON.parse(raw) as T) : fallback
  } catch {
    return fallback
  }
}
function writeJSON(key: string, value: unknown) {
  try {
    localStorage.setItem(key, JSON.stringify(value))
  } catch {
    /* 隐私模式 / 存储被禁：只是记不住筛选，不影响使用 */
  }
}
const savedFilter = readJSON<{ source?: string }>(FILTER_KEY, {})
const sourceFilter = ref(typeof savedFilter.source === 'string' ? savedFilter.source : '')
function persistFilter() {
  writeJSON(FILTER_KEY, { source: sourceFilter.value })
}
function setSourceFilter(key: string) {
  sourceFilter.value = key
  persistFilter()
}
// 历史默认只显示最近 30 天，更早的点「显示更早的行动」。
const HISTORY_DAYS_MS = 30 * 24 * 3600 * 1000
const showOlder = ref(false)
function withinHistoryWindow(iso: string | undefined): boolean {
  const at = iso ? Date.parse(iso) : NaN
  return !Number.isFinite(at) || Date.now() - at <= HISTORY_DAYS_MS
}
// 左栏底部的流量、刷新与分隔线和顶栏流量入口共用插件的显示规则。
const asideFootVisible = topbarEntryVisible('traffic')
// 左下角的流量条由版本给，没有就不出现（外层的底栏照旧按 asideFootVisible）。
const TrafficMeter = surfaceComponent(SURFACE.trafficMeter)
// /actions?machine=<id>（设备页「进入会话」）：只看这台电脑上的行动；列表上方有一条小条说明，点「×」清掉。
// 这是一次性的进入意图，不记在本机。
const machineFilter = ref(typeof route.query.machine === 'string' ? route.query.machine : '')
watch(() => route.query.machine, (m) => { machineFilter.value = typeof m === 'string' ? m : '' })
// 选一行、换会话时地址栏会重写 task / session，电脑筛选要原样带着，不然点一行小条就没了。
function withMachine(query: Record<string, string>): Record<string, string> {
  return typeof route.query.machine === 'string' && route.query.machine ? { ...query, machine: route.query.machine } : query
}
function clearMachineFilter() {
  machineFilter.value = ''
  const { machine: _m, ...rest } = route.query
  void router.replace({ path: '/actions', query: rest })
}
// 状态文字放不下要折行时，别让「·」孤零零落在下一行开头：把它和前一项粘在一起（只影响显示，读屏仍是同一句）。
function glueDots(text: string): string {
  return text.split(' · ').join('\u00a0· ')
}
function taskPasses(g: WorkGroup): boolean {
  if (g.kind === 'terminal') return !machineFilter.value && !activeSource.value
  // 正打开着的那一条（深链、「打开会话」落点）不能被筛选藏起来，否则选中了却在列表里看不见。
  if (g.key === selectedTaskKey.value) return true
  if (machineFilter.value && !g.sessions.some((s) => s.machineId === machineFilter.value)) return false
  if (activeSource.value && groupSource(g)?.key !== activeSource.value) return false
  return true
}
// 来源筛选的候选：当前所有凭据起的行动里出现过的来源。
const sourceOptions = computed(() => {
  const seen = new Map<string, string>()
  for (const g of agentWork.groups) {
    const src = groupSource(g)
    if (src && src.key && !seen.has(src.key)) seen.set(src.key, src.name || src.key)
  }
  return [...seen].map(([key, name]) => ({ key, name }))
})
// 下拉清单：第一项是「空值」（全部来源 / 保持现状），其余照原先的 <option>。
const sourceSelectOptions = computed<KOption[]>(() => [
  { value: '', label: t('actionNav.filter.sourceAll') },
  ...sourceOptions.value.map((o) => ({ value: o.key, label: o.name })),
])
// 来源筛选只在下拉框看得见时才生效：存下的来源已不在候选里（那条行动被删了、过了历史窗口），
// 就当作没选——否则列表会一直空着、界面上又清不掉。
const sourceVisible = computed(() => sourceOptions.value.length > 0)
const activeSource = computed(() => (sourceVisible.value && sourceOptions.value.some((o) => o.key === sourceFilter.value) ? sourceFilter.value : ''))
// 轻量行动行的小字：电脑 · 智能体。
function taskSubtitle(g: WorkGroup): string {
  const m = g.main ?? g.sessions[0]
  if (!m) return ''
  return [fleet.machineLabel(m.machineId), m.agent].filter(Boolean).join(' · ')
}
function taskSourceName(g: WorkGroup): string {
  return groupSource(g)?.name ?? ''
}

const listModel = computed(() => {
  const current: ActionProject[] = []
  const history: ActionProject[] = []
  for (const project of projects.value) {
    if (terminalStates.includes(project.state)) history.push(project)
    else current.push(project)
  }
  const wfCurrent: WorkflowRunSummary[] = []
  const wfHistory: WorkflowRunSummary[] = []
  for (const run of workflowRuns.value) {
    if (WORKFLOW_TERMINAL.includes(run.status)) wfHistory.push(run)
    else wfCurrent.push(run)
  }
  const wfWaitingFirst = [
    ...wfCurrent.filter((run) => WORKFLOW_WAITING.includes(run.status)),
    ...wfCurrent.filter((run) => !WORKFLOW_WAITING.includes(run.status)),
  ]
  // 稳定排序：等你回复的提到最前，其余保持服务端给的次序。
  const waitingFirst = [
    ...current.filter((project) => project.state === 'waiting_decision'),
    ...current.filter((project) => project.state !== 'waiting_decision'),
  ]
  // 带代号的行动（牵线 J4）按自己的状态分：进行中 / 没人主持 / 先存下未启动 / 历史；
  // 没有代号的轻量行动沿用「进行中 / 历史」两档。
  const taskCurrent: WorkGroup[] = []
  const taskUnhosted: WorkGroup[] = []
  const taskDraft: WorkGroup[] = []
  const taskHistory: WorkGroup[] = []
  for (const g of agentWork.groups) {
    if (!taskPasses(g)) continue
    let section = actionSection(g)
    ;(section === 'running' ? taskCurrent : section === 'unhosted' ? taskUnhosted : section === 'draft' ? taskDraft : taskHistory).push(g)
  }
  // 项目与工作流行动：按来源或按电脑筛时不出现。
  const sideVisible = !activeSource.value && !machineFilter.value
  // 历史只留最近 30 天；正打开着的那一条不能被它藏起来。
  let olderHidden = 0
  const keep = <T,>(rows: T[], at: (row: T) => string | undefined, selected: (row: T) => boolean): T[] => {
    if (showOlder.value) return rows
    return rows.filter((row) => {
      if (selected(row) || withinHistoryWindow(at(row))) return true
      olderHidden++
      return false
    })
  }
  const historyTasks = keep(taskHistory, (g) => g.historyAt ?? g.latest, (g) => g.key === selectedTaskKey.value)
  const historyItems = sideVisible ? keep(history, (p) => p.updatedAt, (p) => p.id === selectedId.value) : []
  const historyWorkflows = sideVisible ? keep(wfHistory, (r) => r.updatedAt, (r) => r.id === selectedWorkflowId.value) : []
  // 一个分组里行动、工作流行动、行动项目是同一列：进行中等分组保持「行动 → 工作流 → 项目」的次序；
  // 历史按卡片上显示的时间从新到旧混排（三类各排一段会出现 09:30、08:54、09:31 这样的乱序），时间相同按编号。
  const rowsOf = (tasks: WorkGroup[], workflows: WorkflowRunSummary[], items: ActionProject[], newestFirst: boolean, chats: GroupSummary[] = []): ListRow[] => {
    const rows = [...tasks.filter((g) => g.kind !== 'terminal').map(taskRow), ...workflows.map(workflowRow), ...items.map(projectRow)]
    // 终端与群聊都按时间插进同一列（群聊和终端同一种进列表的方式）。
    const terminals = [...tasks.filter((g) => g.kind === 'terminal').map(termRow), ...chats.map(chatRow)]
    return newestFirst ? [...rows, ...terminals].sort(compareNewestFirst) : mergeByTime(rows, terminals)
  }
  // 群聊：和终端一样，按来源或按电脑筛时不出现；话题已结束的进历史。
  const chatsCurrent = sideVisible ? groupList.filter((c) => c.topic && c.topic.state !== 'ended') : []
  const chatsHistory = sideVisible ? groupList.filter((c) => !c.topic || c.topic.state === 'ended') : []
  const groups = [
    { key: 'current', label: t('actionCenter.groupCurrent'), items: sideVisible ? waitingFirst : [], workflows: sideVisible ? wfWaitingFirst : [], tasks: taskCurrent, chats: chatsCurrent, newestFirst: false },
    { key: 'unhosted', label: t('actionCodename.group.unhosted'), items: [] as ActionProject[], workflows: [] as WorkflowRunSummary[], tasks: taskUnhosted, chats: [] as GroupSummary[], newestFirst: false },
    { key: 'draft', label: t('actionCodename.group.draft'), items: [] as ActionProject[], workflows: [] as WorkflowRunSummary[], tasks: taskDraft, chats: [] as GroupSummary[], newestFirst: false },
    { key: 'history', label: t('actionCenter.groupHistory'), items: historyItems, workflows: historyWorkflows, tasks: historyTasks, chats: chatsHistory, newestFirst: true },
  ]
    .filter((group) => group.items.length > 0 || group.workflows.length > 0 || group.tasks.length > 0 || group.chats.length > 0)
    .map(({ newestFirst, ...group }) => ({ ...group, rows: rowsOf(group.tasks, group.workflows, group.items, newestFirst, group.chats) }))
  return { groups, olderHidden }
})
const projectGroups = computed(() => listModel.value.groups)
const olderHidden = computed(() => listModel.value.olderHidden)

// ── 历史分组按需加载 ──
// 左栏只取最新一批；更早的行动（已结束的行动记录、早期的行动项目）在历史分组滚到底时再取，两路合成一个页脚。
const historyMore = computed(() => agentWork.hasMoreEnded || fleet.hasMoreEnded || !!projectsNext.value || !!workflowPager.next.value)
const historyLoading = computed(() => agentWork.endedPaging === 'loading' || fleet.endedPaging === 'loading' || projectsPaging.value === 'loading' || workflowPager.paging.value === 'loading')
const historyFailed = computed(() => !historyLoading.value && (agentWork.endedPaging === 'error' || fleet.endedPaging === 'error' || projectsPaging.value === 'error' || workflowPager.paging.value === 'error'))
const historyCount = computed(() => {
  const g = projectGroups.value.find((x) => x.key === 'history')
  return g ? g.items.length + g.workflows.length + g.tasks.length : 0
})
const historyEverPaged = ref(false)
async function loadMoreHistory() {
  if (historyLoading.value || !historyMore.value) return
  historyEverPaged.value = true
  await Promise.all([agentWork.loadMoreEnded(), fleet.loadMoreEnded(), loadMoreProjects(), workflowPager.loadMore()])
}
const historySentinel = ref<HTMLElement | null>(null)
let historyIO: IntersectionObserver | null = null
function observeHistory() {
  historyIO?.disconnect()
  if (typeof IntersectionObserver === 'undefined' || !historySentinel.value) return
  historyIO = new IntersectionObserver((entries) => {
    // 失败后哨兵再被看到也不自动重试（免得断网时一滚动就连环请求），点页脚「重试」才再取。
    if (entries.some((e) => e.isIntersecting) && !historyFailed.value) void loadMoreHistory()
  }, { rootMargin: '120px' })
  historyIO.observe(historySentinel.value)
}
// 一页取完、哨兵仍在可视范围（列表很短）时 IntersectionObserver 不会再触发：重新观察一次让它重新报告。
watch([historySentinel, historyCount, historyLoading], () => { if (!historyLoading.value) void nextTick(observeHistory) })
onBeforeUnmount(() => historyIO?.disconnect())


// 一个点讲三件事，别的都不讲。paused / draft 归在「在跑」这一档的颜色里（它们没结束），
// 但不呼吸——什么都没在发生的时候让点一直动，是在说一句假话。
// 🔴 三种终态在这一列里要分得出来。
//
// owner 的界面实拍：左栏「历史」十几条挨着排，「失败」「已完成」「已取消」用的是同一个灰、
// 同一个空心圆——哪些办成了、哪些没办成、哪些是自己叫停的，一眼分不出来，只能逐条读字。
// 而这一列恰恰是回头找东西时最常扫的地方，终态是扫列表时唯一会看的东西。
//
// owner 的原话是「都需要克制」，那比「分得出来」更要紧：不做彩色标签、不加动画、
// 不用高饱和色块——十几条乘以任何一种高饱和色都会把导航列变成噪音。
// 用的是明度与一次克制的色相偏移，见样式里 .ac-item-state[data-state] 那一段。

// 「+ 新建行动」= 取消选中。右栏的未选中态就是新建界面，不再有弹窗（[判据 C1]）。
function startNewAction() {
  quickGroup.open = false
  leaveRecordPage()
  listNotice.value = ''
  selectedTaskKey.value = ''
  newActionRequested.value = true
  selectedId.value = ''
  detail.value = null
  resources.value = null
  inbox.value = []
  planRevisions.value = []
  planRevisionNodes.value = {}
  resourceError.value = ''
  resetProjectScopedState()
  selectedWorkflowId.value = ''
}

/**
 * 把只属于「当前这一场行动」的界面状态一次清干净。
 *
 * 🔴 逐个入口各清各的必然漏，而漏掉的那些会**串场**：改写一条排队中的话改到一半切去另一场，
 * 编辑态原样留着——那个输入框此刻挂在 B 行动的某条消息上，里面却是 A 行动的话，按下保存就
 * 把它存进了 B。这不是「界面没刷新」，是把用户的话写到了别处。
 *
 * 所以清理只有这一处，三个入口（新建 / 换选 / 载入另一场）共用它；此后新增任何一个
 * per-project 的状态，只要加进这里，三个入口就都盖住了。
 */
function resetProjectScopedState() {
  // 上一场行动的图要立刻放掉：切几场就攒满内存的正是这些 object URL。
  releaseProjectImageURLs()
  projectImages.value = []
  // 说话与改写：编辑态、正在提交的那一条、发送菜单、输入框里的草稿。
  cancelEditPending()
  pendingBusySeq.value = null
  sendMenuOpen.value = false
  sayText.value = ''
  // 上一场那条「答复没送到」的说明。
  leadUnreachableSeq.value = null
  // 长流：吸底、未读计数、见过哪几条、入场与闪烁、贴边提示。
  resetFlowState()
}

// 右栏此刻画哪一态。首帧还在拉列表时两边都不画，免得新建界面闪一下又被替换掉。
// /actions?locate=<归档编号>（旧归档地址的落点）：先问服务端这条归档属于哪个会话，有会话落到会话，没有会话的落到只读记录页；
// 已经删除或不是你的：回到行动页，左栏顶上说一句。
const listNotice = ref('')
watch(
  () => route.query.locate,
  async (v) => {
    const id = typeof v === 'string' ? v : ''
    if (!id) return
    const { locate: _locate, ...rest } = route.query
    try {
      const at = await locateArchive(id)
      if (!at) {
        listNotice.value = t('history.record.gone')
        void router.replace({ path: '/actions', query: rest })
        return
      }
      const g = at.taskId ? agentWork.groups.find((x) => x.taskId === at.taskId) : undefined
      if (g) {
        selectTask(g.key, at.sessionId ?? '')
        return
      }
      if (at.sessionId && at.taskId) {
        void router.replace({ path: '/actions', query: { ...rest, session: at.sessionId } })
        return
      }
      void router.replace({ path: '/actions', query: { ...rest, record: at.archiveId ?? id } })
    } catch {
      toast(t('history.record.failed'))
      void router.replace({ path: '/actions', query: rest })
    }
  },
  { immediate: true },
)
// /actions?record=<归档编号>：没有会话的旧归档，只读地看那段对话。选了别的会话或点「新建」就退出。
const recordArchiveId = computed(() => (typeof route.query.record === 'string' ? route.query.record : ''))
function leaveRecordPage() {
  if (!route.query.record) return
  const { record: _record, ...rest } = route.query
  void router.replace({ path: '/actions', query: rest })
}
const composeOpen = computed(
  () => !loading.value && !recordArchiveId.value && !selectedId.value && !selectedWorkflowId.value && !selectedTaskKey.value && !selectedChatId.value,
)
// ── 群聊（预览，假数据）：在左栏和会话、行动、终端并列；选中后主区换成群聊页 ──
registerMessages(groupsMessages)
const selectedChatId = ref('')
const selectedChat = computed(() => groupList.find((c) => c.groupId === selectedChatId.value) ?? null)
function selectChat(id: string) {
  leaveRecordPage()
  listNotice.value = ''
  if (selectedId.value) resetProjectScopedState()
  newActionRequested.value = false
  selectedId.value = ''
  detail.value = null
  selectedWorkflowId.value = ''
  selectedTaskKey.value = ''
  selectedChatId.value = id
  const c = groupList.find((x) => x.groupId === id)
  if (c) c.unread = 0
}
// 选了别的（会话、行动、终端、新建、历史记录）就离开群聊。
watch([selectedTaskKey, selectedId, selectedWorkflowId, newActionRequested, recordArchiveId], (vals) => {
  if (vals.some(Boolean)) selectedChatId.value = ''
})
// 两步开群（新建里选「群聊」/ 对话页头「拉进群聊」）占主区；左栏选了任何东西就收起。
watch([selectedTaskKey, selectedId, selectedWorkflowId, recordArchiveId, selectedChatId], () => {
  quickGroup.open = false
})
// 「新建」菜单里点了「群聊」：弹出建群框，建好就选中这个群。
function onChatCreated(id: string) {
  selectChat(id)
}
// 行动卡片第二行的达成进度（预览用假数）。
function actionProgress(task: WorkGroup): { met: number; total: number } {
  return actionProgressMock(task.key)
}

// 左栏检索：命中项打开对应会话（并排到历史最前）；没有会话的旧归档落到只读的单对话记录页。
const searchActive = ref(false)
async function openHit(hit: HistorySearchItem) {
  const find = () => (hit.taskId ? agentWork.groups.find((x) => x.taskId === hit.taskId) : undefined) ?? (hit.sessionId ? agentWork.groupOf(hit.sessionId) : undefined)
  let g = find()
  // 较早结束的行动不在已加载的那几页里：往后翻到它出现（最多翻 12 页）。
  for (let i = 0; !g && hit.taskId && agentWork.hasMoreEnded && i < 12; i++) {
    await agentWork.loadMoreEnded()
    if (agentWork.endedPaging === 'error') break
    g = find()
  }
  if (g) return selectTask(g.key, hit.sessionId ?? '')
  if (hit.sessionId) {
    // 较早结束的会话不在已加载的列表里：按会话编号补取后落到它所属的行动。
    landedSession = hit.sessionId
    return void landOnSession(hit.sessionId)
  }
  if (hit.archiveId) void router.push({ path: '/actions', query: withMachine({ record: hit.archiveId }) })
}
// 选中一条陪同行动：默认看它的主对话（没有主对话就看最要紧的那个任务对话）。
function defaultTaskSession(g: WorkGroup): string {
  if (g.kind === 'terminal') {
    return [...g.sessions].sort((a, b) => Number(terminalOpen(b)) - Number(terminalOpen(a)) ||
      Date.parse(b.endedAt ?? b.startedAt) - Date.parse(a.endedAt ?? a.startedAt))[0]?.id ?? ''
  }
  return g.main?.id ?? [...g.members].sort(compareAgentWork)[0]?.id ?? g.former[0]?.id ?? ''
}
let terminalArchiveRequest = 0
function selectTask(key: string, sessionId = '') {
  terminalArchiveRequest++
  const g = agentWork.groups.find((x) => x.key === key)
  if (!g) return
  leaveRecordPage()
  listNotice.value = ''
  if (selectedId.value) resetProjectScopedState()
  newActionRequested.value = false
  selectedId.value = ''
  detail.value = null
  selectedWorkflowId.value = ''
  selectedTaskKey.value = key
  selectedTaskSession.value = sessionId && g.sessions.some((s) => s.id === sessionId) ? sessionId : defaultTaskSession(g)
  // 打开的是一条历史会话（已结束）：排到历史最前，并记下「最近打开」；行上显示的时间仍是结束时间。
  if (g.taskId && !groupAlive(g) && !groupHasNoSession(g)) agentWork.markOpened(g.taskId)
}
async function openTerminalArchive(group: WorkGroup, taskId: string) {
  selectTask(group.key)
  const request = terminalArchiveRequest
  try {
    const record = await getTaskRecord(taskId)
    if (request !== terminalArchiveRequest || selectedTaskKey.value !== group.key) return
    const sid = record.mainSessionId || record.members?.find((member) => member.role === 'main')?.sessionId
    if (sid) {
      await fleet.resolveSession(sid)
      if (request !== terminalArchiveRequest || selectedTaskKey.value !== group.key) return
      const resolved = agentWork.groupOf(sid)
      if (resolved?.kind === 'terminal') { selectTask(resolved.key, sid); return }
    }
  } catch {
    // The archived terminal may have been removed since the list was loaded.
  }
  if (request === terminalArchiveRequest && selectedTaskKey.value === group.key) toast(t('notify.sessionUnavailable'))
}

// 会话卡片上的「草稿」小标：这个会话里有一个还在的对话、输入框里留着没发出的话，而且它不是现在打开的那一个。
function taskHasDraft(task: WorkGroup): boolean {
  const open = task.key === selectedTaskKey.value ? selectedTaskSession.value : ''
  return hasOtherDraft(task.sessions, open, sessionDrafts.has)
}
const selectedGroup = computed(() => agentWork.groups.find((x) => x.key === selectedTaskKey.value))
const termSel = computed(() => selectedGroup.value?.kind === 'terminal'
  ? selectedGroup.value.sessions.find((session) => session.id === selectedTaskSession.value) : undefined)

// 启动 / 继续 / 换主持成功：主持的会话随机群快照到达后，选中它（快照晚到也接得住）。
function onCodenameStarted(key: string, sessionId: string) {
  void agentWork.refreshRecords()
  void router.replace({ path: '/actions', query: withMachine({ task: key, session: sessionId }) })
}
const selectedTaskEnded = computed(() => {
  const g = agentWork.groups.find((x) => x.key === selectedTaskKey.value)
  return !!g && !groupAlive(g)
})
// 交接后主对话换人、或选中的对话被移除：选中态跟着走，不留在一个已经不在这条行动里的会话上。
watch(
  () => [selectedTaskKey.value, agentWork.groups] as const,
  ([key]) => {
    if (!key) return
    const g = agentWork.groups.find((x) => x.key === key)
    if (!g) {
      selectedTaskKey.value = ''
      selectedTaskSession.value = ''
      return
    }
    if (!g.sessions.some((s) => s.id === selectedTaskSession.value)) selectedTaskSession.value = defaultTaskSession(g)
  },
)

// ── 受控工作流行动──────────────────────────────────────────────
//
// 列表与旧行动合流（同一个「当前 / 历史」），选中后右栏换成它自己的面板。
// 它的读失败不拖累旧行动：两份列表各拉各的。
async function refreshWorkflows() {
  try {
    await workflowPager.refresh()
  } catch {
    // 拉不到就先不显示新行动；下一次推送或兜底刷新会再试。
  }
}

function selectWorkflow(id: string) {
  selectedTaskKey.value = ''
  if (selectedId.value) resetProjectScopedState()
  newActionRequested.value = false
  selectedId.value = ''
  detail.value = null
  selectedWorkflowId.value = id
}

// 唯一的「新建」（NewWorkComposer）：开了会话落到它的对话页；开了行动落到行动页；只存了草稿就选中那条草稿。
const landOnNewSession = useLandOnNewSession()
function onNewSessionStarted(sessionId: string) {
  composeInit.value = null
  composePrefill.value = ''
  void landOnNewSession(sessionId)
}
// 新建迟迟没有回音：把列表刷新一次并带到眼前，让用户看那个对话是不是已经开出来了。
function onShowList() {
  void refreshAll(true)
  document.querySelector('[data-testid="ac-project-list"]')?.scrollIntoView({ block: 'start', behavior: 'smooth' })
}
// 起的是一条有代号的行动：落到它的对话页（会话没起来、行动先存下时只带行动）。
function onNewActionStarted(taskKey: string, sessionId: string) {
  composeInit.value = null
  composePrefill.value = ''
  if (sessionId) onCompanionStarted(taskKey, sessionId)
  else void onDraftSaved(taskKey)
}

// 陪同行动开起来了：主对话的会话会随机群快照到达，经 ?task= 深链选中它（快照晚到也接得住）。
function onCompanionStarted(taskKey: string, sessionId: string) {
  void router.replace({ path: '/actions', query: withMachine({ task: taskKey, session: sessionId }) })
  selectTask(taskKey, sessionId)
}

// 先存下的行动：它没有会话，只在行动记录里；刷新列表后选中它。
async function onDraftSaved(taskKey: string) {
  composeInit.value = null
  composePrefill.value = ''
  await agentWork.refreshRecords()
  void router.replace({ path: '/actions', query: withMachine({ task: taskKey }) })
  selectTask(taskKey)
}

// 别处（会话页的机器树、顶栏「＋」）要新建：带 ?new=1（可带 newMachine / newAgent 预选）跳来，这里打开新建页并把这几个参数收掉。
const composeInit = ref<{ machineId: string; agent: string } | null>(null)
function onCreateClick() {
  composeInit.value = null
  composePrefill.value = ''
  startNewAction()
}
watch(
  () => route.query.new,
  (flag) => {
    if (!flag) return
    const machine = typeof route.query.newMachine === 'string' ? route.query.newMachine : ''
    const agentName = typeof route.query.newAgent === 'string' ? route.query.newAgent : ''
    composeInit.value = machine ? { machineId: machine, agent: agentName } : null
    startNewAction()
    const { new: _n, newMachine: _m, newAgent: _a, ...rest } = route.query
    void router.replace({ path: '/actions', query: rest })
  },
  { immediate: true },
)

function onWorkflowChanged(run: WorkflowRun) {
  const done = run.tasks.filter((item) => item.status === 'done').length
  const total = run.tasks.filter((item) => item.status !== 'superseded').length
  workflowRuns.value = workflowRuns.value.map((item) =>
    item.id === run.id
      ? { ...item, title: run.title, status: run.status, tasksDone: done, tasksTotal: total, pendingKind: run.pending?.kind, updatedAt: run.updatedAt }
      : item,
  )
}

watch(
  () => workflowPush.revision,
  () => {
    const signal = workflowPush.last
    if (!signal) return
    const known = workflowRuns.value.find((item) => item.id === signal.runId)
    if (!known || known.status !== signal.status) void refreshWorkflows()
  },
)


// 通知点进来（含已经停在本页时再点一条）：/actions?project=<id> 直接定位到那个行动。
watch(
  () => route.query.project,
  (value) => {
    const id = typeof value === 'string' ? value.trim() : ''
    if (!id || id === selectedId.value || id === selectedWorkflowId.value) return
    void openPendingDecision(id)
  },
)

// 列表第二行与行首圆点：哪些行动有决策卡在等你。卡挂在某个会话上就归那个会话所在的行动；
// 判据变更申请卡、开成员 / 调路数的申请卡记的是行动编号，按编号对。
const decisionGroupKeys = computed(() => {
  const keys = new Set<string>()
  for (const d of decisions.pending) {
    const actionId = d.criteria?.actionId || d.approval?.actionId
    const g = (d.sessionId && agentWork.groupOf(d.sessionId)) || (actionId ? agentWork.groups.find((x) => x.taskId === actionId) : undefined)
    if (g) keys.add(g.key)
  }
  return keys
})
function decisionWaits(g: WorkGroup): boolean {
  return decisionGroupKeys.value.has(g.key)
}

// 正看着的这场行动里有提问出现、被答或被作废（「等你决定」里它的那几张卡变了）：立刻把它拉回来，
// 时间线上那条提问记录跟着翻成现状，不等下一轮整页刷新。
watch(
  () => decisions.items
    .filter((d) => d.kind === 'action_ask' && d.actionAsk?.projectId === selectedId.value)
    .map((d) => `${d.id}:${d.status}`)
    .join(','),
  (now, before) => {
    if (!selectedId.value || now === before) return
    void loadProject(selectedId.value, { silent: true })
  },
)
// 在「等你决定」里答完这场行动的提问（卡是先乐观拿掉的，结清要等答复落定）：再拉一遍，时间线翻成「你答复了」。
watch(
  () => decisions.actionAskSettled,
  (signal) => {
    if (signal.projectId && signal.projectId === selectedId.value) void loadProject(signal.projectId, { silent: true })
  },
)

// 🔴 节点动了就定点刷新，不再等整页轮询。
//
// 推送只说「这个行动动了」，正文仍以读接口为准——推送丢了只是慢一点，不会据一条过期推送
// 渲染出错误状态。
watch(
  () => alerts.progressRevision,
  () => {
    const signal = alerts.lastProgress
    if (!signal) return
    // 状态和本地这份不一样就回一次源：服务端把「等人拍板」重算回在跑、或者行动跑到终态时，
    // 红点该跟着变，而这条推送是唯一的通知（[判据 C4]）。
    const known = projects.value.find((item) => item.id === signal.projectId)
    if (signal.state && known && known.state !== signal.state) void attention.refresh()
    if (signal.projectId === selectedId.value) {
      // 刚读完、而这条推送并不比读到的新：合并掉，不再重拉一遍。
      if (shouldReloadOnProgress(signal, lastLoadedMark(), Date.now())) void loadProject(signal.projectId, { silent: true })
      return
    }
    // 不是当前打开的那个：只把列表拉一遍，让它那一行的状态跟上，不打断正在看的详情。
    void refreshProjects(true)
  },
)

// 兜底刷新：推送不可达（连接断了、代理吞了帧）时仍要收敛。它现在是保险，不是主路。
const fallbackRefreshMs = 180_000

// /actions?task=<key>&session=<id>：会话页「主对话」标识、会话升为主对话时都从这里进来。
//
// 🔴 深链只定一次落点。此前分组数一变（别处开了 / 结束了一条对话）就按地址栏重选一遍，
// 而地址栏还停在进来时那一条——用户已经点到别的行动、别的对话上，每次都被拽回深链那条的主对话
// （2026-10-03 用户实撞）。落点定下之后，换不换由用户自己点；快照晚到时等它到了再落。
//
// 🔴 指定的对话不在这条行动里（已移除，或还没随快照到）时，旧写法一直不算落定：分组每重算一次
// （打开历史行动时记「最近打开」本身就会让分组重算）就重选一遍、清掉输入框，地址栏又因「没落定」不跟用户走，
// 用户点到哪都被拽回来。现在找到行动就算落定：落到默认对话、地址栏随之更正；那个对话之后才到、
// 而用户还停在原处没动，再换过去。
let appliedTaskLink = ''
let lateSession: { key: string; sid: string; fallback: string } | null = null
watch(
  () => [route.query.task, route.query.session, agentWork.groups.length] as const,
  ([task, session]) => {
    const key = typeof task === 'string' ? task : ''
    if (!key) {
      appliedTaskLink = ''
      lateSession = null
      return
    }
    const sid = typeof session === 'string' ? session : ''
    const link = `${key}\n${sid}`
    if (link === appliedTaskLink) {
      const late = lateSession
      if (!late) return
      if (selectedTaskKey.value !== late.key || selectedTaskSession.value !== late.fallback) {
        lateSession = null
        return
      }
      if (!agentWork.groups.find((x) => x.key === late.key)?.sessions.some((s) => s.id === late.sid)) return
      lateSession = null
      selectedTaskSession.value = late.sid
      return
    }
    const g = agentWork.groups.find((x) => x.key === key)
    if (!g) return
    const present = !sid || g.sessions.some((s) => s.id === sid)
    if (key !== selectedTaskKey.value || (present && sid && sid !== selectedTaskSession.value)) selectTask(key, present ? sid : '')
    lateSession = null
    if (present) {
      appliedTaskLink = link
      return
    }
    const fallback = selectedTaskSession.value
    lateSession = { key, sid, fallback }
    appliedTaskLink = `${key}\n${fallback}`
    void router.replace({ path: '/actions', query: withMachine(fallback ? { task: key, session: fallback } : { task: key }) })
  },
  { immediate: true },
)
// /actions?session=<id>（通知、手机应用深链、旧会话地址的落点）：落到会话所属行动的「对话」，并选中这个会话。
// 很久以前结束的会话不在已加载的列表里，按编号补取；取不到才说打不开。落定后地址栏换成 ?task=…&session=…。
let landedSession = ''
let terminalSessionLink = ''
// 正在看的对话：给「一轮已完成」的提示判断用；离开行动页清空。
watch(selectedTaskSession, (sid) => setViewingSession(sid), { immediate: true })
onBeforeUnmount(() => setViewingSession(''))
const GROUP_WAIT_MS = 20000
// 会话在、所属分组还没到（工作空间的会话挂上行动要等握手）：最多等 20 秒，分组到了就选中。
function waitForGroup(sid: string): Promise<WorkGroup | undefined> {
  return new Promise((resolve) => {
    let stop = () => {}
    const timer = window.setTimeout(() => {
      stop()
      resolve(agentWork.groupOf(sid))
    }, GROUP_WAIT_MS)
    stop = watch(
      () => agentWork.groupOf(sid),
      (g) => {
        if (!g) return
        window.clearTimeout(timer)
        stop()
        resolve(g)
      },
    )
  })
}
async function landOnSession(sid: string) {
  let g = agentWork.groupOf(sid)
  let found = !!g
  if (!g) {
    try {
      found = !!(await fleet.resolveSession(sid))
    } catch {
      /* 取不到就在下面统一提示 */
    }
    g = agentWork.groupOf(sid)
  }
  // 只有会话确实不存在才说「已不可用」；会话在、分组没到就等分组，等不到也不弹提示。
  if (!g && found) g = await waitForGroup(sid)
  if (!g) {
    if (!found) toast(t('notify.sessionUnavailable'))
    const { session: _s, ...rest } = route.query
    void router.replace({ path: '/actions', query: rest })
    return
  }
  selectTask(g.key, sid)
}
watch(
  () => [route.query.session, route.query.task, fleet.synced] as const,
  ([session, task, synced]) => {
    const sid = typeof session === 'string' ? session : ''
    if (!sid || (typeof task === 'string' && task)) {
      landedSession = ''
      return
    }
    if (!synced || sid === landedSession) return
    landedSession = sid
    void landOnSession(sid)
  },
  { immediate: true },
)
// 地址栏跟着用户自己的选择走：刷新还落在原处，别处再点同一条深链也确实是一次跳转。
// 深链还没落定时不动它（快照晚到的那段时间，地址栏上就是要去的地方）。
watch(
  () => [selectedTaskKey.value, selectedTaskSession.value] as const,
  ([key, sid]) => {
    if (route.path !== '/actions') return
    const current = `${typeof route.query.task === 'string' ? route.query.task : ''}\n${
      typeof route.query.session === 'string' ? route.query.session : ''}`
    if (route.query.task && current !== appliedTaskLink) return
    if (!key) {
      if (!route.query.task && !(terminalSessionLink && route.query.session === terminalSessionLink)) return
      terminalSessionLink = ''
      const { task: _task, session: _session, ...rest } = route.query
      appliedTaskLink = ''
      void router.replace({ path: '/actions', query: rest })
      return
    }
    if (selectedGroup.value?.kind === 'terminal') {
      terminalSessionLink = sid
      const query = withMachine(sid ? { session: sid } : { task: key })
      if (!sid || route.query.task || route.query.session !== sid) {
        landedSession = sid
        void router.replace({ path: '/actions', query })
      }
      return
    }
    terminalSessionLink = ''
    const link = `${key}\n${sid}`
    if (link === current) return
    appliedTaskLink = link
    void router.replace({ path: '/actions', query: withMachine(sid ? { task: key, session: sid } : { task: key }) })
  },
  // 机群已同步时，上面的深链落点在页面初始化期间就同步选定了，这一步不能错过那次选择。
  { immediate: true },
)

// 行动页开着期间，机群快照（relay 每写一次行动档案都会推）才会触发重读行动记录，概览据修订号静默刷新；离开就不拉。
let releaseRecords: (() => void) | undefined
onMounted(async () => {
  void sessionDrafts.load()
  releaseRecords = agentWork.trackRecords()
  const initial = route.query.project
  requestedProjectId.value = typeof initial === 'string' ? initial.trim() : ''
  window.addEventListener('resize', onViewportResize)
  await refreshAll()
  await refreshRunningCalls()
  await scrollFlowToBottom(true)
  measureClips()
  syncAxisPixel()
  updateFlowHints()
  refreshTimer = window.setInterval(() => {
    if (document.visibilityState !== 'hidden' && !refreshing.value && !projectMutating.value) {
      void refreshAll(true)
    }
  }, fallbackRefreshMs)
  // 在跑的东西要按秒看：它的价值就在于「现在」。页面不可见时不拉，别在后台空烧。
  startCallClock()
})

onBeforeUnmount(() => {
  markViewGone()
  releaseRecords?.()
  if (refreshTimer !== undefined) window.clearInterval(refreshTimer)
  stopCallClock()
  disposeFlow()
  window.removeEventListener('resize', onViewportResize)
})

function onViewportResize() {
  syncDetailsWidth()
  // 窗口一窄，同一段话的行数就变了：折叠判据要跟着重量一次。
  measureClips()
  // 外框内边距是 clamp(…,2vw,…)：窗口一变，流的内容起点也跟着变，竖轴的整像素补偿要重算。
  syncAxisPixel()
  updateFlowHints()
}

function toggleDrawer(key: string) {
  openDrawers.value = { ...openDrawers.value, [key]: !openDrawers.value[key] }
}
</script>

<template>
  <main ref="pageEl" class="ac-page" :class="{ 'conversation-focused': selectedTaskKey && selectedTaskSession, 'conversation-list-open': conversationListOpen }">
    <div class="ac-grid">
      <!-- ══ 左：我有哪几场行动，哪场在等我。222px，与产品 .shell 左栏同宽 ══ -->
      <GroupCreateDialog @created="onChatCreated" />
      <PreviewThemeChip />
      <aside class="ac-list" data-testid="ac-project-list">
        <!-- 评审稿：只有一个「新建」，右栏换成「要做什么」输入框；要长期推进的点「起代号」。 -->
        <button class="ac-new" type="button" data-testid="ac-create" @click="onCreateClick">
          <span class="ac-new-plus" aria-hidden="true">+</span>{{ t('actionCenter.newSession') }}
        </button>
        <button v-if="selectedTaskKey && selectedTaskSession" type="button" class="ac-conversation-list-toggle" data-testid="ac-conversation-list-toggle" :aria-expanded="conversationListOpen" @click="conversationListOpen = !conversationListOpen">
          {{ t(conversationListOpen ? 'actionCenter.hideActionList' : 'actionCenter.switchAction') }}
        </button>

        <p v-if="listNotice" class="ac-list-notice" role="status" data-testid="ac-list-notice">
          <span>{{ listNotice }}</span>
          <button type="button" :aria-label="t('actionNav.filter.machineClear')" @click="listNotice = ''">×</button>
        </p>
        <!-- 历史检索：按标题、结局、对话内容搜；有输入时整列换成命中列表，清空恢复。 -->
        <div class="ac-hist-search">
          <HistorySearch @active="(v: boolean) => (searchActive = v)" @open="openHit" />
        </div>

        <!-- 评审稿：不再按「代号行动 / 会话」分类，也不再有「显示终端」；只在有别处派来的行动时保留来源筛选。 -->
        <div v-if="sourceVisible" class="ac-filter-sub">
          <KSelect
            class="ac-filter-source"
            variant="pill"
            :model-value="activeSource"
            :options="sourceSelectOptions"
            :label="t('actionNav.filter.source')"
            testid="ac-filter-source"
            @change="(v) => setSourceFilter(v as string)"
          />
        </div>

        <div v-if="machineFilter" class="ac-filter-machine" data-testid="ac-filter-machine">
          <span>{{ t('actionNav.filter.machine', { name: fleet.machineLabel(machineFilter) || machineFilter }) }}</span>
          <button type="button" :aria-label="t('actionNav.filter.machineClear')" :title="t('actionNav.filter.machineClear')" data-testid="ac-filter-machine-clear" @click="clearMachineFilter">×</button>
        </div>

        <div v-show="!searchActive" class="ac-list-scroll">
          <p v-if="loading" class="ac-muted">{{ t('actionCenter.loadingProjects') }}</p>
          <div v-else-if="listLoadFailed" class="ac-list-failed" role="status" data-testid="ac-list-failed">
            <p>{{ listFailureText }}</p>
            <button
              type="button"
              class="ac-lnk"
              data-testid="ac-list-retry"
              :disabled="refreshing"
              @click="retryListLoad"
            >{{ t('actionCenter.listRetry') }}</button>
          </div>
          <p
            v-else-if="projects.length === 0 && workflowRuns.length === 0 && agentWork.groups.length === 0"
            class="ac-empty"
          >{{ t('actionCenter.emptyProjects') }}</p>
          <p v-else-if="projectGroups.length === 0 && !historyMore && olderHidden > 0" class="ac-empty" data-testid="ac-window-empty">{{ t(activeSource || machineFilter ? 'actionNav.history.windowEmptyFiltered' : 'actionNav.history.windowEmpty') }}</p>
          <p v-else-if="projectGroups.length === 0 && !historyMore" class="ac-empty" data-testid="ac-filter-empty">{{ t('actionNav.filter.empty') }}</p>
          <template v-for="group in projectGroups" :key="group.key">
            <p class="ac-group">{{ group.label }}</p>
            <!-- 行动（轻量行动与代号行动并排）：轻量行动用会话标题、下面一行小字「电脑 · 智能体」，平铺一行；
                 代号行动用代号，整行是一张略微浮起的卡片（浅一级底色、细边框，没有左侧竖线），时间挪到第一行末尾，第二行末尾叠起的小圆点加「n 路」
                 表示成员数，不再挂「代号」文字标（用户 v4 定 A 方案）。凭据起的写「由 X 派出」。选中的那一条在这里展开它的对话树。 -->
            <template v-for="row in group.rows" :key="row.key">
              <TerminalCard v-if="row.kind === 'term'" :group="row.group" :selected="termSel?.id"
                @pick="(sid) => selectTask(row.group.key, sid)" @archive="(id) => openTerminalArchive(row.group, id)" />
              <GroupCard v-else-if="row.kind === 'group'" :group="row.chat" :selected="row.chat.groupId === selectedChatId" :past="group.key === 'history'" @pick="selectChat(row.chat.groupId)" />
              <template v-else-if="row.kind === 'task'">
                <div
                  v-for="task in [row.task]"
                  :key="task.key"
                  class="ac-item-row ac-task-row"
                  :class="{ on: task.key === selectedTaskKey, past: group.key === 'history' }"
                  :data-testid="`ac-task-${task.key}`"
                  :data-kind="task.codename ? 'codename' : 'light'"
                  :data-state="taskDot(task, decisionWaits(task))"
                >
                  <div
                    class="ac-task-line"
                  >
                    <button
                      type="button"
                      class="ac-item"
                      :class="{ on: task.key === selectedTaskKey }"
                      @click="selectTask(task.key)"
                    >
                      <i v-if="ringOfDot(taskDot(task, decisionWaits(task)))" class="kring" :data-ring="ringOfDot(taskDot(task, decisionWaits(task)))" :data-testid="`ac-ring-${task.key}`" aria-hidden="true"></i>
                      <span class="ac-item-name">
                        <!-- 行首是类型图标（会话 = 对话气泡、行动 = 靶心），四类卡片一眼能分开；状态画在整圈边框上（.kring），不再压小点。 -->
                        <span class="ac-kind" :data-kind="task.codename ? 'action' : 'session'" role="img" :aria-label="taskStateText(task, decisionWaits(task)) || taskDotLabel(task, decisionWaits(task))">
                          <i class="wb-ico" :style="{ '--src': task.codename ? 'url(/icons/wb/target.svg)' : 'url(/icons/wb/chat.svg)' }" aria-hidden="true"></i>
                        </span>
                        <b :title="task.brief || undefined">{{ task.name }}</b>
                        <!-- 评审稿 v6（主持审 v6）：时间一律在第一行末尾，和代号卡片一致；第二行只放状态字与行尾「n 路」。 -->
                        <small class="ac-item-time" :title="fullTime(task.latest) || undefined" data-testid="ac-item-time">{{ listTime(task.latest) }}</small>
                      </span>
                      <span v-if="task.codename" class="ac-progress" :data-testid="`ac-progress-${task.key}`">
                        <span class="ac-progress-bar" aria-hidden="true"><i v-for="k in actionProgress(task).total" :key="k" :class="{ met: k <= actionProgress(task).met }"></i></span>
                        <span>{{ t('groups.card.progress', { met: actionProgress(task).met, total: actionProgress(task).total }) }}</span>
                      </span>
                      <span v-if="taskStateText(task, decisionWaits(task)) || taskShowsCrew(task) || taskHasDraft(task)" class="ac-item-meta">
                        <span v-if="taskStateText(task, decisionWaits(task))" class="ac-item-state" :data-state="taskDot(task, decisionWaits(task))" :data-testid="`ac-state-${task.key}`">{{ glueDots(taskStateText(task, decisionWaits(task))) }}</span>
                        <span v-if="taskHasDraft(task)" class="ac-draft" :data-testid="`ac-draft-${task.key}`"><i class="wb-ico" style="--src: url(/icons/chat/pencil.svg)" aria-hidden="true"></i>{{ chatMessages[locale].draftBadge }}</span>
                        <span
                          v-if="taskShowsCrew(task)"
                          class="ac-crew"
                          role="img"
                          :title="t('actionNav.crew.aria', { n: task.members.length })"
                          :aria-label="t('actionNav.crew.aria', { n: task.members.length })"
                          :data-testid="`ac-crew-${task.key}`"
                        ><i v-for="k in Math.min(task.members.length, 3)" :key="k"></i><b>{{ t('actionNav.crew.n', { n: task.members.length }) }}</b></span>
                      </span>
                      <span v-if="!task.codename && taskSubtitle(task)" class="ac-item-sub" :data-testid="`ac-sub-${task.key}`">{{ taskSubtitle(task) }}</span>
                      <span v-if="taskSourceName(task)" class="ac-item-src" :data-testid="`ac-from-${task.key}`">{{ t('actionNav.dispatchedBy', { name: taskSourceName(task) }) }}</span>
                      <span v-if="groupLaunchClient(task)" class="ac-item-src" :data-testid="`ac-launch-${task.key}`">{{ launchedByText(groupLaunchClient(task)) }}</span>
                    </button>
                    <!-- 评审稿：去掉「收起 / 放回」（⌃ ⌄）；历史只放已结束的行动。 -->
                  </div>
                  <TaskConversationList
                    v-if="task.key === selectedTaskKey && groupAlive(task) && (task.codename || task.sessions.length > 1)"
                    :group="task"
                    :selected-id="selectedTaskSession"
                    @select="(s) => (selectedTaskSession = s.id)"
                  />
                </div>
              </template>
              <template v-else-if="row.kind === 'workflow'">
                <!-- 受控工作流行动：与存量行动同一套行样式、同一个点的语义。 -->
                <div
                  v-for="run in [row.run]"
                  :key="run.id"
                  class="ac-item-row"
                  :class="{ on: run.id === selectedWorkflowId, past: group.key === 'history' }"
                  :data-testid="`ac-item-row-${run.id}`"
                >
                  <button
                    type="button"
                    class="ac-item"
                    :class="{ on: run.id === selectedWorkflowId }"
                    @click="selectWorkflow(run.id)"
                  >
                    <span class="ac-item-name">
                      <i
                        class="ac-dot"
                        :class="{ still: workflowDot(run) !== 'running' && workflowDot(run) !== 'waiting' }"
                        :data-state="workflowDot(run)"
                        :data-testid="`ac-dot-${run.id}`"
                        role="img"
                        :aria-label="workflowStateText(run)"
                      ></i>
                      <b>{{ run.title }}</b>
                    </span>
                    <span class="ac-item-meta">
                      <span
                        class="ac-item-state"
                        :data-state="workflowDot(run)"
                        :data-testid="`ac-item-state-${run.id}`"
                      >{{ workflowStateText(run) }}</span>
                      <small :title="fullTime(run.updatedAt) || undefined">{{ listTime(run.updatedAt) }}</small>
                    </span>
                  </button>
                </div>
              </template>
              <template v-else>
                <div
                  v-for="project in [row.project]"
                  :key="project.id"
                  class="ac-item-row"
                  :class="{ on: project.id === selectedId, past: group.key === 'history', stoppable: canStopProject(project) }"
                  :data-testid="`ac-item-row-${project.id}`"
                >
                  <button
                    type="button"
                    class="ac-item"
                    :class="{ on: project.id === selectedId }"
                    @click="loadProject(project.id)"
                  >
                    <span class="ac-item-name">
                      <!-- 状态只用一个点：金＝等你回复、蓝＝在跑、空心＝已结束。点是纯视觉的，
                           所以带一个文本替身，读屏与断言都不靠颜色。 -->
                      <i
                        class="ac-dot"
                        :class="{ still: projectDotStill(project) }"
                        :data-state="projectDot(project)"
                        :data-testid="`ac-dot-${project.id}`"
                        role="img"
                        :aria-label="projectDotLabel(project)"
                      ></i>
                      <b>{{ project.title }}</b>
                    </span>
                    <span class="ac-item-meta">
                      <!-- 🔴 状态文字与左边那个圆圈取**同一个**语义值：
                           两处呼应，不许各说各的。 -->
                      <span
                        class="ac-item-state"
                        :data-state="projectDot(project)"
                        :data-testid="`ac-item-state-${project.id}`"
                      >{{ projectStateText(project) }}</span>
                      <small :title="fullTime(project.updatedAt) || undefined">{{ listTime(project.updatedAt) }}</small>
                    </span>
                    <!-- 其它产品替你派来的：列表里就说清是谁交办的。 -->
                    <span
                      v-if="project.delegateSource?.displayName?.trim()"
                      class="ac-item-src"
                      :data-testid="`ac-item-src-${project.id}`"
                    >{{ t('actionCenter.delegatedBy', { name: project.delegateSource.displayName.trim() }) }}
                    </span>
                  </button>
                  <!-- 终止入口在行上：选中行常驻，其余悬停 / 聚焦时露出（[判据 C2]）。
                       评审稿（主持 v2 e）：原来是卡片外一个没有字的「×」，还越出栏边界；改成卡片右上角、带字的
                       「到此为止」，与页头同一个叫法、同一个动作（点了照旧先弹确认）。
                       不嵌进卡片按钮里（按钮里不能再放按钮），绝对定位压在卡片内；用 opacity 过渡，行宽不跳。 -->
                  <button
                    v-if="canStopProject(project)"
                    type="button"
                    class="ac-item-stop"
                    :data-testid="`ac-stop-${project.id}`"
                    :aria-label="t('actionCenter.stopAction')"
                    :title="t('actionCenter.stopAction')"
                    :disabled="projectMutating"
                    @click.stop="stopProjectFromList(project)"
                  >{{ t('actionCenter.cancelProject') }}</button>
                </div>
              </template>
            </template>
          </template>
          <!-- 更早的行动：滚到底按页取（加载中 / 失败可重试 / 到底三态与其它长列表共用一个页脚）。 -->
          <div v-if="!showOlder && olderHidden > 0" class="ac-hist-older" data-testid="ac-history-older">
            <button type="button" class="ac-lnk" data-testid="ac-history-older-btn" @click="showOlder = true">{{ t('actionNav.history.older') }}</button>
            <small>{{ t('actionNav.history.olderHint') }}</small>
          </div>
          <div v-else-if="historyMore || historyEverPaged || historyFailed" ref="historySentinel" class="ac-hist-more" data-testid="ac-history-more">
            <PagerFooter :loading="historyLoading" :failed="historyFailed" :done="!historyMore" :count="historyEverPaged ? historyCount : 0" @retry="loadMoreHistory" />
          </div>
        </div>

        <!-- 左栏底部只留本页的动作：
             默认领队是**设置项**不是操作项，它的正主一直在设置页的编排一栏，这里那条
             「默认领队 · 机器 · agent」只是个重复的快捷入口，与「当前 / 历史」的语义不搭，
             画板左栏底部也是空的。刷新是这一页的操作，留着，收成图标按钮。 -->
        <footer v-if="asideFootVisible" class="ac-aside-foot">
          <!-- 本计费周期流量常驻在左下角（C24）：点开流量面板。 -->
          <component :is="TrafficMeter" v-if="TrafficMeter" />
          <button
            class="ac-refresh"
            type="button"
            data-testid="ac-refresh"
            :disabled="loading || refreshing"
            :aria-label="t('actionCenter.refresh')"
            :title="t('actionCenter.refresh')"
            @click="refreshAll(true)"
          ><RefreshIcon :size="14" /></button>
        </footer>
      </aside>

      <!-- ══ 右：两态。没选中是新建行动，选中一场是那场行动（[判据 C1]）══ -->
      <section class="ac-main">
      <!-- ① 没选中 → 新建行动：一屏只做一件事 -->
      <div v-if="quickGroup.open" class="ac-compose-host" data-testid="ac-group-quick">
        <GroupQuickComposer @created="onChatCreated" @back="quickGroup.open = false" />
      </div>
      <GroupPane v-else-if="selectedChat" :key="selectedChat.groupId" :group="selectedChat" />
      <HistoryRecordOnly v-else-if="recordArchiveId" :key="recordArchiveId" :archive-id="recordArchiveId" @deleted="startNewAction" />

      <TerminalPane v-else-if="termSel && selectedGroup" :session="termSel" :name="selectedGroup.name" @removed="startNewAction" />
      <p v-else-if="selectedGroup?.kind === 'terminal'" class="ac-terminal-empty">{{ t('terminal.empty') }}</p>

      <div v-else-if="composeOpen" class="ac-compose-host" data-testid="ac-compose">
        <NewWorkComposer
          :prefill="composePrefill"
          :prefer-machine="machineFilter || undefined"
          :initial-machine-id="composeInit?.machineId"
          :initial-agent="composeInit?.agent"
          @started="onNewSessionStarted"
          @action-started="onNewActionStarted"
          @draft-saved="onDraftSaved"
          @show-list="onShowList"
          @update-machine="(id: string) => router.push(updateMachineLocation(id))"
          @create-group="openQuickGroup()"
        />
      </div>

      <!-- ①⁗ 选中一条带代号的行动 → 代号作标题的行动页：概览 / 文件 / 运行记录 / 对话（牵线 J4） -->
      <ActionCodenamePage
        v-else-if="selectedTaskKey && selectedGroup?.codename"
        :key="selectedGroup.key"
        :group="selectedGroup"
        @changed="agentWork.refreshRecords()"
        @started="(sid) => onCodenameStarted(selectedGroup!.key, sid)"
        @deleted="startNewAction"
        @open-session="(sid) => (selectedTaskSession = sid)"
      >
        <template #talk>
          <ZeroSessionPanel v-if="selectedGroup && groupHasNoSession(selectedGroup)" :group="selectedGroup" @ended="agentWork.refreshRecords()" />
          <HistoryRecordView v-else-if="selectedTaskEnded && selectedGroup" :group="selectedGroup" :focus-session-id="selectedTaskSession" @deleted="agentWork.refreshRecords()" />
          <CompanionTaskPanel
            v-else-if="selectedTaskSession"
            embedded
            :group-key="selectedTaskKey"
            :session-id="selectedTaskSession"
            @select="(id) => (selectedTaskSession = id)"
          />
          <p v-else class="ac-empty" data-testid="ac-codename-no-talk">{{ t('actionCodename.overview.lanesEmpty') }}</p>
        </template>
      </ActionCodenamePage>

      <!-- ①″ 选中一条轻量行动（会话）→ 页头 + 「对话 · 设备」：极客模式是终端 + 右栏；已结束的是这场行动的记录；
           没有对话的未结束行动给「结束行动」 -->
      <LightActionPage
        v-else-if="selectedTaskKey && selectedGroup"
        :key="selectedGroup.key"
        :group="selectedGroup"
        :session-id="selectedTaskSession"
        @select="(id) => (selectedTaskSession = id)"
        @changed="agentWork.refreshRecords()"
      />

      <!-- ①′ 选中一场受控工作流行动 → 它自己的面板 -->
      <WorkflowRunPanel
        v-else-if="selectedWorkflowId"
        :key="selectedWorkflowId"
        :run-id="selectedWorkflowId"
        @changed="onWorkflowChanged"
      />

      <!-- ② 选中一场 → 时间线 + 工作面 -->
      <div v-else class="ac-stage" :class="{ 'details-open': detailsPanelOpen }" data-testid="ac-stage">
      <section class="ac-conv">
        <p v-if="detailLoading" class="ac-empty">{{ t('actionCenter.loadingDetail') }}</p>
        <template v-else-if="detail && selectedProject">
          <header class="ac-conv-head">
            <h1>{{ selectedProject.title }}</h1>
            <span v-if="delegateSourceName" class="ac-tag src" data-testid="ac-launch-source">
              {{ t('actionCenter.delegatedBy', { name: delegateSourceName }) }}
            </span>
            <!-- 🔴 [判据 C7] 等你回复的徽标可点，直接落到需要你的那一处——长流里这是最常用的
                 一次跳转。没有待答的那一处时它只是个标签，不假装可点。 -->
            <button
              v-if="waitingHeadEntryId"
              class="ac-tag state wait ac-tag-jump"
              type="button"
              data-testid="ac-waiting-badge"
              :data-state="selectedProject.state"
              :title="t('actionCenter.flow.jumpToWaiting')"
              :aria-label="`${projectStateLabel(selectedProject)} · ${t('actionCenter.flow.jumpToWaiting')}`"
              @click="jumpToFlowEntry(waitingHeadEntryId)"
            >{{ projectStateLabel(selectedProject) }}</button>
            <span
              v-else
              class="ac-tag state"
              data-testid="ac-project-state"
              :class="{ wait: selectedProject.state === 'waiting_decision' }"
              :data-state="selectedProject.state"
            >{{ projectStateLabel(selectedProject) }}</span>
            <div class="ac-conv-ops">
              <button
                class="ac-lnk"
                type="button"
                data-testid="ac-details-panel-toggle"
                :aria-expanded="detailsPanelOpen"
                @click="detailsPanelOpen = !detailsPanelOpen"
              >{{ detailsPanelOpen ? t('actionCenter.detailsClose') : t('actionCenter.details') }}</button>
              <button
                v-if="selectedProject.state === 'draft'"
                class="ac-lnk"
                type="button"
                data-testid="ac-start-draft"
                :disabled="projectMutating"
                @click="startDraftProject"
              >{{ t('actionCenter.startDraft') }}</button>
              <!-- 等待名额也能暂停：它是活跃状态（还想派、只是暂时没名额），
                   不给暂停等于让用户只能一路取消。 -->
              <button
                v-if="['running', 'waiting_decision', 'waiting_resource'].includes(selectedProject.state)"
                class="ac-lnk"
                type="button"
                data-testid="ac-pause-project"
                :disabled="projectMutating"
                @click="mutateProjectState('paused')"
              >{{ t('actionCenter.pause') }}</button>
              <button
                v-if="selectedProject.state === 'paused'"
                class="ac-lnk"
                type="button"
                data-testid="ac-resume-project"
                :disabled="projectMutating"
                @click="mutateProjectState('running')"
              >{{ t('actionCenter.resume') }}</button>
              <button
                v-if="!['completed', 'failed', 'cancelled'].includes(selectedProject.state)"
                class="ac-lnk danger"
                type="button"
                data-testid="ac-cancel-project"
                :disabled="projectMutating"
                @click="mutateProjectState('cancelled')"
              >{{ t('actionCenter.cancelProject') }}</button>
              <button
                v-else
                class="ac-lnk danger"
                type="button"
                data-testid="ac-delete-project"
                :disabled="projectMutating"
                @click="deleteSelectedProject"
              >{{ t('actionCenter.deleteProject') }}</button>
            </div>
          </header>

          <!-- 🔴 [判据 C7] 贴边提示与「N 条新消息」贴在流的外面：节点会随内容滚走，这两条不会。 -->
          <div class="ac-flowwrap">
            <div v-if="waitingOutside.above.length" class="ac-flowhead">
              <button
                class="ac-edge"
                type="button"
                data-testid="ac-waiting-above"
                @click="jumpToWaiting('up')"
              >{{ t('actionCenter.flow.waitingAbove', { n: waitingOutside.above.length }) }}</button>
            </div>

            <div ref="flowEl" class="ac-flow" data-testid="ac-flow" @scroll="onFlowScroll">
              <div class="ac-flow-in" :style="{ '--ac-axis-nudge': `${axisNudge}px` }">
                <!-- 一条贯穿的竖轴：整像素定位（left 整数 + width 2px），不用 translateX(-50%)。 -->
                <i
                  v-if="timeline.length"
                  class="ac-axis"
                  aria-hidden="true"
                  data-testid="ac-flow-axis"
                ></i>
                <p v-if="timeline.length === 0" class="ac-empty">{{ t('actionCenter.flow.empty') }}</p>

                <template v-for="entry in timeline" :key="entry.id">
                  <!-- 系统条：居中、细、不抢戏 -->
                  <div
                    v-if="entry.who === 'system'"
                    class="ac-sys"
                    :class="{
                      warn: entry.tone === 'warn',
                      fresh: freshFlowIds.has(entry.id),
                      flash: flashFlowId === entry.id,
                    }"
                    :data-kind="entry.kind"
                    :data-flow-id="entry.id"
                    :data-flow-node="entry.node"
                    :data-testid="`ac-flow-${entry.id}`"
                  >
                    <span
                      class="ac-axis-node"
                      aria-hidden="true"
                      :data-tier="entry.node"
                      :data-testid="`ac-node-${entry.id}`"
                    ></span>
                    <span>{{ entry.say }}</span>
                    <small v-if="entry.note">{{ entry.note }}</small>
                    <!-- relay 早就算好了「卡在哪一层、几分之几」，这里才第一次显示出来。 -->
                    <ul v-if="entry.extraLines?.length" class="ac-wait-blockers" data-testid="ac-wait-blockers">
                      <li v-for="line in entry.extraLines" :key="line">{{ line }}</li>
                    </ul>
                    <WaitingEntry
                      v-if="entry.waitAsk && askCardOf(entry.waitAsk)"
                      class="ac-wait-entry"
                      :decisions="[askCardOf(entry.waitAsk)!]"
                      data-testid="ac-wait-decision-entry"
                    />
                  </div>

                  <!-- 一条消息 = 一个人说的一件事 -->
                  <div
                    v-else
                    class="ac-msg"
                    :class="[entry.who, {
                      fresh: freshFlowIds.has(entry.id),
                      flash: flashFlowId === entry.id,
                    }]"
                    :data-kind="entry.kind"
                    :data-flow-id="entry.id"
                    :data-flow-node="entry.node"
                    :data-testid="`ac-flow-${entry.id}`"
                  >
                    <div class="ac-bd">
                      <div class="ac-hd">
                        <!-- 🔴 节点接手了「这是谁」（原方形头像已退役）。它挂在这一行里而不是外层，
                             圆心才与消息头文字中线严格对齐——判据要的是几何断言，不是肉眼差不多。 -->
                        <button
                          v-if="flowNodeClickable(entry.node)"
                          class="ac-axis-node"
                          type="button"
                          :data-tier="entry.node"
                          :data-testid="`ac-node-${entry.id}`"
                          :title="flowNodeLabel(entry.node)"
                          :aria-label="flowNodeLabel(entry.node)"
                          @click="jumpToFlowEntry(entry.id)"
                        ></button>
                        <span
                          v-else
                          class="ac-axis-node"
                          aria-hidden="true"
                          :data-tier="entry.node"
                          :data-testid="`ac-node-${entry.id}`"
                        ></span>
                        <b>{{ entry.whoName }}</b>
                        <span>{{ entry.meta }}</span>
                        <span class="ac-hd-time">{{ entry.time }}</span>
                      </div>

                      <!-- 单条消息高度上限为视口一半：一条消息撑不爆一屏（[判据 C1]） -->
                      <div class="ac-content">
                        <!-- 用户贴的图就挂在他那条话下面：他描述问题时贴的，
                             回来看的时候当然要还在那儿。点开看原图。 -->
                        <div
                          v-if="entry.id === 'delegate' && projectImages.length"
                          class="ac-msg-shots"
                          data-testid="ac-flow-images"
                        >
                          <a
                            v-for="image in projectImages"
                            :key="image.id"
                            class="ac-msg-shot"
                            :href="projectImageURLs[image.id]"
                            target="_blank"
                            rel="noopener"
                          >
                            <img
                              v-if="projectImageURLs[image.id]"
                              :src="projectImageURLs[image.id]"
                              :alt="image.name || t('actionCenter.compose.shotName')"
                            >
                          </a>
                        </div>
                        <!-- 提问在时间线上只是一条记录（汇流 DC-1）：答复在「等你决定」里那张卡上，这里给一个落到那张卡的行内入口。
                             要说别的用页面底部那一个输入框——一页不放两个输入框。 -->
                        <div v-if="entry.kind === 'ask' && entry.event" class="ac-ask" :class="{ done: !!entry.event.ackedAt }">
                          <p class="ac-ask-q">{{ entry.say }}</p>
                          <!-- 🔴 三态只由**这条事件本身**判，不掺进「此刻能不能打字」：
                               还没结清 = 还在等你（不管行动此刻在跑还是暂停）；结清且有答复 = 你答过了；
                               结清但没有答复 = 它随那一步一起失效了。把最后一句说给一条还在等人的提问，
                               等于当着用户的面把一个真问题判死。 -->
                          <template v-if="!entry.event.ackedAt">
                            <WaitingEntry
                              v-if="askCardOf(entry.event)"
                              class="ac-ask-entry"
                              :decisions="[askCardOf(entry.event)!]"
                              :data-testid="`ac-decision-entry-${entry.event.seq}`"
                            />
                            <p
                              v-else-if="sayOpen"
                              class="ac-ask-tip"
                            >{{ t('actionCenter.flow.askNoOptions') }}</p>
                          </template>
                          <p
                            v-else-if="entry.event.payload.answer"
                            class="ac-ask-done"
                            :data-testid="`ac-decision-answered-${entry.event.seq}`"
                          >
                            {{ t('actionCenter.flow.answeredWith', { answer: answerText(entry.event.payload) }) }}
                          </p>
                          <!-- 作废分两种，原因不同就别共用一句话：
                               askVoided = 那一步结束了，问题跟着没了意义；
                               askSupersededBody = 等待自己解除了，云鸢已经接着往下做。 -->
                          <!-- 执行体自己放弃等待（超时后按保守路径继续）：
                               说清是它没等到、已经往下走了，这个问题不用再答。 -->
                          <p
                            v-else-if="entry.event.payload.superseded && entry.event.payload.reason === 'worker_gave_up'"
                            class="ac-ask-void"
                            :data-testid="`ac-decision-gaveup-${entry.event.seq}`"
                          >
                            {{ askGaveUpBody(entry.event) }}
                          </p>
                          <p
                            v-else-if="entry.event.payload.superseded && entry.event.payload.reason === 'action_ended'"
                            class="ac-ask-void"
                            :data-testid="`ac-decision-ended-${entry.event.seq}`"
                          >
                            {{ t('actionCenter.flow.askActionEnded') }}
                          </p>
                          <p
                            v-else-if="entry.event.payload.superseded"
                            class="ac-ask-void"
                            :data-testid="`ac-decision-superseded-${entry.event.seq}`"
                          >
                            {{ t('actionCenter.flow.askSupersededBody') }}
                          </p>
                          <p v-else class="ac-ask-void" :data-testid="`ac-decision-void-${entry.event.seq}`">
                            {{ t('actionCenter.flow.askVoided') }}
                          </p>
                          <p
                            v-if="askUndelivered(entry.event)"
                            class="ac-undelivered"
                            :data-testid="`ac-decision-undelivered-${entry.event.seq}`"
                          >
                            {{ t('actionCenter.decisionNotDelivered') }}
                            {{ t('actionCenter.reopenLeadHint') }}
                            <button
                              class="ac-text-action"
                              type="button"
                              data-testid="ac-reopen-lead"
                              @click="reopenLead"
                            >{{ t('actionCenter.reopenLead') }}</button>
                          </p>
                        </div>

                        <template v-else>
                          <!-- 🔴 agent 自己写的成品文本按 Markdown 渲染。
                               生产实拍：`**加粗**` 显示成字面星号、反引号满屏、`-` 列表不成列表，
                               而最要命的是链接——`[#297](…/pull/297)` 整串裸露，
                               最该点开的东西点不了。夹三行与展开按钮一字未改：
                               .clip 挂在容器上，量的仍然是「夹住之后有没有被截掉」。 -->
                          <div
                            v-if="entry.say && entry.markdown"
                            class="ac-say ac-say-md"
                            :class="{ clip: !expandedText[entry.id] }"
                            :data-say-id="entry.id"
                            :data-testid="`ac-say-${entry.id}`"
                          >
                            <MarkdownRenderer :text="entry.say" />
                          </div>
                          <p
                            v-else-if="entry.say"
                            class="ac-say"
                            :class="{ clip: !expandedText[entry.id] }"
                            :data-say-id="entry.id"
                            :data-testid="`ac-say-${entry.id}`"
                          >{{ entry.say }}</p>
                          <button
                            v-if="entry.say && (clipOverflow[entry.id] || expandedText[entry.id])"
                            class="ac-more"
                            type="button"
                            :data-testid="`ac-expand-${entry.id}`"
                            @click="expandedText[entry.id] = !expandedText[entry.id]"
                          >
                            {{ expandedText[entry.id] ? t('actionCenter.flow.collapse') : t('actionCenter.flow.expand') }}
                          </button>
                          <!-- 🔴 报告被截断是一个**事实**，由界面用当前语言说。
                               此前 relay 把一句写给领队的中文说明拼在正文末尾，
                               英文界面的用户只会看到一段看不懂的字。 -->
                          <p
                            v-if="entry.truncatedTotal"
                            class="ac-truncated"
                            :data-testid="`ac-truncated-${entry.id}`"
                          >{{ t('actionCenter.flow.reportTruncated', {
                            shown: reportSummaryCap, total: entry.truncatedTotal,
                          }) }}</p>
                        </template>

                        <!-- 机读载荷折成附件：等宽、自己滚、不参与页面高度（[判据 C1]） -->
                        <div
                          v-if="entry.machine"
                          class="ac-att"
                          :class="{ open: expandedAttachment[entry.id] }"
                          :data-testid="`ac-attachment-${entry.id}`"
                        >
                          <button
                            class="ac-att-h"
                            type="button"
                            :data-testid="`ac-attachment-toggle-${entry.id}`"
                            @click="expandedAttachment[entry.id] = !expandedAttachment[entry.id]"
                          >
                            <span>{{ t('actionCenter.flow.attachment') }}</span>
                            <small>{{ payloadSizeLabel(entry.machine) }}</small>
                            <i>▸</i>
                          </button>
                          <pre v-if="expandedAttachment[entry.id]" class="ac-att-b">{{ entry.machine }}</pre>
                        </div>

                        <!-- 领队的步骤清单（[判据 C2]）：数据现成，此前从未展示。
                             一行里塞不下四件事：名字、这一步具体做什么、交给谁、到哪一步了。
                             名字与状态占第一行，正文与委派落第二行——八步看下来要分得出哪步是哪步。 -->
                        <div v-if="entry.steps.length" class="ac-steps" :data-testid="`ac-steps-${entry.id}`">
                          <div
                            v-for="step in entry.steps"
                            :key="step.mark + step.name"
                            class="ac-step"
                            :data-state="step.state"
                            :data-node="step.nodeId"
                          >
                            <span class="ac-step-n">{{ step.mark }}</span>
                            <div class="ac-step-body">
                              <!-- 一步三档信息，颜色分开、位置分开：
                                   名字最强、正文次之、「交给谁 · 已用多久」跟在名字这一行。
                                   此前元信息自己占一行浮在正文下面、还和正文同色，
                                   八步看下来是一片没有层次的灰字。 -->
                              <div
                                class="ac-step-head"
                                :class="{ tappable: step.hasMore }"
                                :data-testid="step.hasMore ? 'ac-step-toggle' : undefined"
                                @click="step.hasMore && toggleStep(step.nodeId)"
                              >
                                <!-- 类别只进悬停：它是给调度看的（对上机器设置里的「擅长 / 避免」），
                                     不是这一行的主线索。名字才是。 -->
                                <span
                                  class="ac-step-tx"
                                  :title="step.kind ? t('actionCenter.flow.stepKind', { kind: step.kind }) : undefined"
                                  :data-testid="step.kind ? 'ac-step-kind' : undefined"
                                >{{ step.name }}</span>
                                <!-- 展开记号：只在真有东西可看时出现。 -->
                                <i
                                  v-if="step.hasMore"
                                  class="ac-step-caret"
                                  :class="{ open: expandedSteps.has(step.nodeId) }"
                                  aria-hidden="true"
                                ></i>
                                <span class="ac-step-meta" data-testid="ac-step-meta">
                                  <span
                                    class="ac-step-tg"
                                    :class="{ planned: step.planned, live: step.live }"
                                    :title="step.fallbacks"
                                  >{{ step.target }}</span>
                                  <!-- 按什么跑：一眼看得到。
                                       它是成本与质量的直接判据，不该要点开才知道。 -->
                                  <small
                                    v-if="step.runCompact"
                                    class="ac-step-rc"
                                    data-testid="ac-step-runcompact"
                                  >{{ step.runCompact }}</small>
                                  <small
                                    v-if="step.live && elapsedText(step.startedAt)"
                                    class="ac-step-el"
                                  >{{ elapsedText(step.startedAt) }}</small>
                                  <!-- 上一次有动静：计时器只会变大，
                                       它跟「正在努力干活」长得一模一样；分得出死活的是这一条。 -->
                                  <small
                                    v-if="step.live && step.lastSign"
                                    class="ac-step-ls"
                                    data-testid="ac-step-lastsign"
                                    :title="t('actionCenter.flow.stepLastSignHint', { ago: step.lastSign })"
                                  >{{ t('actionCenter.flow.stepLastSign', { ago: step.lastSign }) }}</small>
                                </span>
                                <span class="ac-step-fl">
                                  <!-- 正在做的那一步要有活着的动静：一只小云鸢在飞。 -->
                                  <img
                                    v-if="step.live"
                                    class="ac-kite"
                                    src="/icons/kite-flying.svg"
                                    :alt="t('actionCenter.kiteAlt')"
                                    data-testid="ac-step-kite"
                                  >
                                  {{ step.stateLabel }}
                                </span>
                              </div>
                              <!-- 正文与那几行小字默认收起：六步各带两行交待，
                                   一屏就被计划吃掉大半。点标题行展开，内容一个字不少。 -->
                              <template v-if="expandedSteps.has(step.nodeId)">
                                <p v-if="step.detail" class="ac-step-dt">{{ step.detail }}</p>
                                <!-- 要求了但那台机器上的这一家做不到：如实说，不假装生效。 -->
                                <small v-if="step.unapplied" class="ac-step-un" data-testid="ac-step-unapplied">
                                  {{ step.unapplied }}
                                </small>
                              </template>
                              <!-- 🔴 出了问题那一行**不跟着收**：一步没做成而原因藏在折叠里，
                                   等于没说。 -->
                              <p v-if="step.failure" class="ac-step-fail" data-testid="ac-step-failure">
                                {{ step.failure }}
                              </p>
                              <!-- 🔴 这一步卡住时的出口就在这一行下面。
                                   它此前只挂在报告卡与「不属于任何步骤」的工单上：
                                   而卡住的那一步恰恰两样都不是——它在计划里，没有报告。
                                   2026-09-04：用户对着一个 20 分钟不动的
                                   「正在安排」，能点的只有「结束整场行动」。 -->
                              <div
                                v-if="step.order && (canRetry(step.order) || canCancel(step.order))"
                                class="ac-rowacts"
                                data-testid="ac-step-actions"
                              >
                                <button
                                  v-if="canRetry(step.order)"
                                  class="ac-lnk"
                                  type="button"
                                  data-testid="ac-step-retry"
                                  @click.stop="retry(step.order!)"
                                >{{ t('actionCenter.retry') }}</button>
                                <button
                                  v-if="canCancel(step.order)"
                                  class="ac-lnk danger"
                                  type="button"
                                  data-testid="ac-step-cancel"
                                  @click.stop="cancelOrder(step.order!)"
                                >{{ t('actionCenter.cancelStep') }}</button>
                              </div>
                            </div>
                          </div>
                        </div>

                        <div v-if="entry.diff.length" class="ac-diff" :data-testid="`ac-diff-${entry.id}`">
                          <span v-for="line in entry.diff" :key="line.text" :class="line.tone">{{ line.text }}</span>
                        </div>

                        <div v-if="entry.chips.length" class="ac-chips">
                          <span v-for="chip in entry.chips" :key="chip" class="ac-chip">{{ chip }}</span>
                        </div>

                        <p v-if="entry.note && entry.kind !== 'ask'" class="ac-note">{{ entry.note }}</p>
                      </div>

                      <!-- 🔴 [判据 C4] 领队这版安排旁边的「换个方式办」。
                           改的是这场行动**怎么执行**——指定机器与智能体、换工作目录、
                           重新拆一次；不是「这句话走哪条分支」。只挂在最新那一版上：
                           安排是被它替换的，改判自然作用在当前那一版。 -->
                      <div
                        v-if="entry.kind === 'plan' && canRearrange && entry.id === latestPlanEntryId"
                        class="ac-rowacts"
                      >
                        <button
                          class="ac-lnk"
                          type="button"
                          data-testid="ac-rearrange-open"
                          :aria-expanded="rearrangeOpen"
                          @click="toggleRearrange"
                        >{{ t('actionCenter.rearrange.open') }}</button>
                      </div>
                      <div
                        v-if="entry.kind === 'plan' && canRearrange && rearrangeOpen && entry.id === latestPlanEntryId"
                        class="ac-rearrange"
                        data-testid="ac-rearrange"
                      >
                        <!-- 当前实际目标常驻显示：改派生效与否要看得见，
                             不能只靠一个转瞬即逝的 toast。 -->
                        <p class="ac-rearrange-cur" data-testid="ac-rearrange-current">
                          {{ t('actionCenter.rearrange.current', { target: currentArrangementLabel }) }}
                        </p>
                        <label class="ac-rearrange-f">
                          <span>{{ t('actionCenter.rearrange.target') }}</span>
                          <KSelect v-model="rearrangeTarget" :options="rearrangeSelectOptions" testid="ac-rearrange-target" />
                        </label>
                        <label class="ac-rearrange-f">
                          <span>{{ t('actionCenter.rearrange.workspace') }}</span>
                          <input
                            v-model="rearrangeWorkspace"
                            type="text"
                            maxlength="4096"
                            data-testid="ac-rearrange-workspace"
                            :placeholder="t('actionCenter.rearrange.workspacePlaceholder')"
                          />
                        </label>
                        <p class="ac-note">{{ t('actionCenter.rearrange.hint') }}</p>
                        <div class="ac-rearrange-acts">
                          <button
                            class="ac-btn primary"
                            type="button"
                            data-testid="ac-rearrange-apply"
                            :disabled="rearrangeBusy"
                            @click="applyRearrange(false)"
                          >{{ t('actionCenter.rearrange.apply') }}</button>
                          <button
                            class="ac-btn"
                            type="button"
                            data-testid="ac-rearrange-replan"
                            :disabled="rearrangeBusy"
                            @click="applyRearrange(true)"
                          >{{ t('actionCenter.rearrange.replan') }}</button>
                        </div>
                      </div>

                      <!-- 执行体交回来的东西：看过程、进终端、认可、打回 -->
                      <div v-if="entry.kind === 'report' && entry.order" class="ac-rowacts">
                        <button
                          class="ac-lnk"
                          type="button"
                          data-testid="ac-open-turns"
                          @click="openTurns(entry.order, entry.order.objective)"
                        >{{ t('actionCenter.viewProcess') }}</button>
                        <!-- 只有真会话才有终端可进：无人值守那一步的 sessionId
                             是 `ux_` 执行标识，没有 PTY、没有录像，点进去只会是空。 -->
                        <button
                          v-if="hasTerminal(entry.order)"
                          class="ac-lnk"
                          type="button"
                          data-testid="ac-open-terminal"
                          @click="openReplay(entry.order.sessionId)"
                        >{{ t('actionCenter.flow.openTerminal') }}</button>
                        <!-- 🔴 这里曾经摆着「驳回时填写具体修改要求」输入框 +
                             高亮的「接受」+「驳回」。owner 2026-09-02 的原话：「为什么会有那个
                             输入框和确定驳回？用户一看以为需要自己干预？需要用户批准？理论上
                             不需要干预仅保留底部输入即可。」

                             它的真实语义一直是**抢答**（旧注释自己写着「拍板是抢答，不是唯一
                             出路」），领队本来就会在下一轮评估里裁决这份报告。可渲染条件只有
                             `state === 'reported'`——报告一落地按钮就在，而那句说明只在领队
                             已经开始评估时才出现、还是一行灰色小字。产品心里知道它可选，
                             界面上说的是「等你操作」。

                             行动是无人值守链路，用户点完就走；在中途摆一个 primary 按钮等于把
                             「不需要人」的那条路重新做成审批卡，那正是转向时弃掉的形态。
                             去掉不丢能力：底部那条「说点什么，这一轮结束时会带给领队」已经能表达
                             「这一步不合格、打回重做」，且语义更正——用户的话排队交给领队，
                             由领队裁决，人不占裁决位。 -->
                        <span
                          v-if="entry.order.state === 'reported' && leadEvaluating"
                          class="ac-note ac-rowacts-note"
                          data-testid="ac-report-lead-reviewing"
                        >{{ t('actionCenter.reportLeadReviewing') }}</span>
                        <button v-if="canRetry(entry.order)" class="ac-lnk" type="button" @click="retry(entry.order)">
                          {{ t('actionCenter.retry') }}
                        </button>
                        <button
                          v-if="canCancel(entry.order)"
                          class="ac-lnk danger"
                          type="button"
                          data-testid="ac-cancel-order"
                          @click="cancelOrder(entry.order)"
                        >{{ t('actionCenter.cancel') }}</button>
                      </div>
                    </div>
                  </div>
                </template>

                <!-- 这一刻正在做的事：一次性调用没有会话，机群树里看不到它。只给一个动作——停。 -->
                <template v-for="call in projectRunningCalls" :key="call.id">
                <div
                  class="ac-live"
                  :class="{ 'ac-live-has-steps': runningCallSteps(call).length > 1 }"
                  data-testid="ac-running-call"
                >
                  <!-- 正在发生 → 呼吸（动效只给这一件事与「需要你」，其余一律安静）。 -->
                  <i class="ac-axis-node" data-tier="live" aria-hidden="true"></i>
                  <img class="ac-kite" src="/icons/kite-flying.svg" :alt="t('actionCenter.kiteAlt')">
                  <span>{{ call.title || runningCallLabel(call) }}</span>
                  <!-- 🔴 领队最长跑三分钟，这三分钟里用户手上只有一行不动的字。
                       目标机报上来的这一句让那段时间不再是空白；没有进度时它整个不渲染。 -->
                  <em
                    v-if="runningCallProgress(call)"
                    class="ac-live-note"
                    data-testid="ac-running-call-note"
                  >{{ runningCallProgress(call) }}</em>
                  <small data-testid="ac-running-call-meta">{{ runningCallMeta(call) }}</small>
                  <button
                    class="ac-text-action"
                    type="button"
                    :disabled="stoppingCallId === call.id"
                    @click="stopRunningCall(call)"
                  >
                    {{ stoppingCallId === call.id ? t('actionCenter.runningCallStopping') : t('actionCenter.flow.stopCall') }}
                  </button>
                </div>
                <!-- 🔴 上面那一行只说「此刻」。领队一轮能跑十分钟，
                     这十分钟里它走过的步子要能往回滚——执行体一直有过程可看，
                     派活的领队此前反而没有。

                     🔴 它是 .ac-live 的**兄弟**，不是它的子元素：那一行是 nowrap 的 flex，
                     往里塞一个占满宽度的块会把主句整个挤没（2026-08-28 实拍如此）。
                     那一行上面就写着「该被挤的是可以省略的小字，不是说清这是谁在跑的主句」。 -->
                <details
                  v-if="runningCallSteps(call).length > 1"
                  class="ac-live-steps"
                  data-testid="ac-running-call-steps"
                >
                  <summary>
                    {{ t('actionCenter.flow.leadSteps', { n: runningCallSteps(call).length }) }}
                  </summary>
                  <ol>
                    <li
                      v-for="step in runningCallSteps(call)"
                      :key="step.key"
                      data-testid="ac-running-call-step"
                    >
                      <small>{{ step.at }}</small>
                      <span>{{ step.text }}</span>
                    </li>
                  </ol>
                </details>
                </template>
                <p v-if="stopCallError" class="ac-failure">{{ stopCallError }}</p>

                <div v-if="selectedProject.state === 'paused'" class="ac-sys" data-testid="ac-paused-note">
                  <span class="ac-axis-node" aria-hidden="true" data-tier="system"></span>
                  <span>{{ t('actionCenter.flow.pausedNote') }}</span>
                </div>
              </div>
            </div>

            <div class="ac-flowfoot">
              <button
                v-if="waitingOutside.below.length"
                class="ac-edge"
                type="button"
                data-testid="ac-waiting-below"
                @click="jumpToWaiting('down')"
              >{{ t('actionCenter.flow.waitingBelow', { n: waitingOutside.below.length }) }}</button>
              <!-- 上翻期间新消息不抢视线：只在这里贴一条数目，点了才过去。 -->
              <button
                v-if="unseenCount"
                class="ac-edge new"
                type="button"
                data-testid="ac-new-messages"
                @click="jumpToLatest"
              >{{ t('actionCenter.flow.newMessages', { n: unseenCount }) }}</button>
            </div>
          </div>

          <!-- ══ 说话的口子只有一个，这句话怎么走由状态决定（[判据 C6]）══ -->
          <footer class="ac-foot" :data-state="sayMode">
            <p v-if="sayMode === 'closed'" class="ac-closed" data-testid="ac-say-closed">
              {{ t('actionCenter.say.closed') }}
            </p>
            <template v-else>
              <!-- 排队中的那几句是输入框的一部分：贴在它上方，操作悬停才出。 -->
              <div
                v-if="pendingSayEntries.length"
                class="ac-pending"
                data-testid="ac-say-pending"
              >
                <span class="ac-pending-label">{{ t('actionCenter.say.pendingTitle') }}</span>
                <div
                  v-for="entry in pendingSayEntries"
                  :key="entry.seq"
                  class="ac-pending-row"
                  :data-testid="`ac-say-pending-${entry.seq}`"
                >
                  <template v-if="editingSeq === entry.seq">
                    <input
                      v-model="editingText"
                      class="ac-pending-input"
                      maxlength="4096"
                      :data-testid="`ac-say-pending-input-${entry.seq}`"
                      @keydown.enter.prevent="savePendingEdit(entry)"
                    />
                    <button
                      class="ac-text-action"
                      type="button"
                      :data-testid="`ac-say-pending-save-${entry.seq}`"
                      :disabled="pendingBusySeq !== null"
                      @click="savePendingEdit(entry)"
                    >{{ t('actionCenter.say.pendingSave') }}</button>
                    <button
                      class="ac-text-action"
                      type="button"
                      :data-testid="`ac-say-pending-cancel-${entry.seq}`"
                      @click="cancelEditPending"
                    >{{ t('actionCenter.say.pendingCancelEdit') }}</button>
                  </template>
                  <template v-else>
                    <span class="ac-pending-text">{{ entry.payload.text }}</span>
                    <span class="ac-pending-ops">
                      <button
                        class="ac-text-action"
                        type="button"
                        :data-testid="`ac-say-pending-edit-${entry.seq}`"
                        :disabled="pendingBusySeq !== null"
                        @click="startEditPending(entry)"
                      >{{ t('actionCenter.say.pendingEdit') }}</button>
                      <button
                        class="ac-text-action danger"
                        type="button"
                        :data-testid="`ac-say-pending-remove-${entry.seq}`"
                        :disabled="pendingBusySeq !== null"
                        @click="withdrawPending(entry)"
                      >{{ t('actionCenter.say.pendingRemove') }}</button>
                    </span>
                  </template>
                </div>
              </div>

              <div v-if="noLead" class="ac-composer ac-composer-nolead" data-testid="ac-say-nolead">
                <button
                  v-if="sayMode === 'running' || sayMode === 'wait'"
                  class="ac-btn danger"
                  type="button"
                  data-testid="ac-say-stop"
                  :disabled="projectMutating"
                  @click="mutateProjectState('cancelled')"
                >{{ t('actionCenter.stopAction') }}</button>
              </div>
              <div v-else class="ac-composer" data-testid="ac-say-composer">
                <textarea
                  v-model="sayText"
                  rows="1"
                  maxlength="4096"
                  data-testid="ac-say-input"
                  :placeholder="sayPlaceholder"
                  @keydown="onSayKeydown"
                ></textarea>

                <!-- 在跑且没打字：主位是终止。那时候用户要的动作只有一个。 -->
                <button
                  v-if="stopIsPrimary"
                  class="ac-btn danger"
                  type="button"
                  data-testid="ac-say-stop"
                  :disabled="projectMutating"
                  @click="mutateProjectState('cancelled')"
                >{{ t('actionCenter.stopAction') }}</button>

                <!-- 在跑且打了字：发送 ▾ 两档，终止退到旁边。 -->
                <template v-else>
                  <button
                    v-if="sayMode === 'running'"
                    class="ac-lnk danger ac-say-stop-aside"
                    type="button"
                    data-testid="ac-say-stop-aside"
                    :disabled="projectMutating"
                    @click="mutateProjectState('cancelled')"
                  >{{ t('actionCenter.stopAction') }}</button>
                  <span class="ac-send" :class="{ split: sendHasChoices }">
                    <button
                      class="ac-btn primary"
                      type="button"
                      data-testid="ac-say-send"
                      :disabled="saying"
                      @click="say()"
                    >{{ saying ? t('actionCenter.say.sending') : t('actionCenter.say.send') }}</button>
                    <button
                      v-if="sendHasChoices"
                      class="ac-btn primary ac-send-more"
                      type="button"
                      data-testid="ac-say-send-more"
                      :aria-label="t('actionCenter.say.sendOptions')"
                      :aria-expanded="sendMenuOpen"
                      :disabled="saying"
                      @click="sendMenuOpen = !sendMenuOpen"
                    >▾</button>
                    <div
                      v-if="sendHasChoices && sendMenuOpen"
                      class="ac-send-menu"
                      data-testid="ac-say-send-menu"
                    >
                      <button type="button" data-testid="ac-say-send-queued" @click="say()">
                        <b>{{ t('actionCenter.say.sendQueued') }}</b>
                        <small>{{ t('actionCenter.say.sendQueuedNote') }}</small>
                      </button>
                      <button
                        type="button"
                        data-testid="ac-say-send-now"
                        @click="say({ interrupt: true })"
                      >
                        <b>{{ t('actionCenter.say.sendNow') }}</b>
                        <small>{{ t('actionCenter.say.sendNowNote') }}</small>
                      </button>
                    </div>
                  </span>
                </template>
              </div>
            </template>
            <p class="ac-foot-hint">
              <span>{{ sayHint }}</span>
              <button
                v-if="sayMode === 'paused'"
                class="ac-text-action"
                type="button"
                data-testid="ac-resume-inline"
                :disabled="projectMutating"
                @click="mutateProjectState('running')"
              >{{ t('actionCenter.say.resume') }}</button>
            </p>
          </footer>
        </template>
      </section>

      <!-- ══ 右：编排细节。真终端只从时间线的具体步骤进入完整会话。 ══ -->
      <aside v-show="detailsPanelOpen" class="ac-details-panel" :class="{ open: detailsPanelOpen }" data-testid="ac-details-panel">
        <div v-if="detail && selectedProject" class="ac-drawer" data-testid="ac-details">
          <p class="ac-drawer-label">{{ t('actionCenter.details') }}</p>

          <section class="ac-dr" :class="{ open: openDrawers.action }">
            <button class="ac-dr-h" type="button" data-testid="ac-drawer-action" @click="toggleDrawer('action')">
              <i>▸</i>{{ t('actionCenter.detailsAction') }}
            </button>
            <div v-if="openDrawers.action" class="ac-dr-b">
              <p class="ac-kv">
                <b>{{ t('actionCenter.lead') }}</b>
                <!-- 其它产品直接委托来的行动没有领队：如实说，不留空也不报错。 -->
                <span v-if="!noLead && selectedProject.orchestratorProfileSnapshot">{{ machineName(selectedProject.orchestratorProfileSnapshot.machineId) }} · {{ selectedProject.orchestratorProfileSnapshot.agent }}</span>
                <span v-else data-testid="ac-lead-none">{{ t('actionCenter.leadNone') }}</span>
              </p>
              <p class="ac-kv">
                <b>{{ t('actionCenter.parallelLimit') }}</b>
                <span>{{ selectedProject.limitsSnapshot.maxParallelWorkers }}</span>
              </p>
              <p class="ac-kv">
                <b>{{ t('actionCenter.maxAttempts') }}</b>
                <span>{{ selectedProject.limitsSnapshot.maxAttemptsPerWorkOrder }}</span>
              </p>
              <button
                v-if="selectedProject.orchestratorSessionId"
                class="ac-text-action"
                type="button"
                data-testid="ac-lead-session"
                @click="openReplay(selectedProject.orchestratorSessionId)"
              >{{ t('actionCenter.openLeadSession') }}</button>
              <!-- 数据截至：推送不可达时如实说明这份数据是什么时候的。 -->
              <p v-if="dataAsOfLabel" class="ac-note" data-testid="ac-data-as-of">{{ dataAsOfLabel }}</p>
              <!-- 两个动作的后果在按下**之前**说清楚：暂停不杀在跑的、停止会全清。 -->
              <p v-if="sayMode !== 'closed'" class="ac-note" data-testid="ac-consequence">
                {{ sayMode === 'paused' ? t('actionCenter.consequencePaused') : t('actionCenter.consequenceActive') }}
              </p>
            </div>
          </section>

          <section class="ac-dr" :class="{ open: openDrawers.plan }">
            <button class="ac-dr-h" type="button" data-testid="ac-drawer-plan" @click="toggleDrawer('plan')">
              <i>▸</i>{{ t('actionCenter.planTitle') }}
              <span v-if="planProgress && planProgress.total > 0" class="ac-dr-v" data-testid="ac-plan-progress">
                {{ t('actionCenter.planProgress', { done: planProgress.done, total: planProgress.total }) }}
              </span>
              <span v-else class="ac-dr-v">{{ t('actionCenter.taskCount', { n: detail.workOrders.length }) }}</span>
            </button>
            <div v-if="openDrawers.plan" class="ac-dr-b">
              <p v-if="planBatches.length === 0 && unplannedRows.length === 0" class="ac-muted">
                {{ t('actionCenter.noWorkOrders') }}
              </p>
              <template v-for="batch in planBatches" :key="`batch-${batch.index}`">
                <!-- 批次头只在这一批**真的能同时做**时才有话说。
                     全串行的计划里每批一项，「第 3 批 1 项」说的就是「第 3 步」——
                     一句重复的话占掉一半的行。序号已经在每一行的左边了。 -->
                <p v-if="batch.rows.length > 1" class="ac-batch-head">
                  {{ t('actionCenter.batchLabel', { n: batch.index }) }}
                  <small>{{ t('actionCenter.itemCount', { n: batch.rows.length }) }}</small>
                </p>
                <!-- 这里是**索引**，不是详情页：一步一行，只有名字与状态。
                     此前每一步都把整段正文、验收清单、依赖、目标、尝试次数全铺出来，
                     六步下来一屏放不下一步——用户的原话是「根本没法看」。
                     这一步具体做什么、交给谁、跑到哪，主区的步骤卡已经在讲。 -->
                <button
                  v-for="row in batch.rows"
                  :key="row.node!.id"
                  class="ac-node-line"
                  type="button"
                  data-testid="ac-node-line"
                  :data-state="row.node!.state"
                  @click="focusPlanStep(row.node!.id)"
                >
                  <span class="ac-node-line-n">{{ stepMark(stepNumberOf(row.node!.id) - 1) }}</span>
                  <span class="ac-node-line-tx">{{ nodeLabel(row.node!) }}</span>
                  <span class="ac-tag state" :data-state="row.node!.state">
                    {{ nodeStateText(row.node!) }}
                  </span>
                </button>
              </template>

              <!-- 不属于任何计划节点的：委托任务与本版之前的历史行动。能做的事一件不少。 -->
              <template v-if="unplannedRows.length">
                <p class="ac-batch-head">
                  {{ t('actionCenter.unplannedLabel') }}
                  <small>{{ t('actionCenter.itemCount', { n: unplannedRows.length }) }}</small>
                </p>
                <article v-for="row in unplannedRows" :key="row.order!.id" class="ac-node">
                  <header>
                    <strong>{{ row.order!.objective }}</strong>
                    <span class="ac-tag state" :data-state="row.order!.state">
                      {{ orderStateLabel(row.order!.state) }}
                    </span>
                  </header>
                  <p class="ac-note">
                    {{ t('actionCenter.runningOn', {
                      machine: machineName(row.order!.targetMachine),
                      agent: row.order!.targetAgent,
                    }) }}
                    · {{ t('actionCenter.attempt', {
                      current: row.order!.attempt,
                      max: selectedProject.limitsSnapshot.maxAttemptsPerWorkOrder,
                    }) }}
                  </p>
                  <p
                    v-if="workspaceOriginLabel(row.order)"
                    class="ac-note"
                    data-testid="ac-workspace-origin"
                  >
                    {{ workspaceOriginLabel(row.order) }}
                  </p>
                  <p v-if="detail.queuePositions[row.order!.id]" class="ac-note">
                    {{ t('actionCenter.queuePosition', { n: detail.queuePositions[row.order!.id] }) }}
                  </p>
                  <p v-if="row.order!.resourcePlan?.taskKind" class="ac-note">
                    {{ t('actionCenter.taskKind', { kind: taskKindLabel(row.order!.resourcePlan!.taskKind!) }) }}
                  </p>
                  <p v-if="row.order!.resourcePlan?.gitRef" class="ac-note">
                    {{ t('actionCenter.gitRef', { ref: row.order!.resourcePlan!.gitRef! }) }}
                  </p>
                  <div class="ac-rowacts">
                    <button class="ac-lnk" type="button" @click="openTurns(row.order!, row.order!.objective)">
                      {{ t('actionCenter.viewProcess') }}
                    </button>
                    <button
                      v-if="hasTerminal(row.order!)"
                      class="ac-lnk"
                      type="button"
                      data-testid="ac-step-open-terminal"
                      @click="openReplay(row.order!.sessionId)"
                    >
                      {{ t('actionCenter.flow.openTerminal') }}
                    </button>
                    <button v-if="canRetry(row.order!)" class="ac-lnk" type="button" @click="retry(row.order!)">
                      {{ t('actionCenter.retry') }}
                    </button>
                    <button
                      v-if="canCancel(row.order!)"
                      class="ac-lnk danger"
                      type="button"
                      data-testid="ac-cancel-order"
                      @click="cancelOrder(row.order!)"
                    >{{ t('actionCenter.cancel') }}</button>
                  </div>
                </article>
              </template>
            </div>
          </section>

          <section class="ac-dr" :class="{ open: openDrawers.agents }">
            <button class="ac-dr-h" type="button" data-testid="ac-drawer-agents" @click="toggleDrawer('agents')">
              <i>▸</i>{{ t('actionCenter.availableAgents') }}
              <span class="ac-dr-v">{{ t('actionCenter.itemCount', { n: resources?.targets.length ?? 0 }) }}</span>
            </button>
            <div v-if="openDrawers.agents" class="ac-dr-b" data-testid="ac-agent-status">
              <p v-if="resourceLoading" class="ac-muted">{{ t('actionCenter.loadingAgentStatus') }}</p>
              <p v-else-if="resourceError" class="ac-muted">{{ t('actionCenter.agentStatusUnavailable') }}</p>
              <p v-else-if="!resources?.targets.length" class="ac-muted">{{ t('actionCenter.noAuthorizedAgents') }}</p>
              <p
                v-for="target in resources?.targets ?? []"
                :key="`${target.machineId}:${target.agent}`"
                class="ac-kv"
                :class="{ denied: !!target.reason }"
              >
                <b>{{ machineName(target.machineId) }} · {{ target.agent }}</b>
                <span>{{ targetSlotLabel(target) }}</span>
                <small>{{ targetStatusLabel(target) }}</small>
                <small
                  v-if="targetOtherRunning(target) > 0"
                >{{ t('actionCenter.targetOtherRunning', { n: targetOtherRunning(target) }) }}</small>
                <small v-if="targetQuotaAsOf(target)" data-testid="ac-quota-as-of">{{ targetQuotaAsOf(target) }}</small>
              </p>
              <p
                v-if="!resourceLoading && !resourceError && otherRunningTotal > 0"
                class="ac-note"
                data-testid="ac-other-running-note"
              >{{ t('actionCenter.otherRunningNote', { n: otherRunningTotal }) }}</p>
            </div>
          </section>

          <section v-if="leadInvocationRows.length" class="ac-dr" :class="{ open: openDrawers.lead }">
            <button class="ac-dr-h" type="button" data-testid="ac-drawer-lead" @click="toggleDrawer('lead')">
              <i>▸</i>{{ t('actionCenter.leadCalls') }}
              <span class="ac-dr-v">{{ t('actionCenter.leadCallCount', { n: leadInvocationRows.length }) }}</span>
            </button>
            <div v-if="openDrawers.lead" class="ac-dr-b" data-testid="ac-lead-invocations">
              <p v-for="row in leadInvocationRows" :key="row.invocation.seq" class="ac-kv">
                <b>{{ t('actionCenter.leadCallNth', { n: row.invocation.seq }) }}</b>
                <span>{{ leadPurposeLabel(row.invocation.purpose) }}</span>
                <small v-if="row.nodeLabels.length">
                  {{ t('actionCenter.leadCallNodes', { items: joinForLocale(row.nodeLabels) }) }}
                </small>
                <small v-else>{{ t('actionCenter.leadCallPlanning') }}</small>
                <small v-if="row.invocation.outcome !== 'ok'" class="ac-failure">
                  {{ t('actionCenter.leadCallFailed') }}
                </small>
              </p>
            </div>
          </section>

          <section class="ac-dr" :class="{ open: openDrawers.quota }">
            <button class="ac-dr-h" type="button" data-testid="ac-drawer-quota" @click="toggleDrawer('quota')">
              <i>▸</i>{{ t('actionCenter.detailsQuota') }}
            </button>
            <div v-if="openDrawers.quota" class="ac-dr-b">
              <p v-if="!resources" class="ac-muted">{{ t('actionCenter.loadingResources') }}</p>
              <template v-else>
                <p class="ac-kv">
                  <b>{{ t('actionCenter.accountUsage') }}</b>
                  <span>{{ accountUsageText(resources.accountRunning, resources.accountConcurrent, resources.accountUnlimited) }}</span>
                </p>
                <p class="ac-kv">
                  <b>{{ t('actionCenter.projectUsage') }}</b>
                  <span>{{ resources.projectRunning }} / {{ resources.projectConcurrent }}</span>
                </p>
                <p v-if="resources.exclusiveResources.length" class="ac-kv">
                  <b>{{ t('actionCenter.exclusiveConflicts') }}</b>
                  <span>{{ t('actionCenter.conflictCount', { n: resources.exclusiveResources.length }) }}</span>
                </p>
                <p class="ac-kv">
                  <b>{{ t('actionCenter.updatedAt') }}</b>
                  <span>{{ dateTime(resources.capturedAt) }}</span>
                </p>
              </template>
            </div>
          </section>
        </div>
      </aside>
      </div>
      </section>
    </div>


    <ConfirmDialog
      :open="pendingConfirmation !== null"
      :title="confirmationCopy.title"
      :message="confirmationCopy.message"
      :confirm-label="confirmationCopy.confirmLabel"
      :busy="confirmationBusy"
      danger
      @cancel="cancelPendingConfirmation"
      @confirm="confirmPendingAction"
    />

    <!-- 「它当时在干什么」。只读：真要接管，它有自己的会话入口。 -->
    <div
      v-if="turnsPanel"
      class="ac-modal-backdrop"
      role="presentation"
      data-testid="ac-turns-panel"
      @click.self="closeTurns"
    >
      <section class="ac-modal ac-turns" role="dialog" aria-modal="true" :aria-label="t('actionCenter.viewProcess')">
        <header>
          <strong>{{ t('actionCenter.processTitle', { title: turnsPanel.title }) }}</strong>
          <button type="button" :aria-label="t('common.close')" @click="closeTurns">×</button>
        </header>
        <p v-if="turnsPanel.attempt > 1" class="ac-muted ac-note">
          {{ t('actionCenter.processAttempt', { n: turnsPanel.attempt }) }}
        </p>
        <p class="ac-muted ac-note">{{ t('actionCenter.processReadOnly') }}</p>
        <p v-if="turnsPanel.loading" class="ac-muted">{{ t('actionCenter.processLoading') }}</p>
        <p v-else-if="turnsPanel.error" class="ac-error">{{ turnsPanel.error }}</p>
        <p v-else-if="turnsPanel.turns.length === 0" class="ac-muted">{{ t('actionCenter.processEmpty') }}</p>
        <ol v-else class="ac-turn-list">
          <li v-for="turn in turnsPanel.turns" :key="turn.seq" class="ac-turn">
            <template v-if="turn.overflow">
              <p class="ac-muted">{{ t('actionCenter.processOverflow') }}</p>
            </template>
            <template v-else>
              <div class="ac-turn-head">
                <strong>{{ t('actionCenter.processRound', { n: turn.seq }) }}</strong>
                <span v-if="turn.agent" class="ac-muted">{{ turn.agent }}</span>
              </div>
              <p class="ac-turn-text">{{ turn.text }}</p>
              <p v-if="turn.truncated" class="ac-muted">{{ t('actionCenter.processTruncated') }}</p>
            </template>
          </li>
        </ol>
      </section>
    </div>

    <div v-if="replay" class="ac-modal-backdrop" role="presentation" @click.self="replay = null">
      <section class="ac-modal" role="dialog" aria-modal="true" :aria-label="t('actionCenter.replay')">
        <header>
          <strong>{{ t('actionCenter.replayTitle', { session: replay.sessionId }) }}</strong>
          <button type="button" :aria-label="t('common.close')" @click="replay = null">×</button>
        </header>
        <p v-if="replay.error" class="ac-error">{{ replay.error }}</p>
        <pre v-else>{{ JSON.stringify(replay.events, null, 2) }}</pre>
      </section>
    </div>
  </main>
</template>

<style scoped>
/* 配色纪律：**一个字面色都不发明**。需要的角色若还没有 token，去产品那份里取原值补齐。
   分清「作填充」与「作文字」：同一色相在暗色下两种角色走向相反（填充保持原值，文字要提亮）。
   牵丝金只给「等人」，而且是克制的金——卡本体走 paper-2 + gold-line 描边，
   大面积铺 gold-wash 不是这套系统的用法。 */
.ac-page {
  display: flex;
  flex-direction: column;
  /* 首帧兜底：顶栏与状态横幅的高度会随内容变化，CSS 里写不出那个差值。
     挂载后由 useFitViewportHeight 实测校正——它写的是行内高度，会覆盖这一行。 */
  height: var(--kite-fit-h);
  min-height: 420px;
  padding: 12px clamp(12px, 2vw, 24px) 14px;
  overflow: hidden;
  background: var(--paper);
}
.ac-grid {
  /* 两段：左栏 222px 与产品 .shell 的左栏同宽，右栏是主区。
     「选中一场」时右栏内部再分 1fr | 316px（时间线 + 工作面）。 */
  display: grid;
  grid-template-columns: 222px minmax(0, 1fr);
  gap: 12px;
  flex: 1 1 auto;
  min-height: 0;
}
.ac-main { display: flex; min-width: 0; min-height: 0; }
.ac-conversation-list-toggle { display: none; }
.ac-stage {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px;
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
}
.ac-stage.details-open { grid-template-columns: minmax(0, 1fr) minmax(272px, 316px); }

/* ── 左：行动列表 ── */
.ac-list {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  overflow: hidden;
  padding: 10px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
}
/* 新建行动是入口，不是发布型 CTA：沿用 Kite 的 wash + soft border，拒绝突兀实心蓝。 */
.ac-new {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  flex: none;
  width: 100%;
  min-height: 34px;
  margin-bottom: 10px;
  border: 1px solid var(--azure-soft);
  border-radius: 9px;
  padding: 6px 10px;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font: inherit;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
}
.ac-new:hover { border-color: var(--azure); background: var(--paper-3); color: var(--azure-strong); }
.ac-new-plus { font-size: 15px; font-weight: 400; line-height: 1; }
.ac-list-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.ac-list-notice { display: flex; align-items: flex-start; gap: 6px; margin: 0 0 8px; padding: 6px 8px; border-radius: 8px; background: var(--paper-2); color: var(--ink-soft); font-size: 12px; text-wrap: pretty; }
.ac-list-notice span { flex: 1 1 auto; min-width: 0; }
.ac-list-notice button { flex: none; border: 0; background: none; color: var(--ink-faint); cursor: pointer; }
.ac-hist-more { flex: 0 0 auto; min-height: 32px; } /* 空闲等待取下一页时也占住页脚那一行，列表尾部不跳动 */
.ac-group {
  margin: 12px 2px 6px;
  color: var(--ink-faint);
  font-size: 11px;
  font-weight: 600;
  letter-spacing: .1em;
}
.ac-group:first-of-type { margin-top: 0; }
/* 行 = 可点的整块 + 一个终止按钮。终止不参与行的点击区，否则一不小心就停掉一场行动。 */
.ac-item-row { position: relative; display: flex; align-items: stretch; margin-bottom: 4px; }
.ac-task-row { flex-direction: column; }
.ac-terminal-empty { margin: auto; padding: 16px; color: var(--ink-2); }
.ac-task-row :deep(.tt-rows) { margin: 2px 0 4px 10px; }
.ac-item {
  position: relative;
  display: block;
  flex: 1 1 auto;
  min-width: 0;
  padding: 8px 9px;
  border: 1px solid transparent;
  border-radius: 9px;
  background: none;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.ac-item-row:hover .ac-item { background: var(--paper-3); }
.ac-item.on { border-color: var(--azure-soft); background: var(--azure-wash); }
.ac-item-row.on:hover .ac-item { background: var(--azure-wash); }
/* 代号行动 = 卡片（用户 v4 定 A 方案；v5 去掉左侧竖条）。三种状态只改同一层的颜色，不叠第二道边框：
   平时浅一级底色 + 细边框 + 轻投影；悬停只加深底色；选中把边框和底色换成蓝；历史去掉投影。
   等你决定不另加装饰，靠行首的状态点和第二行「n 个等你」的金色文字表达。 */
.ac-task-row[data-kind="codename"] .ac-item {
  border-color: var(--line);
  background: var(--paper-2);
  box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .08);
}
.ac-task-row[data-kind="codename"].past:not(.on) .ac-item { box-shadow: none; }
.ac-item-row.ac-task-row[data-kind="codename"]:hover .ac-item { background: var(--paper-3); }
.ac-task-row[data-kind="codename"] .ac-item.on,
.ac-item-row.ac-task-row[data-kind="codename"].on:hover .ac-item { border-color: var(--azure-soft); background: var(--azure-wash); }
:root[data-theme='dark'] .ac-task-row[data-kind="codename"] .ac-item { box-shadow: 0 1px 0 rgba(255, 255, 255, .03) inset, 0 1px 3px rgba(0, 0, 0, .35); }
/* 卡片第二行要给「n 路」留位置，时间挪到第一行末尾。 */
.ac-item-time { flex: none; margin-left: auto; padding-left: 6px; color: var(--ink-faint); font-size: 11.5px; font-weight: 400; white-space: nowrap; }
.ac-item-row.past:not(.on) .ac-item-name .ac-item-time { color: var(--ink-faint); }
/* 成员数：叠起的小圆点（最多三颗）+「n 路」，靠第二行最右。 */
.ac-crew { flex: none; display: inline-flex; align-items: center; margin-left: auto; padding-left: 6px; color: var(--ink-2); }
.ac-crew i { width: 9px; height: 9px; border-radius: 50%; background: var(--azure-soft); box-shadow: 0 0 0 1.5px var(--paper-2); }
.ac-crew i + i { margin-left: -3px; }
.ac-crew i:nth-child(2) { background: color-mix(in srgb, var(--teal) 55%, var(--paper-2)); }
.ac-crew i:nth-child(3) { background: color-mix(in srgb, var(--ink-faint) 60%, var(--paper-2)); }
.ac-item-row:hover .ac-crew i { box-shadow: 0 0 0 1.5px var(--paper-3); }
.ac-item.on .ac-crew i { box-shadow: 0 0 0 1.5px var(--azure-wash); }
.ac-crew b { margin-left: 4px; font-weight: 500; white-space: nowrap; }
.ac-item-name {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  color: var(--ink);
  font-size: 13px;
  font-weight: 600;
}
/* 「历史」里的条目整体置灰：已经过去的事退到背景里，扫一眼「当前」就知道手上还有几件。
   选中时恢复正常对比度，读历史详情不费眼。失败的那一档状态字仍保留它的色相，否则失败会被灰色吞掉。 */
.ac-item-row.past:not(.on) .ac-item-name,
.ac-item-row.past:not(.on) .ac-item-name b { color: var(--ink-faint); }
.ac-item-row.past:not(.on) .ac-item-state:not([data-state="failed"]) { color: var(--ink-faint); }
.ac-item-row.past:not(.on) .ac-dot:not([data-state="failed"]) { border-color: var(--ink-faint); }
.ac-item-name b {
  min-width: 0;
  overflow: hidden;
  font-weight: inherit;
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* 一个点讲三件事。牵丝金只作「等人」的信号。 */
.ac-dot {
  position: relative;
  flex: none;
  box-sizing: border-box;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--azure);
}
.ac-dot[data-state="running"] { animation: ac-breathe 1.6s ease-in-out infinite; }
/* 类型图标 + 压角的状态点（会话 / 行动）：与终端、群聊卡片同一种行首。 */
.ac-kind { position: relative; flex: none; width: 14px; height: 14px; }
.ac-kind .wb-ico { width: 14px; height: 14px; color: var(--ink-2); }
.ac-kind .ac-dot { position: absolute; right: -3px; bottom: -3px; width: 7px; height: 7px; box-shadow: 0 0 0 1.5px var(--paper-2); }
.ac-kind .ac-dot[data-state="waiting"]::after { inset: -3px; }
.ac-item-row:hover .ac-kind .ac-dot, .ac-item.on .ac-kind .ac-dot { box-shadow: 0 0 0 1.5px var(--paper-3); }
.ac-kind .ac-dot[data-state="done"], .ac-kind .ac-dot[data-state="failed"], .ac-kind .ac-dot[data-state="cancelled"] { background: var(--paper-2); }
/* 行动卡片第二行：达成进度（一格一条达成条件，达成的填满）。 */
.ac-task-row .ac-item-meta, .ac-task-row .ac-item-sub, .ac-task-row .ac-item-src { padding-left: 21px; }
.ac-progress { display: flex; align-items: center; gap: 6px; margin-top: 4px; padding-left: 21px; font-size: 12px; color: var(--ink-2); }
.ac-progress-bar { display: inline-flex; gap: 2px; }
.ac-progress-bar i { width: 8px; height: 4px; border-radius: 2px; background: var(--line-2); }
.ac-progress-bar i.met { background: var(--teal); }
.ac-dot[data-state="idle"] { background: var(--ink-faint); }
.ac-dot[data-state="waiting"] { background: var(--gold); }
/* 扩散环：只给「需要你」这一档，其余一律安静。 */
.ac-dot[data-state="waiting"]::after {
  content: "";
  position: absolute;
  inset: -3px;
  border: 1px solid var(--gold);
  border-radius: 50%;
  animation: ac-ring 2.6s ease-out infinite;
}
/* 🔴 三种终态各自一个空心圆，差别在**边框的墨色**：
   办成了的最实、自己叫停的最淡、没办成的偏朱。没有一种是填充色块。 */
.ac-dot[data-state="done"] { border: 1.5px solid var(--ink-2); background: none; }
.ac-dot[data-state="failed"] { border: 1.5px solid var(--verm-ink); background: none; }
.ac-dot[data-state="cancelled"] { border: 1.5px solid var(--ink-faint); background: none; }
/* 已暂停 / 还没开工：颜色仍是「没结束」，但什么都没在发生，所以不呼吸。 */
.ac-dot.still { animation: none; }
@keyframes ac-breathe { 0%, 100% { opacity: 1; } 50% { opacity: .45; } }
@keyframes ac-ring {
  0% { opacity: .55; transform: scale(1); }
  70% { opacity: 0; transform: scale(2.1); }
  100% { opacity: 0; transform: scale(2.1); }
}
/* 🔴 kite.css 的全局降级规则只关 transition，不关 animation：这两个动画必须自己关掉。
   而且**选择器权重要跟上**：光写 `.ac-dot{animation:none}` 压不住 `.ac-dot[data-state="running"]`
   那条（0,2,0 > 0,1,0），减少动态偏好下呼吸照转——实渲当场抓到过一次。 */
@media (prefers-reduced-motion: reduce) {
  .ac-dot,
  .ac-dot[data-state="running"],
  .ac-dot[data-state="waiting"]::after { animation: none; }
}
.ac-item-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 2px 6px;
  margin-top: 3px;
  padding-left: 15px;
  color: var(--ink-faint);
  font-size: 11.5px;
}
.ac-item-meta small { margin-left: auto; flex: none; white-space: nowrap; }
/* 「草稿」小标：这个会话里另一个对话输入框里还有没发出的话。不截断、不变色；后面紧跟成员数时两个一起靠右。 */
.ac-draft { flex: none; display: inline-flex; align-items: center; gap: 3px; margin-left: auto; font-size: 12px; color: var(--ink-2); white-space: nowrap; }
.ac-draft .wb-ico { width: 11px; height: 11px; }
.ac-draft + .ac-crew { margin-left: 0; }
/* 状态文字与成员数各占一行、都不折：英文的「Waiting for you」「2 members」比中文长，
   并排放不下时成员数整体掉到下一行靠右，而不是把状态文字挤成两行或把成员数缩写。 */
.ac-item-meta .ac-item-state { min-width: 0; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 没有领队：不放输入框，只留终止，靠右。 */
.ac-composer.ac-composer-nolead { justify-content: flex-end; min-height: 0; border: 0; padding: 0; background: none; }
.ac-composer.ac-composer-nolead:empty { display: none; }
/* 委托来源：紧挨状态行下面一行，与它同缩进、同字号，超长省略。 */
.ac-item-src {
  display: block;
  margin-top: 2px;
  padding-left: 15px;
  color: var(--ink-2);
  font-size: 11.5px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
/* 🔴 四种状态在这一列里分得出来，而且克制。
 *
 * 基准是这一行原本的 var(--ink-faint)。四档**没有一个比它更淡**——「克制」不能变成
 * 「更看不清」，所以走的是「比基准更实」或「换一次色相」，不是降对比度：
 *
 *   已取消 = 基准那个灰       自己叫停的，本来就不需要被看见
 *   已完成 = 更实的墨         办成了的那一种，有分量但不上色
 *   失败   = 朝墨色收一档的朱   不是警报红：它是一件已经过去的事，不是正在响的警铃
 *
 * 🔴 失败与进行中那两档为什么不是干净的 --verm-ink / --teal-ink：视觉门实测，深色下
 * --verm-ink 对背景只有 5.06、亮色下 --teal-ink 只有 2.89，而基准那个灰分别是 5.51 与
 * 2.92——「克制」变成了「更看不清」，正是 AC-4 要挡的东西。往 --ink 收一档之后两态都朝
 * 「更实」走（亮态更深、暗态更亮），对比度上去了，饱和度反而降了，两件事一起满足。
 *   进行中 = 朝墨色收一档的蓝   这一列里唯一还在动的，可以稍显眼
 *   等你回复 = 金             与左边那个金点呼应（它本来就有扩散环，文字跟上而已）
 *
 * 颜色全走主题变量，亮暗两态各有一份；不做彩色标签、不加动画、不用高饱和色块。 */
.ac-item-state[data-state="cancelled"] { color: var(--ink-faint); }
.ac-item-state[data-state="done"] { color: var(--ink-2); }
.ac-item-state[data-state="failed"] { color: color-mix(in oklab, var(--verm-ink) 74%, var(--ink)); }
.ac-item-state[data-state="running"] { color: color-mix(in oklab, var(--azure-ink) 80%, var(--ink)); }
.ac-item-state[data-state="waiting"] { color: var(--gold-ink); }
.ac-item-stop {
  position: absolute;
  top: 6px;
  right: 6px;
  padding: 2px 7px;
  border: 1px solid var(--line);
  border-radius: 6px;
  background: var(--paper);
  color: var(--ink-2);
  font: inherit;
  font-size: 11.5px;
  line-height: 1.4;
  white-space: nowrap;
  cursor: pointer;
  /* 常驻位置、只变透明度：用 display 切换会让行宽在鼠标经过时跳一下。 */
  opacity: 0;
  transition: opacity .15s ease, color .15s ease, border-color .15s ease;
}
.ac-item-row:hover .ac-item-stop,
.ac-item-row.on .ac-item-stop,
.ac-item-stop:focus-visible { opacity: 1; }
.ac-item-stop:hover:not(:disabled) { border-color: var(--vermilion); color: var(--verm-ink); }
/* 选中行常驻这颗操作：名字给它让出位置，不被压住。悬停露出时它有底色，盖住名字末尾也读得出。 */
.ac-item-row.stoppable.on .ac-item-name { padding-right: 64px; }
.ac-item-stop:disabled { cursor: default; }
/* 列表筛选与小字（来源筛选、电脑筛选条、轻量行动的「电脑 · 智能体」）。 */
.ac-filter-sub { display: flex; align-items: center; gap: 8px; flex: none; margin: 0 2px 8px; min-width: 0; font-size: 11.5px; color: var(--ink-2); }
.ac-filter-machine { display: flex; align-items: center; justify-content: space-between; gap: 6px; flex: none; margin: 0 2px 8px; padding: 3px 4px 3px 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper-2); color: var(--ink-2); font-size: 11.5px; min-width: 0; }
.ac-filter-machine span { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ac-filter-machine button { flex: none; width: 20px; height: 20px; padding: 0; border: 0; border-radius: 5px; background: none; color: var(--ink-faint); font: inherit; font-size: 14px; line-height: 1; cursor: pointer; }
.ac-filter-machine button:hover { color: var(--ink); background: color-mix(in srgb, var(--ink) 8%, transparent); }
.ac-filter-source { flex: 1 1 auto; min-width: 0; max-width: 100%; }
.ac-filter-source :deep(.ksel-btn) { width: 100%; height: 24px; padding: 0 8px; font-size: 11.5px; }
.ac-task-line { position: relative; min-width: 0; }
.ac-task-line > .ac-item { display: block; width: 100%; box-sizing: border-box; }
.ac-item-sub { display: block; margin-top: 2px; padding-left: 15px; color: var(--ink-faint); font-size: 11.5px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.ac-hist-older { display: flex; flex-direction: column; align-items: flex-start; gap: 3px; padding: 8px 4px 4px; }
.ac-hist-older small { color: var(--ink-faint); font-size: 11px; }
.ac-aside-foot {
  display: flex;
  align-items: flex-end;
  gap: 6px;
  flex: none;
  margin-top: 8px;
  padding-top: 8px;
  border-top: 1px solid var(--line-2);
}
/* 刷新收成图标按钮：这一格现在只有它，不再需要为两条标签抢宽度做省略号安排。 */
.ac-refresh {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  /* 触屏够得着：图标 14px，可点区域按 28×28 给。 */
  width: 28px;
  height: 28px;
  margin-left: auto;
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 0;
  background: none;
  color: var(--ink-2);
  cursor: pointer;
}
.ac-refresh:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.ac-refresh:disabled { opacity: .55; cursor: default; }

/* ── 右栏未选中态：输入框是唯一重心，标题与示例只负责解释它 ── */
.ac-none { margin: 18vh auto 0; max-width: 360px; text-align: center; }
.ac-none-t { margin: 0 0 6px; font-size: 16px; font-weight: 600; color: var(--ink); }
.ac-none-s { margin: 0 0 16px; font-size: 13px; line-height: 1.6; color: var(--ink-2); }
.ac-compose-host {
  display: flex;
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
}
.ac-compose {
  display: flex;
  flex-direction: column;
  align-items: center;
  flex: 1 1 auto;
  min-width: 0;
  overflow-y: auto;
  padding: clamp(44px, 10vh, 92px) clamp(16px, 3vw, 32px) 24px;
}
.ac-compose-in {
  display: flex;
  flex-direction: column;
  gap: 18px;
  width: 100%;
  max-width: 760px;
}
.ac-compose-head {
  display: flex;
  flex-direction: column;
  gap: 6px;
  text-align: center;
}
.ac-compose-in h1 {
  margin: 0;
  color: var(--ink);
  font-size: 18px;
  font-weight: 600;
}
.ac-compose-sub {
  margin: 0;
  color: var(--ink-2);
  font-size: 13.5px;
}
.ac-compose-box {
  display: grid;
  border: 1px solid var(--line);
  border-radius: 12px;
  /* 比页底浅一档：层次由这一处深浅差建立，外层不需要再来一个框。 */
  background: var(--paper-2);
  transition: border-color .15s ease, box-shadow .15s ease;
}
.ac-compose-box:focus-within {
  border-color: var(--azure-soft);
  box-shadow: 0 0 0 2px var(--azure-ghost);
}
.ac-compose-box textarea {
  box-sizing: border-box;
  width: 100%;
  min-height: 96px;
  max-height: 220px;
  border: 0;
  padding: 16px 17px 10px;
  background: transparent;
  color: var(--ink);
  font: inherit;
  font-size: 14.5px;
  line-height: 1.6;
  /* 高度跟内容走（growComposeInput），不要原生 resize 手柄。 */
  resize: none;
}
.ac-compose-box textarea:focus-visible { outline: 0; }
.ac-compose-eg {
  display: grid;
  grid-template-columns: auto minmax(0, 1fr) auto;
  align-items: center;
  gap: 8px;
  min-width: 0;
  min-height: 36px;
  margin: 0 14px;
  border-top: 1px solid var(--line-2);
  color: var(--ink-faint);
  font-size: 12px;
}
.ac-compose-eg-label { color: var(--ink-faint); }
/* 贴上来的图：缩略图一排，能看清是哪张、能删掉。 */
.ac-compose-shots {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin: 0 14px 10px;
}
.ac-compose-shot { position: relative; width: 84px; height: 60px; }
.ac-compose-shot img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  border: 1px solid var(--line-2);
  border-radius: 6px;
  background: var(--paper-2);
}
.ac-compose-shot-x {
  position: absolute;
  top: -6px;
  right: -6px;
  width: 18px;
  height: 18px;
  padding: 0;
  border: 1px solid var(--line-2);
  border-radius: 50%;
  background: var(--paper);
  color: var(--ink-faint);
  font-size: 12px;
  line-height: 1;
  cursor: pointer;
}
.ac-compose-shot-x:hover { color: var(--ink); }
.ac-compose-shot-err {
  margin: 0 14px 8px;
  color: var(--danger, #d24);
  font-size: 12px;
}
/* 行动里回看那几张图：与新建时同一种缩略图，点开看原图。 */
.ac-msg-shots { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 8px; }
.ac-msg-shot {
  width: 96px;
  height: 68px;
  border: 1px solid var(--line-2);
  border-radius: 6px;
  overflow: hidden;
  background: var(--paper-2);
}
.ac-msg-shot img { width: 100%; height: 100%; object-fit: cover; display: block; }
.ac-compose-eg-item,
.ac-compose-eg-next {
  min-width: 0;
  border: 0;
  padding: 3px 0;
  background: none;
  color: var(--ink-2);
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.ac-compose-eg-item {
  overflow: hidden;
  color: var(--azure-ink);
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ac-compose-eg-next { color: var(--ink-faint); white-space: nowrap; }
.ac-compose-eg-item:hover,
.ac-compose-eg-next:hover { color: var(--azure-strong); }
.ac-compose-acts {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px 11px 14px;
}
.ac-compose-hint {
  min-width: 0;
  overflow: hidden;
  color: var(--ink-faint);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ac-compose-send {
  flex: none;
  margin-left: auto;
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 5px 14px;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font: inherit;
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
}
.ac-compose-send:hover:not(:disabled) { border-color: var(--azure); background: var(--paper-3); color: var(--azure-strong); }
/* 空文本时是「还不能发」，不是「坏了」：压透明度，不换成灰底。 */
.ac-compose-send:disabled { opacity: .5; cursor: default; }

/* ── 中：一条流 + 一个输入框 ── */
.ac-conv {
  display: flex;
  flex-direction: column;
  min-width: 0;
  overflow: hidden;
  border: 0;
  background: transparent;
}
.ac-conv-head {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  flex: none;
  padding: 4px 4px 10px;
  border-bottom: 1px solid var(--line-2);
}
.ac-conv-head h1 {
  min-width: 0;
  margin: 0;
  overflow: hidden;
  font-size: 16px;
  font-weight: 600;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ac-conv-ops { display: flex; flex-wrap: wrap; gap: 6px; margin-left: auto; }
.ac-tag {
  flex: none;
  border: 1px solid var(--line);
  border-radius: 20px;
  padding: 2px 9px;
  color: var(--ink-2);
  font-size: 11.5px;
  white-space: nowrap;
}
.ac-tag.src { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
.ac-tag.state { background: var(--paper-3); font-weight: 600; }
.ac-tag.state.wait { border-color: var(--gold-line); color: var(--gold-ink); background: var(--paper-2); }
.ac-tag.state[data-state="running"],
.ac-tag.state[data-state="accepted"],
.ac-tag.state[data-state="done"],
.ac-tag.state[data-state="completed"] { color: var(--teal-ink); background: var(--teal-wash); }
.ac-tag.state[data-state="failed"],
.ac-tag.state[data-state="cancelled"],
.ac-tag.state[data-state="blocked"] { color: var(--verm-ink); background: var(--verm-wash); }
/* 等你回复的徽标可点（[判据 C7]）：外形与标签一致，只多一个手型与悬停反馈。 */
.ac-tag-jump { font-family: inherit; line-height: inherit; cursor: pointer; }
.ac-tag-jump:hover { border-color: var(--gold); color: var(--gold-ink); }

/* ══ 时间线：一条贯穿的竖轴 + 四档节点══════════════════
   贴边提示与「N 条新消息」贴在流的**外面**：节点会随内容滚走，这两条不会。 */
.ac-flowwrap { position: relative; display: flex; flex: 1 1 auto; min-width: 0; min-height: 0; }
/* 滚动只发生在流内：页面本身不滚（[判据 C3 / 视觉门]）。
   🔴 scrollbar-gutter 就地声明，不往 kite.css 那份名单里塞——那份只列它自己承担滚动的视口，
   组件自有 scrollport 归组件（kite.css:166-173 的注释写明了为什么）。 */
.ac-flow {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
  overflow-y: auto;
  padding: 16px 18px 6px;
  scrollbar-gutter: stable;
}
/* 轴列 22px（线 2px + 两侧留白）+ 12px 与正文的间距 = 34px 让位。 */
/* 时间线在宽屏上居中。
 *
 * 消息本身封顶 860px（长行读不下去），而主区能宽到 1100+：不居中的话内容全挤在左边、
 * 右边空一大片，整页看起来是歪的。窄屏时这个上限自然不生效，照旧满宽。
 * 894 = 860 消息 + 34 轴槽，让轴与消息作为一个整体居中。 */
.ac-flow-in {
  position: relative;
  max-width: calc(860px + var(--ac-gutter, 34px));
  margin: 0 auto;
  padding-left: var(--ac-gutter, 34px);
}
/* 空态没有轴，也就不该被轴列推着偏一格。 */
.ac-flow-in > .ac-empty { margin-left: calc(var(--ac-gutter, 34px) * -1); }
/* 🔴 整像素竖轴：left 是整数、宽 2px，**不用 translateX(-50%)**——半像素位会被抗锯齿
   劈成两条半强度的线，肉眼即消失（原型上实测：x=68.5 时线完全不可见）。
   --ac-axis-nudge 由 syncAxisPixel() 量出来补掉祖先带来的小数（`clamp(…,2vw,…)` 内边距）。 */
.ac-axis {
  position: absolute;
  top: 3px;
  bottom: 4px;
  left: calc(10px + var(--ac-axis-nudge, 0px));
  width: 2px;
  border-radius: 1px;
  /* 🔴 轴线色不用 --line：那是给卡片描边设计的，压在最暗的 --paper 上对比不足。
     用 --ink-faint 的低透明度调制，与 --scrollbar-rgb 同一手法，不引入新色相。 */
  background: color-mix(in srgb, var(--ink-faint) 38%, transparent);
}
/* 一行不超过约 42 个中文字：再宽读起来要回扫，叙事就散了 */
.ac-msg, .ac-sys, .ac-live { max-width: 860px; }
.ac-msg { position: relative; display: flex; align-items: flex-start; margin-bottom: 18px; }
.ac-bd { flex: 1; min-width: 0; }
.ac-hd {
  position: relative;
  display: flex;
  align-items: baseline;
  gap: 8px;
  margin-bottom: 5px;
  color: var(--ink-faint);
  font-size: 12px;
}

/* ── 轴上的点：四档 ──
   你说过的话 / 等你回复 11px（加重、可点），判断结论与汇报 7px，派单等系统条 5px。
   圆心 x 恒等于轴心（10px 线宽 2px → 轴心 11px），圆心 y 由 top:50% 落在所在那行的中线上。 */
.ac-axis-node {
  position: absolute;
  top: 50%;
  left: calc(11px + var(--ac-axis-nudge, 0px) - var(--ac-gutter, 34px) - var(--ac-node-d) / 2);
  box-sizing: border-box;
  width: var(--ac-node-d);
  height: var(--ac-node-d);
  margin: 0;
  border: 0;
  border-radius: 50%;
  padding: 0;
  background: var(--ink-faint);
  transform: translateY(-50%);
  --ac-node-d: 7px;
}
.ac-axis-node[data-tier="system"] { --ac-node-d: 5px; }
.ac-axis-node[data-tier="result"] { --ac-node-d: 7px; }
/* 已了结的提问：仍是你参与过的地方，所以同样加重、可点；但用中性墨色，不再像「还在进行」。 */
.ac-axis-node[data-tier="answered"] {
  --ac-node-d: 11px;
  background: var(--ink-faint);
  box-shadow: 0 0 0 3px var(--paper-2), 0 0 0 4px color-mix(in srgb, var(--ink-faint) 36%, transparent);
  cursor: pointer;
  transition: transform .15s ease, box-shadow .15s ease;
}
.ac-axis-node[data-tier="live"] { --ac-node-d: 7px; background: var(--teal); }
/* 用户参与过的两档加重：11px 实心 + 一圈外圈（外圈用纸色垫开，轴线不会从点里穿出来）。 */
.ac-axis-node[data-tier="you"],
.ac-axis-node[data-tier="waiting"] {
  --ac-node-d: 11px;
  cursor: pointer;
  transition: transform .15s ease, box-shadow .15s ease;
}
.ac-axis-node[data-tier="you"] {
  background: var(--azure);
  box-shadow: 0 0 0 3px var(--paper-2), 0 0 0 4px color-mix(in srgb, var(--azure) 32%, transparent);
}
/* 牵丝金只给「等人」这一档。 */
.ac-axis-node[data-tier="waiting"] {
  background: var(--gold);
  box-shadow: 0 0 0 3px var(--paper-2), 0 0 0 4px color-mix(in srgb, var(--gold) 42%, transparent);
}
/* 正在发生 → 呼吸；需要你 → 扩散环。两个 keyframes 与左栏状态点同一份，不另造第二套。 */
.ac-axis-node[data-tier="live"] { animation: ac-breathe 1.6s ease-in-out infinite; }
.ac-axis-node[data-tier="waiting"]::after {
  content: "";
  position: absolute;
  inset: -3px;
  border: 1px solid var(--gold);
  border-radius: 50%;
  animation: ac-ring 2.6s ease-out infinite;
}
button.ac-axis-node:hover { transform: translateY(-50%) scale(1.38); }
button.ac-axis-node:active { transform: translateY(-50%) scale(1.06); }
button.ac-axis-node:focus-visible { outline: 2px solid var(--azure-ghost); outline-offset: 3px; }

/* 新消息进场：淡入 + 上移 7px。只给真的新到的那几条，打开一场行动时铺下来的那一批不放。 */
@keyframes ac-enter { from { opacity: 0; transform: translateY(7px); } to { opacity: 1; transform: none; } }
.ac-msg.fresh, .ac-sys.fresh { animation: ac-enter .28s ease-out 1; }
/* 点击跳转的落点闪一圈：只滚不闪的话，长流里人不知道停在了哪条。 */
@keyframes ac-flash {
  0% { box-shadow: 0 0 0 4px color-mix(in srgb, var(--azure) 34%, transparent); }
  100% { box-shadow: 0 0 0 4px transparent; }
}
.ac-msg.flash .ac-bd, .ac-sys.flash { border-radius: 10px; animation: ac-flash 1.5s ease-out 1; }

/* 🔴 kite.css 的全局降级规则只关 transition、不关 animation：这里每一个动画都要自己关掉，
   而且选择器权重必须压得住上面那几条带属性选择器的规则（0,2,0 / 0,2,1）。 */
@media (prefers-reduced-motion: reduce) {
  .ac-flow .ac-axis-node,
  .ac-flow .ac-axis-node[data-tier="live"],
  .ac-flow .ac-axis-node[data-tier="waiting"],
  .ac-flow .ac-axis-node[data-tier="waiting"]::after,
  .ac-flow .ac-msg.fresh,
  .ac-flow .ac-sys.fresh,
  .ac-flow .ac-msg.flash .ac-bd,
  .ac-flow .ac-sys.flash { animation: none; }
  /* 落点仍要看得出来：动画停了，就给一圈静态的高亮，别让跳转变成什么都没发生。 */
  .ac-flow .ac-msg.flash .ac-bd,
  .ac-flow .ac-sys.flash {
    box-shadow: 0 0 0 4px color-mix(in srgb, var(--azure) 34%, transparent);
  }
}

/* ── 贴边提示与「N 条新消息」：浮在流上，不随内容滚走 ── */
.ac-edge {
  z-index: 1;
  border: 1px solid var(--line);
  border-radius: 20px;
  padding: 5px 13px;
  background: var(--paper-2);
  box-shadow: 0 2px 10px rgba(var(--shadow-rgb), .12);
  color: var(--ink-2);
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
}
.ac-edge:hover { border-color: var(--azure-soft); color: var(--azure-ink); }
.ac-edge.new { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
/* 居中用 flex 而不是 translateX(-50%)：半像素位在这里只是文字发虚，但同一页里没必要留两套做法。 */
.ac-flowhead, .ac-flowfoot {
  position: absolute;
  right: 0;
  left: 0;
  z-index: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  pointer-events: none;
}
.ac-flowhead { top: 8px; }
.ac-flowfoot { bottom: 8px; }
.ac-flowhead > *, .ac-flowfoot > * { pointer-events: auto; }
.ac-hd b { color: var(--ink); font-size: 13px; font-weight: 600; }
.ac-hd-time { margin-left: auto; font-size: 11.5px; }
/* 单条消息高度上限 = 视口的一半，超出的部分自己滚。一条消息撑不爆一屏。 */
.ac-content { max-height: 50dvh; overflow-y: auto; }
/* 提问内容置于轻量卡片内，头部单独显示。 */
.ac-msg.lead .ac-content,
.ac-msg.worker .ac-content,
.ac-msg.app .ac-content {
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 10px 12px;
  background: var(--paper-2);
}
.ac-msg.app .ac-content {
  border-color: color-mix(in srgb, var(--azure-soft) 48%, var(--line));
  background: var(--azure-wash);
}
.ac-msg[data-kind="ask"] .ac-content { border-color: var(--gold-line); }
.ac-say {
  margin: 0;
  color: var(--ink);
  font-size: 13.5px;
  line-height: 1.65;
  overflow-wrap: anywhere;
  white-space: pre-wrap;
}
/* :not(.clip) 是必须的：`display:inline-block` 会盖掉 .clip 的 -webkit-box，
   于是自己说的那条长消息一个字都不折，正是这一版要消灭的「一条消息撑爆一屏」。 */
.ac-msg.me .ac-say:not(.clip) {
  display: inline-block;
}
.ac-msg.me .ac-say {
  border-radius: 9px;
  padding: 8px 11px;
  background: var(--azure-wash);
}
.ac-say.clip {
  display: -webkit-box;
  overflow: hidden;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 3;
  line-clamp: 3;
}
/* Markdown 正文。
   .ac-say 的 `white-space: pre-wrap` 对渲染好的 HTML 是有害的：块级元素之间的换行会
   被当成可见空白，段与段之间凭空多出空行。渲染结果自己有段落语义，交给它。 */
.ac-say-md {
  white-space: normal;
}
/* 链接要看得出是链接、点得动——这正是这一条要修的东西。 */
.ac-say-md :deep(a) {
  color: var(--azure-ink);
  text-decoration: underline;
}
/* 长链接与长路径不许把这一栏撑破。 */
.ac-say-md :deep(pre),
.ac-say-md :deep(table) {
  max-width: 100%;
  overflow-x: auto;
}
/* 报告被截断时那一行小字：说事实，不抢正文。 */
.ac-truncated {
  margin: 6px 0 0;
  color: var(--ink-2);
  font-size: 12px;
}
.ac-more {
  border: 0;
  padding: 4px 0 0;
  background: none;
  color: var(--azure-ink);
  font: inherit;
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
}
.ac-more:hover { text-decoration: underline; }
.ac-note { margin: 6px 0 0; color: var(--ink-faint); font-size: 12px; line-height: 1.55; overflow-wrap: anywhere; }

/* 机读载荷折成附件：等宽、自己滚、不参与页面高度 */
.ac-att { margin-top: 8px; overflow: hidden; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); }
.ac-att-h {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  min-height: 34px;
  border: 0;
  padding: 7px 10px;
  background: none;
  color: var(--ink-2);
  font: inherit;
  font-size: 12.5px;
  text-align: left;
  cursor: pointer;
}
.ac-att-h small { margin-left: auto; color: var(--ink-faint); font-size: 11.5px; }
.ac-att-h i { color: var(--ink-faint); font-size: 10px; font-style: normal; transition: transform .15s; }
.ac-att.open .ac-att-h i { transform: rotate(90deg); }
.ac-att-b {
  max-height: 180px;
  margin: 0;
  overflow: auto;
  border-top: 1px solid var(--line);
  padding: 9px 10px;
  color: var(--ink-2);
  font: 11.5px/1.6 var(--mono);
  white-space: pre-wrap;
  word-break: break-all;
}

/* 领队的步骤清单 */
.ac-steps { margin-top: 10px; overflow: hidden; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.ac-step {
  display: flex;
  align-items: flex-start;
  gap: 9px;
  border-top: 1px solid var(--line-2);
  padding: 9px 11px;
  font-size: 13px;
}
.ac-step:first-child { border-top: 0; }
.ac-step-n { flex: none; width: 18px; padding-top: 1px; color: var(--ink-faint); font-size: 11.5px; font-variant-numeric: tabular-nums; }
.ac-step-body { flex: 1; min-width: 0; }
/* 标题行：名字 → 元信息 → 状态。窄屏元信息先折行，名字与状态永不被挤掉。 */
.ac-step-head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 9px; }
/* 第一档，最强：这一步叫什么。 */
.ac-step-tx {
  min-width: 0;
  flex: 1 1 auto;
  overflow: hidden;
  color: var(--ink);
  text-overflow: ellipsis;
  white-space: nowrap;
  font-weight: 600;
}
/* 第三档，元信息：交给谁、已用多久。跟着名字走，不再自己占一行浮在正文下面。 */
.ac-step-meta {
  display: inline-flex;
  align-items: baseline;
  flex: 0 1 auto;
  gap: 6px;
  min-width: 0;
  overflow: hidden;
}
/* 这一步具体做什么：名字之外的正文。两行封顶——它是说明，不是正文位。 */
.ac-step-dt {
  display: -webkit-box;
  overflow: hidden;
  margin: 3px 0 0;
  color: var(--ink-faint);
  font-size: 12px;
  line-height: 1.55;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
  overflow-wrap: anywhere;
}
/* 有东西可展开的标题行才可点。 */
.ac-step-head.tappable { cursor: pointer; }
.ac-step-head.tappable:hover .ac-step-tx { color: var(--azure-ink); }
.ac-step-caret {
  flex: none;
  width: 0;
  height: 0;
  margin-left: -3px;
  border-top: 4px solid transparent;
  border-bottom: 4px solid transparent;
  border-left: 5px solid var(--ink-faint);
  transition: transform .14s ease;
}
.ac-step-caret.open { transform: rotate(90deg); }
/* 交给谁。已经派出去的是机器标识（等宽好认），还没派的是一句中文，不该用等宽。
   颜色比正文重一档（--ink-2 而不是 --ink-faint）：它是这一行的第二线索，不是脚注。 */
.ac-step-tg {
  display: inline-block;
  overflow: hidden;
  color: var(--ink-2);
  font: 11.5px var(--mono);
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* 正在做的那一步：元信息跟着那只飞着的云鸢一起亮起来——「进行中」与「未开始」
   要在一眼之内分得开。 */
.ac-step-tg.live { color: var(--azure-ink); font-weight: 600; }
.ac-step-tg.live + .ac-step-el { color: var(--azure-ink); }
/* 按什么跑 / 哪一项没生效：跟在委派说明后面，同一档字号。 */
/* 按什么跑：跟在「交给谁」后面、同一行。
   它是成本与质量的直接判据，此前收在展开区里，用户得点开才知道这一步用了什么模型。
   比「已用多久」更淡一档：那个是这一刻的状态，这个是它按什么在跑。 */
.ac-step-rc {
  color: var(--ink-faint);
  font-size: 11.5px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  max-width: 16ch;
}
/* 上一次有动静：与「已用多久」并列，但更淡——
   它是判活的旁证，不是主状态。 */
.ac-step-ls {
  color: var(--ink-faint);
  font-size: 11.5px;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.ac-step-un { display: inline-block; margin-top: 4px; margin-left: 8px; color: var(--gold-ink); font-size: 11.5px; }
.ac-step-fail { margin: 4px 0 0; color: var(--verm-ink); font-size: 11.5px; line-height: 1.55; overflow-wrap: anywhere; }
.ac-step-tg.planned { font-family: inherit; }
.ac-step-el { color: var(--ink-2); font-size: 11.5px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.ac-step-fl {
  display: inline-flex;
  flex: none;
  align-items: center;
  gap: 4px;
  margin-left: auto;
  border-radius: 20px;
  padding: 1px 8px;
  color: var(--ink-faint);
  background: var(--paper-3);
  font-size: 11.5px;
  font-weight: 600;
}
.ac-step[data-state="done"] .ac-step-fl { color: var(--teal-ink); background: var(--teal-wash); }
.ac-step[data-state="done"] .ac-step-tx { color: var(--ink-2); }
.ac-step[data-state="running"] .ac-step-fl,
.ac-step[data-state="dispatching"] .ac-step-fl { color: var(--azure-ink); background: var(--azure-wash); }
.ac-step[data-state="failed"] .ac-step-fl { color: var(--verm-ink); background: var(--verm-wash); }
/* 已交回、等验收：没有进程在跑，不描成「正在做」那一色，也不带省略号。 */
.ac-step[data-state="reported"] .ac-step-fl { color: var(--gold-ink); background: var(--paper-3); }
/* 正在做的那一步：说到一半的省略号。
   此前一份在跑的计划与一份没开始的计划长得一模一样——只有词不同，没有一点动静。 */
.ac-step[data-state="running"] .ac-step-fl::after,
.ac-step[data-state="dispatching"] .ac-step-fl::after {
  content: "…";
  animation: ac-breathe 1.7s ease-in-out infinite;
}

/* 小云鸢：进行中的那一只，轻轻在飞。动效只给「正在发生」，其余一律安静。 */
.ac-kite {
  flex: none;
  width: 13px;
  height: 13px;
  animation: ac-kite-fly 2.8s ease-in-out infinite;
}
.ac-live .ac-kite { width: 14px; height: 14px; }
@keyframes ac-kite-fly {
  0%, 100% { transform: translateY(0) rotate(-7deg); }
  50% { transform: translateY(-2.5px) rotate(7deg); }
}
@media (prefers-reduced-motion: reduce) {
  .ac-kite { animation: none; }
  .ac-step[data-state="running"] .ac-step-fl::after,
  .ac-step[data-state="dispatching"] .ac-step-fl::after { animation: none; }
}

/* 计划改版：看得出这一版与上一版差在哪 */
.ac-diff { margin-top: 9px; font-size: 12.5px; line-height: 1.85; }
.ac-diff span { display: block; position: relative; padding-left: 16px; color: var(--ink-2); overflow-wrap: anywhere; }
.ac-diff span::before { position: absolute; left: 0; font-family: var(--mono); font-weight: 700; }
.ac-diff .add::before { content: "+"; color: var(--teal-ink); }
.ac-diff .del::before { content: "−"; color: var(--verm-ink); }
.ac-diff .mod::before { content: "~"; color: var(--gold-ink); }

.ac-chips { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
.ac-chip {
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 3px 8px;
  background: var(--paper);
  color: var(--ink-2);
  font: 11.5px var(--mono);
  overflow-wrap: anywhere;
}
.ac-rowacts { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; margin-top: 9px; }
/* 「领队正在看」自成一行：它是这一排动作的前提，不该挤在按钮中间。 */
.ac-rowacts .ac-rowacts-note { flex: 1 0 100%; margin: 0; }
/* 「换个方式办」展开面（[判据 C4]）：贴着领队那版安排，不另开弹窗。 */
.ac-rearrange {
  margin-top: 8px;
  padding: 10px 12px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper);
  display: grid;
  gap: 8px;
}
.ac-rearrange-f { display: grid; gap: 4px; font-size: 12px; color: var(--ink-dim); }
.ac-rearrange-f :deep(.ksel-btn) { height: 30px; min-height: 30px; padding: 0 8px; font-size: 13px; }
.ac-rearrange-f input {
  height: 30px;
  box-sizing: border-box;
  max-width: 100%;
  min-width: 0;
  padding: 0 8px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper-2);
  color: var(--ink);
  font: inherit;
  font-size: 13px;
}
.ac-wait-blockers {
  margin: 4px 0 0;
  padding-left: 16px;
  list-style: disc;
  font-size: 11px;
  color: var(--ink-faint);
}
.ac-wait-blockers li { line-height: 1.5; }
.ac-rearrange-cur { margin: 0; font-size: 12px; color: var(--ink-2); }
.ac-rearrange-acts { display: flex; flex-wrap: wrap; gap: 8px; }
.ac-reason {
  flex: 1 1 180px;
  min-width: 0;
  height: 30px;
  box-sizing: border-box;
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 4px 8px;
  background: var(--paper);
  color: var(--ink);
  font: inherit;
  font-size: 12.5px;
}

/* 系统条：细、不抢戏；轴上的点由 .ac-axis-node 就地绝对定位，不参与这一行的排版 */
.ac-sys {
  position: relative;
  display: flex;
  align-items: baseline;
  gap: 8px;
  margin: 0 0 16px;
  color: var(--ink-faint);
  font-size: 12.5px;
  line-height: 1.6;
}
/* 系统条可能折行：点对齐**第一行**的中线（12.5px × 1.6 = 20px 行高），不是整块的中线。 */
.ac-sys .ac-axis-node { top: 10px; }
.ac-sys > span { overflow-wrap: anywhere; }
.ac-sys.warn { color: var(--gold-ink); }
.ac-sys small { color: var(--ink-faint); }
.ac-sys .ac-wait-entry { flex: none; align-self: center; }

.ac-live {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 14px;
  color: var(--ink-2);
  font-size: 12.5px;
}
.ac-live small { color: var(--ink-faint); font-variant-numeric: tabular-nums; white-space: nowrap; }
/* 🔴 主句与计时都不换行：这一行的内容（命令原文、agent 说的话）长度不由我们决定，
   而 flex 默认会先挤压主句——实拍里「领队正在安排下一步」被挤成了三行竖排。
   该被挤的是那句可以省略的小字，不是说清「这是谁在跑」的主句。 */
.ac-live > span { flex: 0 0 auto; white-space: nowrap; }
/* 领队此刻在做什么：次要文字、不抢主句，长了就省略——它是一行小字，不是一段正文。 */
.ac-live-note {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  color: var(--ink-faint);
  font-style: normal;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 领队走过的步子。默认收着——那一行说的是「此刻」，
   要回看的人才展开。整段自己滚，不把外面的时间线撑长。

   🔴 它是 .ac-live 的兄弟而不是子元素：那一行是 nowrap 的 flex，
   塞一个占满宽度的块进去会把主句挤没。这里靠左缩进与那一行的正文对齐。 */
.ac-live-steps {
  min-width: 0;
  margin: -8px 0 14px 26px;
}

/* 底下挂着过程流时，那一行自己不再留底边距——两段之间只留 details 的那一点。 */
.ac-live-has-steps { margin-bottom: 6px; }

.ac-live-steps > summary {
  color: var(--ink-faint);
  cursor: pointer;
  font-size: 12px;
  list-style: none;
}

.ac-live-steps > summary::-webkit-details-marker {
  display: none;
}

.ac-live-steps > summary::before {
  content: '▸ ';
}

.ac-live-steps[open] > summary::before {
  content: '▾ ';
}

.ac-live-steps > ol {
  max-height: 220px;
  margin: 6px 0 0;
  padding: 0 0 0 4px;
  overflow-y: auto;
  list-style: none;
}

.ac-live-steps li {
  display: flex;
  gap: 8px;
  align-items: baseline;
  padding: 2px 0;
  color: var(--ink-faint);
  font-size: 12px;
  line-height: 1.5;
}

.ac-live-steps li > small {
  flex: 0 0 auto;
  font-variant-numeric: tabular-nums;
  opacity: 0.75;
}

.ac-live-steps li > span {
  min-width: 0;
  overflow-wrap: anywhere;
}
.ac-live .ac-text-action { margin-left: auto; }

/* 等你回复的金色已经由轴点与消息表面表达；这里不再制造第二层卡片。 */
.ac-ask { min-width: 0; }
.ac-msg[data-kind="ask"]:has(.ac-ask.done) .ac-content { border-color: var(--line); }
.ac-ask-q { margin: 0; color: var(--ink); font-size: 13.5px; line-height: 1.6; overflow-wrap: anywhere; }
/* 这行只是操作说明，不是「需要你」：按设计语言，牵丝金只给等人那一类，这里用次要文字。 */
.ac-ask-tip { margin: 10px 0 0; color: var(--ink-faint); font-size: 12px; line-height: 1.5; }
.ac-ask-done { margin: 9px 0 0; color: var(--teal-ink); font-size: 12.5px; font-weight: 600; overflow-wrap: anywhere; }
.ac-ask-void { margin: 9px 0 0; color: var(--ink-faint); font-size: 12.5px; }
.ac-undelivered { margin: 8px 0 0; color: var(--verm-ink); font-size: 12.5px; line-height: 1.6; }
.ac-undelivered .ac-text-action { margin-left: 6px; }

/* ── 输入区：能不能说话，由这场行动此刻的状态决定 ── */
/* 底部那一栏跟着时间线一起居中，否则输入框会比上面的消息宽出一截。 */
.ac-foot {
  flex: none;
  width: 100%;
  max-width: calc(860px + var(--ac-gutter, 34px));
  margin: 0 auto;
  padding: 10px 0 0;
  background: transparent;
}
.ac-composer {
  display: flex;
  align-items: flex-end;
  gap: 8px;
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 8px 9px;
  background: var(--paper-2);
  transition: border-color .15s ease, box-shadow .15s ease;
}
.ac-composer:focus-within { border-color: var(--azure-soft); box-shadow: 0 0 0 2px var(--azure-ghost); }
.ac-composer textarea {
  flex: 1;
  min-width: 0;
  max-height: 120px;
  box-sizing: border-box;
  border: 0;
  padding: 5px 6px;
  background: transparent;
  color: var(--ink);
  font: inherit;
  font-size: 13.5px;
  resize: none;
}
.ac-composer textarea:focus-visible { outline: 0; }

/* 发送 ▾：两档只在「在跑且打了字」时出现，其余时候就是一个发送按钮。 */
.ac-send { position: relative; display: inline-flex; flex: none; }
.ac-send.split .ac-btn.primary:not(.ac-send-more) {
  border-top-right-radius: 0;
  border-bottom-right-radius: 0;
}
.ac-send-more {
  margin-left: -1px;
  padding-inline: 8px;
  border-top-left-radius: 0;
  border-bottom-left-radius: 0;
}
.ac-send-menu {
  position: absolute;
  right: 0;
  bottom: calc(100% + 6px);
  z-index: 4;
  display: flex;
  flex-direction: column;
  min-width: 268px;
  max-width: min(360px, 72vw);
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 11px;
  background: var(--paper-2);
  box-shadow: 0 10px 28px rgba(0, 0, 0, .16);
}
.ac-send-menu button {
  display: flex;
  flex-direction: column;
  gap: 3px;
  border: 0;
  border-bottom: 1px solid var(--line-2);
  padding: 9px 12px;
  background: transparent;
  color: var(--ink);
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.ac-send-menu button:last-child { border-bottom: 0; }
.ac-send-menu button:hover { background: var(--paper-3); }
.ac-send-menu b { font-size: 13px; font-weight: 600; }
.ac-send-menu small { color: var(--ink-faint); font-size: 11.5px; line-height: 1.5; }
.ac-say-stop-aside { flex: none; align-self: center; }

/* 排队中的那几句是输入框的一部分：紧贴它上方，操作悬停才出。 */
.ac-pending {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: 7px;
  border-left: 2px solid var(--teal);
  padding: 2px 0 2px 9px;
}
.ac-pending-label {
  color: var(--ink-faint);
  font-size: 11px;
  letter-spacing: .02em;
}
.ac-pending-row {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  border-radius: 7px;
  padding: 2px 4px;
}
.ac-pending-row:hover { background: var(--paper-2); }
.ac-pending-text {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  color: var(--ink-2);
  font-size: 12.5px;
  line-height: 1.5;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ac-pending-ops {
  display: flex;
  flex: none;
  gap: 10px;
  opacity: 0;
  transition: opacity .12s ease;
}
.ac-pending-row:hover .ac-pending-ops,
.ac-pending-row:focus-within .ac-pending-ops { opacity: 1; }
.ac-pending-input {
  flex: 1;
  min-width: 0;
  box-sizing: border-box;
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 5px 8px;
  background: var(--paper-2);
  color: var(--ink);
  font: inherit;
  font-size: 12.5px;
}
.ac-closed { margin: 0; padding: 8px 2px; color: var(--ink-faint); font-size: 12.5px; }
.ac-foot-hint {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 12px;
  margin: 7px 0 0;
  color: var(--ink-faint);
  font-size: 11.5px;
}

/* ── 右：编排细节。终端不嵌入本页，避免三栏里再塞一块缩小 PTY。 ── */
.ac-details-panel {
  display: flex;
  flex-direction: column;
  min-width: 0;
  overflow-y: auto;
  padding: 10px 12px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
}
.ac-drawer { min-width: 0; }
.ac-drawer-label { margin: 0 0 4px; color: var(--ink-faint); font-size: 11px; font-weight: 600; letter-spacing: .1em; }
.ac-dr { border-bottom: 1px solid var(--line-2); }
.ac-dr-h {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  min-height: 34px;
  border: 0;
  padding: 8px 2px;
  background: none;
  color: var(--ink);
  font: inherit;
  font-size: 12.5px;
  text-align: left;
  cursor: pointer;
}
.ac-dr-h i { flex: none; color: var(--ink-faint); font-size: 10px; font-style: normal; transition: transform .15s; }
.ac-dr.open .ac-dr-h i { transform: rotate(90deg); }
.ac-dr-v { margin-left: auto; color: var(--ink-faint); font-size: 11.5px; font-variant-numeric: tabular-nums; }
.ac-dr-b { padding: 0 2px 10px; color: var(--ink-2); font-size: 12px; line-height: 1.65; }
.ac-kv { display: flex; flex-wrap: wrap; gap: 4px 8px; margin: 0; padding: 3px 0; }
.ac-kv b { color: var(--ink-faint); font-weight: 400; }
.ac-kv span { margin-left: auto; font: 11.5px var(--mono); text-align: right; overflow-wrap: anywhere; }
.ac-kv small { flex-basis: 100%; color: var(--ink-faint); font-size: 11px; }
.ac-kv.denied b { color: var(--verm-ink); }
/* 抽屉里的一步一行：名字 + 状态，点了滚到主区那一步。 */
.ac-node-line {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  border: 0;
  border-top: 1px solid var(--line-2);
  padding: 7px 2px;
  background: none;
  color: var(--ink);
  font: inherit;
  font-size: 12.5px;
  text-align: left;
  cursor: pointer;
}
.ac-node-line:first-of-type { border-top: 0; }
.ac-node-line:hover { color: var(--azure-ink); }
.ac-node-line-n { flex: none; width: 16px; color: var(--ink-faint); font-size: 11.5px; font-variant-numeric: tabular-nums; }
.ac-node-line-tx { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ac-node-line[data-state='running'] .ac-node-line-tx,
.ac-node-line[data-state='dispatching'] .ac-node-line-tx { font-weight: 600; }
/* 从右栏跳过来时闪一下，好让人知道落在了哪一步。 */
.ac-step.flash { background: var(--azure-wash); }
.ac-batch-head { display: flex; gap: 8px; margin: 10px 0 4px; color: var(--ink-faint); font-size: 11.5px; font-weight: 600; }
.ac-batch-head small { margin-left: auto; font-weight: 400; }
.ac-node { margin-bottom: 8px; border: 1px solid var(--line-2); border-radius: 9px; padding: 9px 10px; background: var(--paper); }
.ac-node header { display: flex; align-items: flex-start; justify-content: space-between; gap: 8px; }
.ac-node header strong { min-width: 0; font-size: 12.5px; overflow-wrap: anywhere; }
.ac-node-criteria { margin: 5px 0 0; padding-left: 17px; color: var(--ink-2); font-size: 11.5px; }
.ac-node-criteria li { overflow-wrap: anywhere; }

/* ── 通用件 ── */
.ac-btn {
  min-height: 32px;
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 5px 12px;
  background: var(--paper-2);
  color: var(--ink);
  font: inherit;
  cursor: pointer;
}
.ac-btn:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.ac-btn.primary { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
.ac-btn.primary:hover:not(:disabled) { border-color: var(--azure); background: var(--paper-3); color: var(--azure-strong); }
.ac-btn.ghost { background: transparent; }
.ac-btn.danger { border-color: var(--line); color: var(--verm-ink); }
.ac-btn.danger:hover:not(:disabled) { border-color: var(--vermilion); background: var(--verm-wash); color: var(--verm-ink); }
.ac-btn:disabled { opacity: .55; cursor: default; }
.ac-lnk {
  min-height: 30px;
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 4px 10px;
  background: none;
  color: var(--ink-2);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
}
.ac-lnk:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.ac-lnk.danger:hover:not(:disabled) { border-color: var(--vermilion); color: var(--verm-ink); }
.ac-lnk:disabled { opacity: .55; cursor: default; }
.ac-text-action {
  /* 可点区域不能只有一行文字的高度：19px 在触屏上够不着。 */
  display: inline-flex;
  align-items: center;
  min-height: 24px;
  /* 两个字的按钮标签也保持水平排版。
     把这一行的主句钉成不换行，却漏了按钮：它是 flex 子项，默认可收缩，
     空间不够时收到 min-content 就是一列单字。该被挤的是那句可以省略的小字。 */
  flex: none;
  white-space: nowrap;
  border: 0;
  padding: 0;
  background: transparent;
  color: var(--azure-ink);
  font: inherit;
  font-weight: 650;
  cursor: pointer;
}
.ac-text-action:hover { text-decoration: underline; }
.ac-text-action.danger { color: var(--verm-ink); }
.ac-text-action:disabled { opacity: .55; cursor: default; }
.ac-failure { color: var(--verm-ink); }
.ac-muted, .ac-empty { color: var(--ink-faint); }
.ac-empty { padding: 26px 12px; text-align: center; }
.ac-list-failed {
  display: grid;
  justify-items: center;
  gap: 10px;
  padding: 22px 12px 14px;
  color: var(--ink-faint);
  text-align: center;
}
/* 中文只在标点处换行（「读出来」不拆成两行）；真放不下再兜底断开。 */
.ac-list-failed p { margin: 0; text-wrap: pretty; word-break: keep-all; overflow-wrap: anywhere; }
.ac-error { border-radius: 8px; padding: 9px 11px; color: var(--verm-ink); background: var(--verm-wash); }
.ac-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: var(--z-dialog, 90);
  display: grid;
  place-items: center;
  padding: 20px;
  background: rgba(var(--mask-rgb), .58);
}
.ac-modal {
  width: min(840px, 100%);
  max-height: 80dvh;
  overflow-y: auto;
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 16px;
  background: var(--paper-2);
}
.ac-modal header { display: flex; justify-content: space-between; gap: 10px; }
.ac-modal header button { border: 0; background: transparent; color: var(--ink); font-size: 22px; cursor: pointer; }
.ac-modal pre {
  max-height: calc(80dvh - 80px);
  overflow: auto;
  border-radius: 7px;
  padding: 10px;
  background: var(--paper-3);
  color: var(--ink-2);
  font: 11px/1.5 var(--mono);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
/* 🔴 滚动归属在轮次列表本身：让整个弹层滚，标题与「只看过程」那句会跟着滚出视野。 */
.ac-turns { display: flex; flex-direction: column; max-height: min(80dvh, 720px); overflow: hidden; }
.ac-turns > header { flex: none; }
.ac-turn-list { flex: 1 1 auto; min-height: 0; margin: 10px 0 0; padding-left: 18px; overflow-y: auto; }
.ac-turn { margin-bottom: 14px; }
.ac-turn-head { display: flex; align-items: baseline; gap: 8px; }
.ac-turn-text { margin: 4px 0 0; white-space: pre-wrap; overflow-wrap: anywhere; }

/* ── 三档宽度 ── */
@media (max-width: 1180px) {
  .ac-grid { grid-template-columns: 200px minmax(0, 1fr); }
  .ac-stage.details-open { grid-template-columns: minmax(0, 1fr) minmax(250px, 280px); }
}
@media (max-width: 980px) {
  /* 工作面收成浮层：不给入口就等于窄屏没有别的路进终端。 */
  .ac-grid { grid-template-columns: 190px minmax(0, 1fr); }
  .ac-stage,
  .ac-stage.details-open { grid-template-columns: minmax(0, 1fr); }
  .ac-details-panel {
    position: fixed;
    top: var(--topbar-h, 58px);
    right: 0;
    bottom: 0;
    z-index: var(--z-drawer, 100);
    display: none;
    width: min(320px, 92vw);
    border-radius: 0;
    box-shadow: -8px 0 24px rgba(var(--shadow-rgb), .14);
  }
  .ac-details-panel.open { display: flex; }
}
/* 🔴 断点取 760 而不是原型里的 680（[实测修正]）：`innerWidth ≤ 680` 时整个控制台根本不渲染——
   App 在那个宽度承接到手机应用（见 useViewport 的单一断点真相源）。写在 680 以下的规则永远不会生效，
   而 681–760 这一段是控制台真的会出现、左栏又确实挤的宽度。 */
@media (max-width: 760px) {
  /* 左栏不再占一整列：新建按钮一行、行动横向一条，照样能切。
     整列留给右栏主区，输入框（新建那一个与说话那一个）始终在视口内。 */
  .ac-page { padding: 8px 10px 10px; }
  .ac-grid { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto minmax(0, 1fr); }
  .ac-list { padding: 8px; }
  .ac-new { margin-bottom: 8px; }
  .ac-hist-search { display: none; }
  .ac-list-scroll { display: flex; gap: 6px; overflow-x: auto; overflow-y: hidden; }
  /* 横向一条时历史页脚排在最右：给它一个横向的位置（否则零宽、哨兵不会报告相交），文字不换行。 */
  .ac-hist-more { min-width: 112px; white-space: nowrap; display: flex; align-items: center; justify-content: center; }
  /* 「显示更早的行动」也是横条里的一格：不给宽度它会被挤成窄窄一列、把整条横条撑高。 */
  .ac-hist-older { flex: 0 0 auto; min-width: 168px; align-self: flex-start; }
  .ac-group { display: none; }
  .ac-item-row { flex: 0 0 216px; width: 216px; min-width: 0; margin: 0; }
  /* 窄屏没有 hover：终止一律常驻，否则这一格根本停不掉行动。 */
  .ac-item-stop { opacity: 1; }
  .ac-item-row.stoppable .ac-item-name { padding-right: 64px; }
  /* 窄屏筛选条保留（一行），打开对话后和列表一起收起。 */
  .ac-filter-sub { flex-wrap: wrap; margin-bottom: 6px; }
  .conversation-focused .ac-filter-sub, .conversation-focused .ac-filter-machine { display: none; }
  .ac-aside-foot { margin-top: 6px; padding-top: 6px; }
  /* 已打开对话时列表默认收成一行，把视口留给主内容；仍可原地切换行动。 */
  .conversation-focused .ac-list {
    display: grid; grid-template-columns: minmax(0, 1fr) auto;
    grid-template-rows: 34px minmax(0, 1fr) auto; column-gap: 8px;
    max-height: 52px; transition: max-height .18s ease;
  }
  .conversation-focused .ac-new { margin-bottom: 0; }
  .conversation-focused .ac-conversation-list-toggle {
    display: inline-flex; align-items: center; justify-content: center;
    font: inherit; font-size: 12px; color: var(--ink-2); background: none;
    border: 1px solid var(--line); border-radius: 7px; padding: 0 10px; cursor: pointer; white-space: nowrap;
  }
  .ac-conversation-list-toggle:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
  .conversation-focused .ac-list-scroll, .conversation-focused .ac-aside-foot {
    grid-column: 1 / -1; opacity: 0; visibility: hidden; pointer-events: none;
    transition: opacity .18s ease, visibility 0s linear .18s;
  }
  .conversation-list-open .ac-list { max-height: 280px; }
  .conversation-list-open .ac-list-scroll, .conversation-list-open .ac-aside-foot {
    opacity: 1; visibility: visible; pointer-events: auto;
    transition: opacity .18s ease, visibility 0s;
  }
  /* 画板只画了宽屏一档：92px 顶留白在窄屏会把输入框顶出首屏，这里按窄屏收敛（偏离已记在轮次 README）。 */
  .ac-compose { padding: 20px 12px 0; }
  .ac-compose-in h1 { font-size: 17px; }
  .ac-conv-head { padding: 10px 12px 9px; }
  .ac-flow { padding: 12px 12px 4px; }
  /* 轴列收窄一点，但线仍是 2px 整像素；节点位置跟着 --ac-gutter 一起算，不用另写一遍公式。 */
  .ac-flow-in { --ac-gutter: 28px; }
  .ac-axis { left: calc(7px + var(--ac-axis-nudge, 0px)); }
  .ac-axis-node { left: calc(8px + var(--ac-axis-nudge, 0px) - var(--ac-gutter, 34px) - var(--ac-node-d) / 2); }
  .ac-foot { padding: 8px 12px 10px; }
  /* 这个宽度上步骤名比它跑在哪台机器重要：目标退到展开后再看 */
  .ac-step-tg { display: none; }
  .ac-step-fl { margin-left: auto; }
  .ac-details-panel { top: 0; width: 100%; }
}

@media (prefers-reduced-motion: reduce) {
  .conversation-focused .ac-list, .conversation-focused .ac-list-scroll, .conversation-focused .ac-aside-foot { transition: none; }
}
</style>
