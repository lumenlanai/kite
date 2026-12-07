import { computed, ref, watch } from 'vue'
import { fetchActionImageURL, type ActionImage, type ActionPlan, type ActionPlanNode, type ActionProject, type ActionProjectDetail, type ActionResourceSnapshot, type DecisionInboxEvent } from '../../api/actionCenter'
import { type WorkflowRunSummary } from '../../api/workflows'
import { useAgentWorkStore } from '../../stores/agentWork'

export type PendingActionConfirmation =
  | { kind: 'cancel-project'; projectId: string }
  | { kind: 'delete-project'; projectId: string }
  | { kind: 'cancel-order'; projectId: string; orderId: string }


export function useActionCenterState() {
  // 受控工作流行动：控制台新建的行动都走它；上面那套是存量行动与项目管理应用委托的。
  const workflowRuns = ref<WorkflowRunSummary[]>([])

  const selectedWorkflowId = ref('')

  // 「陪同」行动：主对话 + 它派出的任务对话，都是有人在看的会话。选中一条就在左栏展开它的对话树、
  // 右栏原地是选中那个对话的终端。数据就是机群快照里带任务归属的会话（relay 权威），不另拉接口。
  const agentWork = useAgentWorkStore()

  const selectedTaskKey = ref('')

  const selectedTaskSession = ref('')

  const conversationListOpen = ref(false)

  watch(selectedTaskKey, () => { conversationListOpen.value = false })

  const projects = ref<ActionProject[]>([])

  const selectedId = ref('')

  const detail = ref<ActionProjectDetail | null>(null)

  const resources = ref<ActionResourceSnapshot | null>(null)

  const inbox = ref<DecisionInboxEvent[]>([])

  // 计划的每一版（[判据 C2]）：领队每一版都产出过一段面向人的说明，此前全仓没有一处渲染它。
  const planRevisions = ref<ActionPlan[]>([])

  const planRevisionNodes = ref<Record<number, ActionPlanNode[]>>({})


  const loading = ref(true)

  const refreshing = ref(false)

  // 列表这一次没读出来。它是页面自己去拉的，不是用户做了什么，所以不弹「操作失败」，
  // 而是在列表里如实说一句、给一个重试；下一次读成功就收起。
  const listLoadFailed = ref(false)

  const detailLoading = ref(false)

  const resourceLoading = ref(false)

  const resourceError = ref('')

  // 哪一条提问的答复没送到（领队会话已结束）。非空时那条消息下面挂出如实说明 + 重开领队入口。
  const leadUnreachableSeq = ref<number | null>(null)

  const requestedProjectId = ref('')

  // 空 selectedId 有两种含义：首次进入时还没决定落点，以及用户明确点了「新建行动」。
  // 只有后者需要跨兜底刷新保留，否则活跃行动会被错误地当成新建态。
  const newActionRequested = ref(false)

  const dataAsOf = ref('')

  const replay = ref<{ sessionId: string; events: unknown[]; error: string } | null>(null)

  const projectMutating = ref(false)

  // 展开了哪几段长正文 / 哪几个机读附件 / 哪几个细节抽屉。key 是那条消息的 id。
  const expandedText = ref<Record<string, boolean>>({})

  const expandedAttachment = ref<Record<string, boolean>>({})

  const openDrawers = ref<Record<string, boolean>>({ action: true })

  // 窄屏下右栏收成细节浮层；真终端只从具体步骤进入完整会话，不嵌进本页。
  const detailsBreakpoint = 980

  function wideDetailsDefault(): boolean {
    return typeof window !== 'undefined' && window.innerWidth > detailsBreakpoint
  }

  let detailsWide = wideDetailsDefault()

  const detailsPanelOpen = ref(detailsWide)

  const pendingConfirmation = ref<PendingActionConfirmation | null>(null)

  const confirmationBusy = ref(false)

  // 右栏未选中态那一个输入框。发送时**不问工作区**：按下发送的那一刻还不知道会派给哪台机，
  // 而「kite」这个名字在两台机器上不是同一个目录。要换目录，在领队那版计划下面改。
  // 这场行动里那几张图：清单随详情来，字节按需拉成临时 URL。
  const projectImages = ref<ActionImage[]>([])

  const projectImageURLs = ref<Record<string, string>>({})

  function releaseProjectImageURLs() {
    for (const url of Object.values(projectImageURLs.value)) {
      if (url.startsWith('blob:')) URL.revokeObjectURL(url)
    }
    projectImageURLs.value = {}
  }

  async function loadProjectImages(projectId: string, images: ActionImage[]) {
    releaseProjectImageURLs()
    projectImages.value = images
    for (const image of images) {
      try {
        const url = await fetchActionImageURL(projectId, image.id)
        // 🔴 切走了就别再往回写：这几张图是一张一张拉的，
        // 用户在中途切到另一场行动时，先前那些请求还在飞——写回去就是把上一场的图
        // 挂在这一场的时间线上。同一条纪律见 loadProject 里的 projectLoadRequest 守卫。
        if (selectedId.value !== projectId) {
          URL.revokeObjectURL(url)
          return
        }
        projectImageURLs.value = { ...projectImageURLs.value, [image.id]: url }
      } catch {
        // 一张拉不到就不显示那一张，其余照常——不为一张图把整条时间线变成错误页。
      }
    }
  }

  // 「重开领队」把原目标带回新建页（新建页是受控工作流的新建框）。
  const composePrefill = ref('')

  // arrangingIds：服务端算出「这场（存量）行动还没有第一版安排」，所以刷新与切页之后，
  // 那一行仍然写着「正在安排」，而不是变成一句语焉不详的「进行中」。
  const arrangingIds = ref<string[]>([])

  // 「换个方式办」（[判据 C4]）：改的是这场行动**怎么执行**——指定机器与智能体、换工作目录、
  // 让领队重新拆一次。它挂在领队那版安排下面，因为要到那时候才知道它打算派给谁、用哪个目录。
  const rearrangeOpen = ref(false)

  const rearrangeTarget = ref('')

  const rearrangeWorkspace = ref('')

  const rearrangeBusy = ref(false)

  const selectedProject = computed(() => detail.value?.project ?? null)

  const leadInvocations = computed(() => detail.value?.leadInvocations ?? [])

  /** 窗口宽度越过阈值时，右栏细节默认开 / 关一次；用户自己开合过的在同侧不受影响。 */
  function syncDetailsWidth() {
    const nextWide = wideDetailsDefault()
    if (nextWide !== detailsWide) {
      detailsWide = nextWide
      detailsPanelOpen.value = nextWide
    }
  }

  return { wideDetailsDefault, workflowRuns, selectedWorkflowId, agentWork, selectedTaskKey, selectedTaskSession, conversationListOpen, projects, selectedId, detail, resources, inbox, planRevisions, planRevisionNodes, loading, refreshing, listLoadFailed, detailLoading, resourceLoading, resourceError, leadUnreachableSeq, requestedProjectId, newActionRequested, dataAsOf, replay, projectMutating, expandedText, expandedAttachment, openDrawers, detailsPanelOpen, pendingConfirmation, confirmationBusy, projectImages, projectImageURLs, releaseProjectImageURLs, loadProjectImages, composePrefill, arrangingIds, rearrangeOpen, rearrangeTarget, rearrangeWorkspace, rearrangeBusy, selectedProject, leadInvocations, syncDetailsWidth }
}

/** 行动中心页面的共享状态；各 composable 按需从它取类型。 */
export type ActionCenterState = ReturnType<typeof useActionCenterState>
