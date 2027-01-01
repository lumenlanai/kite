import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { answerDecision, answerAcceptancePlanDecision, coreStorageCleanupApi, answerCreateConfirmDecision, answerMediaQuoteDecision, retryDecision, answerWorkflowDecision, DecisionApiError, dismissDecision, listActionAskDecisions, ACTION_ASK_LIST_LIMIT, listDecisions, listInbox, listWorkflowDecisions, openDecision, WORKFLOW_LIST_LIMIT } from '../api/decisions'
import { debugTunnelMessage, type DebugAsk, type DebugTunnel } from '../api/debugTunnels'
import { config } from '../api/config'
import { toastError, toastSuccess } from '../composables/useToast'
import { watchResultCodes } from '../composables/useResultToast'
import { accessDecisionMessages, type AccessMessageKey } from '../i18n/accessDecision'
import { approvalFailed } from '../util/approvalOutcome'
import { locale, t, type MessageKey } from '../i18n'
import { currentAgentKeyWords } from '../composables/useAgentKeyWords'
import type { AgentKeyDecisionStatus, DecisionSecretMode, DecisionView, SessionPermissionSwitch } from '../wire/events'
import { askOfRecord, mergeViewRecord, viewRecordOf, type ViewRecord } from '../util/viewRecords'
import { answerAccess as apiAnswerAccess, getAccessDecision, type AccessAnswer } from '../api/accessDecisions'
import type { Cleanup } from '../api/storageTypes'
import { accountOptions, decisionsHook } from '@lumenlanai/kite-web/hooks'
import { isOpPwCancelled } from '../api/opPassword'
import { answerMachineIdentityDecision, machineIdentityErrorText, MachineIdentityError } from '../api/machineIdentity'
import { AgentKeyError, fetchKeySupport, stopAgentKey } from '../api/agentKey'
import { permissionAskOf, permissionReasonText } from '../util/chatPermission'
import { chatPermissionMessages } from '../i18n/chatPermission'
import { useAgentFactsStore } from './agentFacts'
import { useAuthStore } from './auth'
import { useFleetStore } from './fleet'
import { secretModeAgentName, secretModeCaps, secretModeFailText, secretModeLabel } from '../util/limitDecision'

// 等你决定：智能体问你的、还没答的事。relay 持久保存，网页只是它的一面镜子：
//   - 连上 / 每次重连 → GET /v1/decisions?status=pending 整个纠偏；
//   - WS decision.updated → 插入/更新（pending）或拿掉（其它状态）；
//   - 答复 / 「不需要了」→ 乐观先拿掉，失败放回并用人话提示。
//
// 「等你决定」只有这一个 store：想请你看一眼的页面（kind=view）、到达提示也收在这里，
// 原来独立的 debugAsk store、右上角堆叠卡与本机「弹过没」已删。数据源是 GET /decisions?kind=all 与 WS 的
// decision.updated（连接声明 caps=decision-kinds 才收得到页面类的帧）；响应里没有 kinds 说明对端是旧版本，
// 页面类降级（viewsUnsupported）。同一条页面请求从列表、帧、本机操作三处乱序到达，按字段合并（util/viewRecords.ts）。

// 码 → 文案。relay 只回码；未知码一律落兜底，绝不把码本身给人看。
const ERROR_KEYS: Record<string, MessageKey> = {
  decision_not_pending: 'decision.err.notPending',
  decision_kind_mismatch: 'decision.err.answerFailed',
  decision_not_found: 'decision.err.notFound',
  not_found: 'decision.err.notFound',
  network: 'decision.err.network',
  answer_too_long: 'decision.err.tooLong',
  lead_unreachable: 'decision.err.leadUnreachable',
  decision_choice_invalid: 'decision.err.choiceInvalid',
  note_required: 'workflow.error.noteRequired',
  invalid_reply: 'workflow.error.invalidReply',
  decision_not_retryable: 'approval.err.notRetryable',
  web_entry_restricted: 'error.webEntryRestricted',
  acceptance_plan_changed: 'decision.apc.changed',
  acceptance_plan_unavailable: 'decision.apc.unavailable',
  acceptance_plan_not_pending: 'decision.apc.gone',
}

function decisionErrorText(err: unknown, fallback: MessageKey): string {
  if (err instanceof DecisionApiError) {
    const key = ERROR_KEYS[err.code] ?? accountOptions().errorKeys?.[err.code] ?? (err.status === 404 ? 'decision.err.notFound' : undefined)
    if (key) return t(key)
  }
  return t(fallback)
}

/** 这张卡的到期时间：创作确认卡以卡上内容的到期为准（relay 顶层那份是从它抄来的），其余看顶层。全站只按这一处判。 */
function expiresAtOf(d: DecisionView): string | undefined {
  return (d.kind === 'create_confirm' ? d.createConfirm?.expiresAt : undefined) || d.expiresAt || undefined
}

/** 到期时间已过（status 可能还没被服务端翻成 expired）。没有到期时间的不算。 */
function expiredAt(d: DecisionView, nowMs: number): boolean {
  const at = expiresAtOf(d)
  if (!at) return false
  const ms = Date.parse(at)
  return !Number.isNaN(ms) && ms <= nowMs
}

function byAge(a: DecisionView, b: DecisionView): number {
  if (a.createdAt !== b.createdAt) return a.createdAt < b.createdAt ? -1 : 1
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

// 到达提示：提问与会话停顿由这个浏览器本机记「提示过没」；页面请求的「提示过没」看服务端 surfacedAt。
export type InboxKind = 'decision' | 'session' | 'view'
export interface FreshItem {
  kind: InboxKind
  id: string
  createdAt: string
  /** 去重用的键；缺省为 id。会话每停下来一次算一件新事，键里带上停下来的时间。 */
  key?: string
}
/** 别处正在打开同一页时的重试：每次等 waitMs，最多再试 max 次（单测里改小）。 */
const openRetry = { waitMs: 2500, max: 2 }
const SECRET_MODE_SWITCH = 'secret_mode.switch:'
// 换档受理前就被拒的码：卡放回原位。受理后的结论只经 session.permission_switch 帧到达。
const SWITCH_REJECTIONS = new Set(['session_not_found', 'machine_offline', 'resume_unsupported', 'mode_not_receivable', 'switch_in_progress'])
// 受理后等结论帧的时限：过了就不再弹（不猜结论），对话自身的状态仍然准确。
const SWITCH_RESULT_WAIT_MS = 5 * 60 * 1000
interface PendingSwitch {
  sessionId: string
  session: string
  mode: string
  agent: string
  switchId?: string
}

const SURFACED_KEY = 'kite.inbox.surfaced'
const SURFACED_MAX = 200
const CATCH_UP_MAX_AGE_MS = 24 * 60 * 60 * 1000
function loadSurfaced(): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(SURFACED_KEY) ?? '[]')
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string').slice(-SURFACED_MAX) : []
  } catch {
    return []
  }
}

export const useDecisionsStore = defineStore('decisions', () => {
  const items = ref<DecisionView[]>([])
  const loaded = ref(false)
  const loadFailed = ref(false)
  const loading = ref(false)
  // 正在答复 / 撤下的 id：请求在路上时，重连拉回来的旧列表不能把它带回来。
  const inflight = ref<Record<string, 'answer' | 'dismiss'>>({})
  // 见过终态的 id：待决项只会 pending → 终态，不会回头；迟到的旧 pending 帧 / 旧列表一律不复活它。
  // 例外是生态产品请你确认的事（xd_）：产品可以把同一张卡重开（round 变大，比如确认后没发出去）。
  // 所以外部卡连同收起时的 round 一起记，round 更大的 pending 才放回来。
  const closed = new Set<string>()
  // 「已同意、没能执行」的审批卡点了「知道了」：之后迟到的帧 / 列表不再把它放回来。
  const ackedFailures = new Set<string>()
  // 账号边界（汇流 SR2-3）：store 里的卡、原文与在路上的请求都属于当前登录的那个账号。换号 / 登出时 reset 让代次 +1，
  // 之前发出的列表、详情、答复与计时器回来时代次对不上，一律不落地、也不动新代次的状态。
  let generation = 0
  let actorId = ''
  // 答复没送到对方（行动联系不上领队）的卡：卡留在牌堆里，行动页在那条提问下挂出重开入口。
  const undelivered = ref<string[]>([])
  // 行动提问卡有了结局（在这里答完、或刷新时发现别处已结掉）：行动页据此把那场行动再拉一遍，时间线翻成现状。
  // 卡在答复时是先乐观拿掉的，那一刻服务端还没结清，所以要等结局落定再说一声。
  const actionAskSettled = ref<{ projectId: string; n: number }>({ projectId: '', n: 0 })
  function noteActionAskSettled(d: DecisionView | null | undefined) {
    const projectId = d?.kind === 'action_ask' ? d.actionAsk?.projectId : ''
    if (projectId) actionAskSettled.value = { projectId, n: actionAskSettled.value.n + 1 }
  }

  // 牌堆里的决策卡：还在等你的，加上刚刚有了结局、留在原位让你看一眼结果的申请卡（criteria_change）与已过期的密钥请求卡（secret），点「知道了」才收起。
  // 受限登录里不显示媒体报价，也不计数。
  const auth = useAuthStore()
  const deckCards = computed<DecisionView[]>(() => items.value.filter((d) => !(auth.webEntry && d.kind === 'media_quote')).sort(byAge))
  // 还在等你的：status 是 pending、而且没过到期时间（任何卡种都一样）。服务端翻成过期的帧可能晚到，
  // 到期那一刻本地就不再计数——计数与牌堆对得上：过期的卡在牌堆里显示「已过期」，不算一件等你的事。
  const now = ref(Date.now())
  const pending = computed<DecisionView[]>(() => deckCards.value.filter((d) => d.status === 'pending' && !expiredAt(d, now.value)))
  const count = computed(() => pending.value.length)

  // 只在下一张卡到期的那一刻叫醒一次（没有在等的卡就不留定时器）。
  let expiryTimer: ReturnType<typeof setTimeout> | undefined
  function scheduleExpiry() {
    clearTimeout(expiryTimer)
    expiryTimer = undefined
    now.value = Date.now()
    let next = Infinity
    for (const d of items.value) {
      const at = expiresAtOf(d)
      if (d.status !== 'pending' || !at) continue
      const ms = Date.parse(at)
      if (ms > now.value && ms < next) next = ms
    }
    if (next !== Infinity) expiryTimer = setTimeout(scheduleExpiry, Math.min(next - now.value + 50, 2 ** 31 - 1))
  }
  watch(() => items.value.map((d) => (d.status === 'pending' ? expiresAtOf(d) ?? '' : '')).join('|'), scheduleExpiry, { immediate: true })

  /** 还没被服务端翻成过期、但到期时间已过（跟着上面的钟走，到点自动翻）。 */
  function isExpired(d: DecisionView): boolean {
    return expiredAt(d, now.value)
  }

  function visible(d: DecisionView): boolean {
    return d.status === 'pending' && !closed.has(d.id) && !inflight.value[d.id]
  }

  function remove(id: string): DecisionView | null {
    const i = items.value.findIndex((x) => x.id === id)
    if (i < 0) return null
    const [gone] = items.value.splice(i, 1)
    itemTouched.set(id, ++touchSeq)
    return gone
  }

  // 审批卡的回执与推送可能乱序到达：同一张卡只接受尝试号不小于现有的那份（裁定 #25）。
  const attemptOf = (d: DecisionView) => d.approval?.outcome?.attempt ?? 0
  function put(d: DecisionView) {
    const i = items.value.findIndex((x) => x.id === d.id)
    if (i >= 0 && items.value[i].approval && d.approval && attemptOf(d) < attemptOf(items.value[i])) return
    if (i >= 0) items.value[i] = d
    else items.value.push(d)
    itemTouched.set(d.id, ++touchSeq)
  }

  // 页面请求在本地的记录（只放还在等你的；终态一律只记进 closed、不留记录）。
  const viewRecords = ref<Record<string, ViewRecord>>({})
  // 每次写入记录时取一个递增序号：整页列表落地时，只拿掉「请求发出之前就没再动过、且列表里没有」的那些，
  // 请求在路上时由帧新到的不会被一份更早的快照抹掉。
  const touched = new Map<string, number>()
  // 卡（非页面类）同理（汇流 SR2-4）：整页快照发出之后才落下 / 更新的卡，不会被这份更早的快照抹掉。
  const itemTouched = new Map<string, number>()
  let touchSeq = 0
  // 对端是不是认得页面类的旧版本：响应里没有 kinds 即是。降级时页面卡一张不画、页面类动作不可用，并给一句提示。
  const viewsUnsupported = ref(false)
  let loadSeq = 0
  let appliedSeq = 0
  let loadsInFlight = 0

  const views = computed<DebugAsk[]>(() =>
    Object.values(viewRecords.value)
      .filter((r) => r.status === 'pending')
      .map(askOfRecord)
      .sort((a, b) => (a.createdAt < b.createdAt ? 1 : a.createdAt > b.createdAt ? -1 : a.id < b.id ? -1 : 1)),
  )
  const viewCount = computed(() => views.value.length)

  function dropViewRecord(id: string) {
    if (!(id in viewRecords.value)) return
    const next = { ...viewRecords.value }
    delete next[id]
    viewRecords.value = next
    touched.delete(id)
  }

  /** 一条页面类待决项到了（帧或列表）：按字段合并进本地记录；终态的只记 closed、拿掉记录。 */
  function mergeViewDecision(d: DecisionView) {
    const incoming = viewRecordOf(d)
    if (!incoming) return
    const id = incoming.id
    if (closed.has(id)) return
    const merged = mergeViewRecord(viewRecords.value[id], incoming)
    if (merged.status !== 'pending') {
      closed.add(id)
      dropViewRecord(id)
      return
    }
    viewRecords.value = { ...viewRecords.value, [id]: merged }
    touched.set(id, ++touchSeq)
  }

  async function load(): Promise<void> {
    loading.value = true
    loadsInFlight++
    const mine = ++loadSeq
    const startedAt = touchSeq
    const g = generation
    try {
      const { decisions, viewsSupported, accessComplete, unavailableSources: unavailable } = await listInbox('pending')
      // 换了账号 / 登出：这份是上一个账号的列表，不落地。
      if (g !== generation) return
      // 更新的一次已经落地：这份更早发出的快照不能把它盖回去。
      if (mine < appliedSeq) return
      appliedSeq = mine
      // 快照发出之后才落下 / 更新过的卡以手里那份为准，这份更早的快照不覆盖它。
      const newer = (id: string) => (itemTouched.get(id) ?? 0) > startedAt
      const lookable = (d: DecisionView) => approvalFailed(d) && !ackedFailures.has(d.id)
      const fresh = decisions.filter((d) => d && d.kind !== 'view' && typeof d.id === 'string' && (visible(d) || lookable(d)) && !newer(d.id))
      const freshIds = new Set(fresh.map((d) => d.id))
      // 留在原位等你看一眼结果的申请卡、正在确认中的外部卡、快照之后才到的卡，不能被一次重连后的整页拉取抹掉。
      const kept = items.value.filter((d) => !freshIds.has(d.id) && (d.status !== 'pending' || inflight.value[d.id] || newer(d.id)))
      // 手里还在等、快照里却没有的授权卡（断线期间别处处理了 / 到期了）：不悄悄拿掉，先留着、按卡号取权威现态，
      // 在原位显示结果（查不到就显示「已经不在了」）。
      const missingAccess = items.value.filter((d) => d.kind === 'access' && d.status === 'pending' && !freshIds.has(d.id) && !kept.includes(d) && !closed.has(d.id))
      items.value = [...fresh, ...kept, ...missingAccess]
      for (const d of fresh) itemTouched.set(d.id, ++touchSeq)
      for (const d of missingAccess) void refreshAccess(d.id)
      accessIncomplete.value = !accessComplete
      unavailableSources.value = unavailable
      viewsUnsupported.value = !viewsSupported
      if (!viewsSupported) {
        // 旧版本对端：已缓存的页面卡清掉，免得点了去调一个不存在的接口。
        if (Object.keys(viewRecords.value).length) viewRecords.value = {}
        touched.clear()
      } else {
        const listed = new Set<string>()
        for (const d of decisions) {
          if (d?.kind !== 'view') continue
          listed.add(d.id)
          mergeViewDecision(d)
        }
        for (const id of Object.keys(viewRecords.value)) {
          if (!listed.has(id) && (touched.get(id) ?? 0) <= startedAt) {
            closed.add(id)
            dropViewRecord(id)
          }
        }
      }
      loaded.value = true
      loadFailed.value = false
    } catch {
      // 保留手里已有的；界面据 loadFailed 给一句「暂时取不到」并可重试。
      if (g === generation) loadFailed.value = true
    } finally {
      // 在途计数只算本代：换号 / 登出时已经清零，旧代的请求回来什么都不动。
      if (g === generation) {
        loadsInFlight--
        loading.value = loadsInFlight > 0
      }
    }
  }

  // 提交还在路上就收到的结束帧：回包没带来结果（例如断网）时，按它在原位写结果。
  const endedInFlight = new Map<string, DecisionView>()
  function landEnded(id: string) {
    const end = endedInFlight.get(id)
    endedInFlight.delete(id)
    const d = items.value.find((x) => x.id === id)
    if (!end || d?.status !== 'pending') return
    const notes = { ...planNotes.value }
    delete notes[id]
    planNotes.value = notes
    put({ ...d, status: end.status, answer: end.answer })
  }

  function applyUpdate(d: DecisionView | null | undefined) {
    if (!d || typeof d.id !== 'string' || !d.id) return
    if (d.kind === 'access') {
      // 授权卡的帧不带原文与理由：先按帧落卡（终态立刻收口），仍在等的再按卡号拉一次完整内容。
      landAccess(d)
      // 管理员操作卡的帧就带着全部内容（命令原文也在里面），没有要补拉的原文。
      if (d.status === 'pending' && !closed.has(d.id) && d.access?.sub !== 'admin') void refreshAccess(d.id)
      return
    }
    if (d.kind === 'view') {
      // 收到页面类的帧本身就说明对端认得它们。
      viewsUnsupported.value = false
      mergeViewDecision(d)
      return
    }
    if (d.status === 'pending') {
      if (closed.has(d.id) || inflight.value[d.id]) return
      put(d)
      return
    }
    closed.add(d.id)
    // 要你本人同意的卡（统一发卡）：答复之后的每个结局都在原位显示，点「知道了」才离开（用户定的 U2，裁定 #26）。
    if (d.approval && !ackedFailures.has(d.id) && items.value.some((x) => x.id === d.id)) {
      put(d)
      return
    }
    // 本页正在提交、或已经有了结果的报价卡：结束帧不拿走它，结果留到点「知道了」。
    if (d.kind === 'create_confirm' || d.kind === 'media_quote') {
      if (inflight.value[d.id]) {
        endedInFlight.set(d.id, d)
        return
      }
      if (items.value.some((x) => x.id === d.id && x.status !== 'pending')) return
    }
    // 已同意、但没能执行的审批：留在「等你决定」（答复时卡已被先拿掉也放回来），点「重试」或「知道了」才离开。
    if (approvalFailed(d) && !ackedFailures.has(d.id)) {
      put(d)
      return
    }
    // 申请改条件的卡：有了结局（别处同意 / 主持撤回 / 到期）就在原位显示结果，不是悄悄消失。
    // 密钥请求卡：过期了留在原位显示「已过期」，点「知道了」才收起；已粘贴（approved）、被拒（rejected）、被智能体取消（withdrawn）直接离场。
    if ((d.kind === 'criteria_change' || d.kind === 'dossier_expand' || d.kind === 'storage_cleanup' || d.kind === 'machine_removal' || d.kind === 'machine_merge' || d.kind === 'mcp_change' || d.kind === 'skill_change' || d.kind === 'agent_key.fill' || d.kind === 'agent_key.stop' || (d.kind === 'secret' && d.status === 'expired')) && items.value.some((x) => x.id === d.id)) {
      put(d)
      return
    }
    remove(d.id)
  }

  /** 申请卡上的「知道了」：结果看过了，收起这张卡。 */
  function acknowledge(id: string) {
    const d = items.value.find((x) => x.id === id)
    if (d && (d.status !== 'pending' || ((d.kind === 'media_quote' || d.kind === 'create_confirm') && expiredAt(d, Date.now())))) {
      if (d.approval) ackedFailures.add(id)
      remove(id)
    }
  }

  /** 审批卡上的「重试」：只重跑那件没执行成（或没能确认）的事；结局一律在原位显示，点「知道了」才离开（裁定 #25、#26）。 */
  async function retryApproval(id: string): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    if (!d || !(approvalFailed(d) || d.approval?.outcome?.status === 'unknown') || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    const g = generation
    try {
      const res = await retryDecision(id)
      if (g !== generation) return false
      // 接口回的是带最新结局的整张卡：按尝试号合并，结局写在卡上；空回执或还在执行都不报成功。
      if (res) put(res)
      return true
    } catch (e) {
      if (g !== generation) return false
      if (e instanceof DecisionApiError && e.decision && approvalFailed(e.decision)) put(e.decision)
      toastError(decisionErrorText(e, 'approval.err.retryFailed'))
      return false
    } finally {
      if (g === generation) {
        const next = { ...inflight.value }
        delete next[id]
        inflight.value = next
      }
    }
  }

  // ── 授权类卡（kind=access：接入请求 at_、跨机单条待授权 az_；汇流 DC-5c）────────────────────
  // 卡号与卡种之外的一切以服务端投影为准：
  //   - 帧（不带原文）→ 先落卡，再 GET /v1/decisions/:id 取完整内容；同一张卡的拉取合并成一次；
  //   - 终态（别处处理 / 过期 / 被接入覆盖）→ 记进 closed，卡在原位显示结果，点「知道了」收起；
  //     之后再晚到的 pending 帧、旧列表、旧详情一律不复活它；
  //   - 在这里点的：卡留在原位、按钮禁用，原端点受理后翻成结果，稍后自己离场；
  //     原端点回 404 / 409 时拉权威现态收卡，不放回旧卡、也不按普通提问那样乐观拿掉再放回。
  /** 卡上那句话的来源码：gone = 已经处理过了或已经过期；failed / network = 这次没处理成功。 */
  const accessNotes = ref<Record<string, string>>({})
  /** 正在提交的是哪个按钮。 */
  const accessActing = ref<Record<string, AccessAnswer>>({})
  /** 在这里点出结果、正在原位停留的卡（停留后自己离场，卡上不给「知道了」）。 */
  const accessSettling = ref<string[]>([])
  /** 在这里点出结果、正在原位停留的卡（停留后自己离场）。 */
  const ACCESS_SETTLE_MS = 1600
  const accessFetch = new Map<string, Promise<void>>()
  const accessAgain = new Set<string>()
  /** 最近一次整页列表没标「授权卡一张不截」（旧版服务端）：处理掉一张后再拉一次，把没列进来的补上（汇流 SR2-5）。 */
  const accessIncomplete = ref(false)
  /** 这一次没读到的外部来源（目前只会是 flicker）：验收方案卡稍后再出，界面给一行灰字。 */
  const unavailableSources = ref<string[]>([])

  function setAccessNote(id: string, code: string) {
    const next = { ...accessNotes.value }
    if (code) next[id] = code
    else delete next[id]
    accessNotes.value = next
  }

  /** 帧不带原文与理由：同一张卡还在等时，沿用手里已有的那份（详情拉回来再整份换掉）。 */
  function withKnownText(d: DecisionView): DecisionView {
    const prev = items.value.find((x) => x.id === d.id)
    const acc = d.access
    const old = prev?.access
    if (!acc || !old || d.status !== 'pending' || prev?.status !== 'pending') return d
    return { ...d, access: { ...acc, text: acc.text ?? old.text, reason: acc.reason ?? old.reason } }
  }

  function landAccess(d: DecisionView) {
    if (d.status === 'pending') {
      if (closed.has(d.id)) return
      put(withKnownText(d))
      return
    }
    closed.add(d.id)
    // 手里没有这张卡（从没出现过）：不为一个结果单独弹出一张卡。
    if (!items.value.some((x) => x.id === d.id)) return
    put(d)
  }

  /** 按卡号拉一张授权卡的权威现态。查不到（已被清理）：手里还在等的那张收口成「已经不在了」。 */
  async function refreshAccess(id: string): Promise<void> {
    const running = accessFetch.get(id)
    if (running) {
      accessAgain.add(id)
      return running
    }
    const g = generation
    const job = (async () => {
      do {
        accessAgain.delete(id)
        try {
          const got = await getAccessDecision(id)
          // 换了账号 / 登出之后才回来的详情：是上一个账号的原文，一律丢掉。
          if (g !== generation) return
          if (got) landAccess(got)
          else accessGone(id)
        } catch {
          // 拉不到就等下一帧或重连纠偏：卡保持原样（还没拿到原文的继续显示读取中）。
        }
      } while (g === generation && accessAgain.has(id))
    })()
    accessFetch.set(id, job)
    try {
      await job
    } finally {
      // 只清自己那一份：换号后新代次可能已经为同一张卡开了新的拉取。
      if (accessFetch.get(id) === job) accessFetch.delete(id)
    }
  }

  function accessGone(id: string) {
    closed.add(id)
    const prev = items.value.find((x) => x.id === id)
    if (!prev || prev.status !== 'pending' || !prev.access) return
    const { sub, sourceId, origin, target, action, mode, kind, admin } = prev.access
    // 管理员操作卡的内容全在 admin 里，已经不在了就按「已过期」收口，卡的结构不变。
    put({ ...prev, status: 'expired', access: { sub, sourceId, origin, target, action, mode, kind, cardStatus: 'gone', ...(admin ? { admin: { ...admin, state: 'expired' as const } } : {}) } })
  }

  const ACCESS_OUTCOME: Record<AccessAnswer, string> = { once: 'allow_once', always: 'always', reject: 'rejected' }
  // 接入卡上「同意接入」算「已同意」：电脑端随后才完成接入，由后续帧翻成「已接入」。
  const outcomeOf = (sub: string, how: AccessAnswer) => (sub === 'enroll' && how !== 'reject' ? 'approved' : ACCESS_OUTCOME[how])

  /** 授权卡上的三个按钮。返回是否有了结果（这里点出来的，或别处已经处理的）。 */
  async function answerAccess(id: string, how: AccessAnswer): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    const acc = d?.access
    if (!d || !acc || d.kind !== 'access' || d.status !== 'pending' || inflight.value[id] || expiredAt(d, Date.now())) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    accessActing.value = { ...accessActing.value, [id]: how }
    setAccessNote(id, '')
    const g = generation
    try {
      const res = await apiAnswerAccess(acc, how)
      // 换了账号 / 登出：这次答复的结果不落到新账号的牌堆上。
      if (g !== generation) return false
      if (res === 'ok') {
        closed.add(id)
        const now = new Date().toISOString()
        const cur = items.value.find((x) => x.id === id)
        // 帧可能已经先到、把卡翻成了终态：以那份为准。
        // 管理员操作卡上只有「拒绝」，结果是「你拒绝了」。
        const admin = acc.admin ? { admin: { ...acc.admin, state: 'cancelled' as const, cancelledBy: 'user' as const } } : {}
        if (cur && cur.status === 'pending') put({ ...cur, status: 'answered', answeredAt: now, answeredBy: 'user', access: { ...acc, cardStatus: outcomeOf(acc.sub, how), ...admin } })
        settleAccess(id)
        if (accessIncomplete.value) void load()
        return true
      }
      if (res === 'gone') {
        await refreshAccess(id)
        if (g !== generation) return false
        const cur = items.value.find((x) => x.id === id)
        if (cur?.status === 'pending') {
          // 原端点说不在了、投影却还在等（例如目标电脑已不归你）：这次没处理成功，卡留着。
          setAccessNote(id, 'failed')
          return false
        }
        closed.add(id)
        setAccessNote(id, 'gone')
        return true
      }
      if (res === 'refused') {
        // 接入卡：这次没批成，原因已记在卡上。拉一次现态：不可重试的原因会翻成终态，可重试的留在原位显示原因。
        await refreshAccess(id)
        if (g !== generation) return false
        const cur = items.value.find((x) => x.id === id)
        if (cur?.status === 'pending' && !cur.access?.enroll?.code) setAccessNote(id, 'failed')
        return cur?.status !== 'pending'
      }
      if (res !== 'cancelled') setAccessNote(id, res)
      return false
    } finally {
      if (g === generation) {
        const next = { ...inflight.value }
        delete next[id]
        inflight.value = next
        const acting = { ...accessActing.value }
        delete acting[id]
        accessActing.value = acting
      }
    }
  }

  function settleAccess(id: string) {
    const prev = settleTimers.get(id)
    if (prev) clearTimeout(prev)
    if (!accessSettling.value.includes(id)) accessSettling.value = [...accessSettling.value, id]
    settleTimers.set(
      id,
      setTimeout(() => {
        settleTimers.delete(id)
        accessSettling.value = accessSettling.value.filter((x) => x !== id)
        const cur = items.value.find((x) => x.id === id)
        if (cur && cur.status !== 'pending') remove(id)
        setAccessNote(id, '')
      }, ACCESS_SETTLE_MS),
    )
  }

  /** 授权卡上的「知道了」：别处处理了 / 过期了的卡看过结果后收起（本地已到期、服务端还没翻的一并收起）。 */
  function acknowledgeAccess(id: string) {
    closed.add(id)
    remove(id)
    setAccessNote(id, '')
  }

  // forget：同一件事在别处答掉了，这里跟着拿掉。
  function forget(id: string) {
    if (!id) return
    closed.add(id)
    remove(id)
  }

  function isBusy(id: string): boolean {
    return !!inflight.value[id]
  }

  // 本页发起、还在等结论的换档（按对话记）：结论帧只在这里有记录时弹浮层，别的标签页只更新状态位。
  const pendingSwitches = new Map<string, PendingSwitch>()
  function secretModeSwitchOf(card: DecisionSecretMode, mode: string): PendingSwitch {
    const machines = useFleetStore().machines
    return { sessionId: card.sessionId, session: card.sessionTitle?.trim() || t('sm.session.fallback'), mode: secretModeLabel(secretModeCaps(card, machines), mode), agent: secretModeAgentName(card, machines) }
  }
  function notePermissionSwitchResult(f: SessionPermissionSwitch) {
    const pending = pendingSwitches.get(f.sessionId)
    if (!pending || (pending.switchId && pending.switchId !== f.switchId)) return
    if (f.state === 'switching') {
      pending.switchId = f.switchId
      return
    }
    pendingSwitches.delete(f.sessionId)
    if (f.state === 'switched') toastSuccess(t('sm.switched', { session: pending.session, mode: pending.mode }))
    else toastError(secretModeFailText(f.code ?? '', pending.agent, pending.session))
  }

  async function answer(id: string, raw: string): Promise<boolean> {
    const text = (raw ?? '').trim()
    const d = items.value.find((x) => x.id === id)
    if (!d || d.status !== 'pending' || !text || inflight.value[id]) return false
    // 加大卡同理：答完在原位说「已加大 / 你选了先清理」，点「知道了」才收起。要你本人同意的卡也一样（U2，裁定 #26）。
    const keepInPlace = d.kind === 'criteria_change' || d.kind === 'dossier_expand' || !!d.approval
    // 换档卡只收决定：受理即离开，结论由 session.permission_switch 帧到达时在发起的这一页弹浮层。
    const switching = d.secretMode && text.startsWith(SECRET_MODE_SWITCH) ? secretModeSwitchOf(d.secretMode, text.slice(SECRET_MODE_SWITCH.length)) : null
    if (switching) pendingSwitches.set(switching.sessionId, switching)
    inflight.value = { ...inflight.value, [id]: 'answer' }
    // 申请卡不先拿掉：答完在原位翻成结局（已生效 / 没同意 / 条件已变）；其余提问照旧乐观拿掉。
    if (!keepInPlace) remove(id)
    try {
      const res = await answerDecision(id, text, permissionAskOf(d)?.snapshot)
      undelivered.value = undelivered.value.filter((x) => x !== id)
      closed.add(id)
      noteActionAskSettled(d)
      if (res && approvalFailed(res) && !ackedFailures.has(id)) put(res)
      if (switching) {
        toastSuccess(t('sm.accepted', { session: switching.session, mode: switching.mode }))
        setTimeout(() => {
          if (pendingSwitches.get(switching.sessionId) === switching) pendingSwitches.delete(switching.sessionId)
        }, SWITCH_RESULT_WAIT_MS)
      } else if (keepInPlace) {
        if (res && res.status !== 'pending') put(res)
        else remove(id)
      }
      return true
    } catch (e) {
      if (keepInPlace && e instanceof DecisionApiError && e.code === 'decision_not_pending') {
        // 刚被别处处理 / 撤下 / 到期 / 行动已结束：服务端附了现状，直接刷新成现状，不弹错误。
        closed.add(id)
        if (e.decision && e.decision.status !== 'pending') put(e.decision)
        else {
          remove(id)
          void load()
        }
        return false
      }
      if (switching) pendingSwitches.delete(switching.sessionId)
      if (switching && e instanceof DecisionApiError && SWITCH_REJECTIONS.has(e.code)) {
        // 受理前就被拒：卡放回原位可以再选，浮层说原因。
        if (!closed.has(id)) put(d)
        toastError(secretModeFailText(e.code, switching.agent, switching.session))
        return false
      }
      if (e instanceof DecisionApiError && e.code === 'decision_not_pending') {
        // 已经被处理过了（别处答了 / 已撤下 / 到期）：不放回，拉一次权威列表。
        closed.add(id)
        toastError(decisionErrorText(e, 'decision.err.answerFailed'))
        void load()
        return false
      }
      if (permissionAskOf(d) && e instanceof DecisionApiError) {
        // 卡留着。请求在路上时更新后的卡可能已经由帧送到：不拿旧的盖它。
        if (!closed.has(id) && !items.value.some((x) => x.id === id)) put(e.decision?.status === 'pending' ? e.decision : d)
        const stale = e.code === 'acknowledgement_required'
        const s = useFleetStore().sessions.find((x) => x.id === d.sessionId)
        const why = permissionReasonText(e.code, s ? useAgentFactsStore().bySession(s).display : t('sm.agent.fallback'))
        toastError(stale ? chatPermissionMessages[locale.value].card.stale : why || decisionErrorText(e, 'decision.err.answerFailed'))
        if (stale && !e.decision) void load()
        return false
      }
      if (e instanceof DecisionApiError && e.code === 'lead_unreachable' && !undelivered.value.includes(id)) {
        undelivered.value = [...undelivered.value, id]
      }
      // 请求在路上时别处已把它结掉（decision.updated 非 pending）：那就不放回了。
      if (!closed.has(id)) put(d)
      toastError(decisionErrorText(e, 'decision.err.answerFailed'))
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
    }
  }

  async function dismiss(id: string): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    if (!d || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'dismiss' }
    // 要你本人同意的卡：撤下后在原位写「你已撤下」，点「知道了」才收起（裁定 #26）；其余卡照旧直接拿掉。
    if (!d.approval) remove(id)
    try {
      const res = await dismissDecision(id)
      closed.add(id)
      if (d.approval) put(res ?? { ...d, status: 'withdrawn', withdrawnBy: 'user' })
      return true
    } catch (e) {
      if (e instanceof DecisionApiError && e.code === 'decision_not_pending') {
        closed.add(id)
        toastError(decisionErrorText(e, 'decision.err.dismissFailed'))
        void load()
        return false
      }
      if (!closed.has(id)) put(d)
      toastError(decisionErrorText(e, 'decision.err.dismissFailed'))
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
    }
  }

  const settleTimers = new Map<string, ReturnType<typeof setTimeout>>()

  // 行动的提问（aq_）与工作流的等待（wp_）：没有逐条的 decision.updated 帧，靠 action.attention 叫醒后整类拉一次。
  // 帧来得密时合并成一次；手里还在等、却已不在列表里的（别处答了、行动结束作废了、行动自己往下走了）直接离场。
  function derivedRefresher(kind: string, list: () => Promise<DecisionView[]>, limit: number, onGone?: (d: DecisionView) => void) {
    let loading: Promise<void> | null = null
    let again = false
    return async function refresh(): Promise<void> {
      if (loading) {
        again = true
        return loading
      }
      loading = (async () => {
        do {
          again = false
          try {
            const g = generation
            const got = await list()
            // 换了账号：丢掉上一个账号的这份，按新账号再拉一轮。
            if (g !== generation) {
              again = true
              continue
            }
            const seen = new Set(got.map((d) => d.id))
            for (const d of got) {
              if (d?.kind === kind && typeof d.id === 'string' && visible(d)) put(d)
            }
            if (got.length < limit) {
              for (const gone of items.value.filter((x) => x.kind === kind && x.status === 'pending' && !seen.has(x.id) && !inflight.value[x.id])) {
                closed.add(gone.id)
                remove(gone.id)
                onGone?.(gone)
              }
            }
          } catch {
            // 拉不到就等下一次叫醒或重连纠偏；手里的卡保持原样。
          }
        } while (again)
      })()
      try {
        await loading
      } finally {
        loading = null
      }
    }
  }
  const refreshActionAsks = derivedRefresher('action_ask', listActionAskDecisions, ACTION_ASK_LIST_LIMIT, noteActionAskSettled)
  const refreshWorkflowDecisions = derivedRefresher('workflow', listWorkflowDecisions, WORKFLOW_LIST_LIMIT)

  /**
   * 工作流卡上的回应（批准 / 打回重写 / 继续 / 终止）。先乐观拿掉；必须写的说明没写、这一步不能这样回应时放回并提示；
   * 那一次已经有了结果（别处答了、行动自己往下走了）不放回，说一句「已经有了结果」。返回是否送达。
   */
  async function answerWorkflow(id: string, action: string, note: string): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    if (!d || d.kind !== 'workflow' || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    remove(id)
    try {
      await answerWorkflowDecision(id, action, note.trim())
      closed.add(id)
      return true
    } catch (e) {
      if (e instanceof DecisionApiError && e.code === 'decision_not_pending') {
        closed.add(id)
        toastError(t('decision.err.notPending'))
        void refreshWorkflowDecisions()
        return false
      }
      if (!closed.has(id)) put(d)
      toastError(decisionErrorText(e, 'decision.err.answerFailed'))
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
    }
  }

  // ── 智能体发起的文件清理（kind=storage_cleanup）──────────────────────────────
  // 只有本人能确认：卡上的「确认清理」「不同意」调的是存储的确认接口（与网页里的预览对话框同一套，幂等键绑在这张卡上，
  // 重复点只会执行一次）。卡不先拿掉：确认后在原位翻成结果，点「知道了」才收起；内容变了（stale）同样在原位说一句。
  // 卡上的数据就是这张清理票（storageCleanup）：结果只按票上的作业与逐项结果说，「再看一次结果」重新读这张票。
  /** 清除卡背后的接口：版本自带的优先（云版），没有就用核心网页自己的（删电脑时勾选清除的卡在核心里也要能答）。 */
  const storageCleanupApi = () => decisionsHook().storageCleanup ?? coreStorageCleanupApi
  /** 卡上那句话的来源码：只记这个浏览器里刚点出来的失败。 */
  const storageNotes = ref<Record<string, string>>({})
  /** 正在提交的是哪个按钮（confirm / reject）。 */
  const storageActing = ref<Record<string, 'confirm' | 'reject'>>({})
  /** 「再看一次结果」：正在读的卡、读失败的码。 */
  const storageRechecking = ref<Record<string, boolean>>({})
  const storageRecheckErrors = ref<Record<string, string>>({})

  async function answerStorageCleanup(id: string, action: 'confirm' | 'reject', ack = false): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    const sc = d?.storageCleanup
    const api = storageCleanupApi()
    if (!d || !sc || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    storageActing.value = { ...storageActing.value, [id]: action }
    const note = { ...storageNotes.value }
    delete note[id]
    storageNotes.value = note
    const settle = (cleanup: Cleanup, status: DecisionView['status'] = 'answered') => {
      closed.add(id)
      put({ ...d, status, answeredBy: 'user', answeredAt: new Date().toISOString(), storageCleanup: cleanup })
    }
    try {
      const got = action === 'confirm'
        ? await api.confirm(sc.id, { idempotencyKey: `card-${id}`, acknowledgeReferences: ack, mode: sc.mode })
        : await api.reject(sc.id)
      settle(got)
      return true
    } catch (e) {
      if (isOpPwCancelled(e)) return false
      const code = api.errorCode(e)
      if (code === 'storage_preview_stale') settle({ ...sc, state: 'stale' }, 'expired')
      else if (code === 'storage_preview_expired') {
        closed.add(id)
        put({ ...d, status: 'expired', storageCleanup: { ...sc, state: 'expired' } })
      } else if (code === 'storage_preview_used') {
        // 这张票已经有了结局（别的窗口确认过）：按票号读回它现在的样子。
        try {
          settle(await api.get(sc.id))
        } catch {
          storageNotes.value = { ...storageNotes.value, [id]: code }
        }
      } else storageNotes.value = { ...storageNotes.value, [id]: code }
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...storageActing.value }
      delete acting[id]
      storageActing.value = acting
    }
  }

  // ── 智能体预览出来的「移除离线电脑 / 合并到新电脑」（kind=machine_removal / machine_merge；卡号 mr_ / mg_）────────
  // 只有本人能确认：卡上的「确认」走同一道门（本人 + 操作密码，由全站的操作密码层来问），重复点只会执行一次；
  // 卡不先拿掉：确认后在原位翻成结果，点「知道了」才收起。预览在你看之前变了（stale）就在原位说一句并请智能体重新发起；
  // 电脑已经不在了（别处处理过）按「已处理」收口。卡的状态沿用决策卡自己的 status。
  /** 卡上那句话的来源码：只记这个浏览器里刚点出来的失败。 */
  const identityNotes = ref<Record<string, string>>({})
  /** 正在提交的是哪个按钮。 */
  const identityActing = ref<Record<string, 'confirm' | 'reject'>>({})

  async function answerMachineIdentity(id: string, action: 'confirm' | 'reject'): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    if (!d || (d.kind !== 'machine_removal' && d.kind !== 'machine_merge') || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    identityActing.value = { ...identityActing.value, [id]: action }
    const note = { ...identityNotes.value }
    delete note[id]
    identityNotes.value = note
    const settle = (next: DecisionView, status: DecisionView['status'] = 'answered') => {
      closed.add(id)
      put({ ...next, status, answeredBy: 'user', answeredAt: new Date().toISOString() })
    }
    try {
      const got = await answerMachineIdentityDecision(id, action)
      settle({ ...d, ...(got ?? {}), answer: got?.answer ?? action })
      return true
    } catch (e) {
      if (isOpPwCancelled(e)) return false
      const code = e instanceof MachineIdentityError ? e.code : 'network'
      if (code === 'preview_stale') settle(d, 'expired')
      else if (code === 'target_not_found' || code === 'already_merged') {
        settle({ ...d, answer: 'handled' })
        return true
      } else identityNotes.value = { ...identityNotes.value, [id]: code }
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...identityActing.value }
      delete acting[id]
      identityActing.value = acting
    }
  }

  // ── 智能体预览出来的「MCP 服务变更 / Skill 变更」（kind=mcp_change / skill_change；卡号 mc_ / sk_）────────
  // 只有本人能确认：确认前什么都不会动，重复点只会执行一次；卡不先拿掉，确认后在原位翻成结果（已完成 / 内容变了请重新发起 / 没能完成），
  // 点「知道了」才收起。预览在你看之前变了，服务端把这张卡收成「内容变了」，卡上原位说一句并请智能体重新发起。
  /** 点击后没能提交的码：只记这个浏览器里刚点出来的失败，弹浮层用。 */
  const mcpNotes = ref<Record<string, string>>({})
  /** 正在提交的是哪个按钮。 */
  const mcpActing = ref<Record<string, 'confirm' | 'reject'>>({})

  async function answerMcpChange(id: string, action: 'confirm' | 'reject'): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    if (!d || (d.kind !== 'mcp_change' && d.kind !== 'skill_change') || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    mcpActing.value = { ...mcpActing.value, [id]: action }
    const note = { ...mcpNotes.value }
    delete note[id]
    mcpNotes.value = note
    const settle = (next: DecisionView) => {
      closed.add(id)
      put({ ...next, status: 'answered', answeredBy: 'user', answeredAt: new Date().toISOString() })
    }
    try {
      const got = await answerDecision(id, action)
      settle({ ...d, ...(got ?? {}), answer: got?.answer ?? action })
      return true
    } catch (e) {
      // 服务端已经把这张卡收成结果（内容变了 / 已处理过）：按它给的现状原位翻面，不当错误弹。
      if (e instanceof DecisionApiError && e.decision && (e.code === 'decision_stale' || e.code === 'decision_not_pending')) {
        settle(e.decision)
        return true
      }
      mcpNotes.value = { ...mcpNotes.value, [id]: e instanceof DecisionApiError && e.code === 'network' ? 'network' : 'generic' }
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...mcpActing.value }
      delete acting[id]
      mcpActing.value = acting
    }
  }

  // ── 验收方案卡（kind=acceptance_plan）──────────────────────────────────────
  // 只有本人能答。卡不先拿掉：点了之后在原位翻成结果，点「知道了」才收起；方案刚改过就换成最新的那份并说一句，
  // 验收应用连不上就原位说一句、按钮留着；已经在别处答过 / 撤回的，原位收成「已处理」。
  /** 正在提交的是哪个按钮。 */
  const planActing = ref<Record<string, 'confirm' | 'reject'>>({})
  /** 卡上那句话的来源：changed = 方案刚改过 / unavailable = 验收应用连不上 / gone = 已在别处处理。 */
  const planNotes = ref<Record<string, 'changed' | 'unavailable' | 'gone' | 'started' | 'expired' | 'insufficient'>>({})
  /** 平台出图报价卡：批准时才发现灵光点不够，服务端回的差额（卡上的差额以它为准，直到收件箱刷新）。 */
  const quoteShortfall = ref<Record<string, number>>({})

  async function answerAcceptancePlan(id: string, action: 'confirm' | 'reject', redlines: string[]): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    const plan = d?.acceptancePlan
    if (!d || d.kind !== 'acceptance_plan' || !plan || d.status !== 'pending' || inflight.value[id]) return false
    inflight.value = { ...inflight.value, [id]: 'answer' }
    planActing.value = { ...planActing.value, [id]: action }
    const notes = { ...planNotes.value }
    delete notes[id]
    planNotes.value = notes
    const setNote = (n: 'changed' | 'unavailable' | 'gone') => { planNotes.value = { ...planNotes.value, [id]: n } }
    try {
      const got = await answerAcceptancePlanDecision(id, plan.confirmationId, { action, cardVersion: plan.cardVersion, digest: plan.digest, redlines })
      closed.add(id)
      put({ ...d, ...(got ?? {}), status: 'answered', answer: got?.answer ?? action, answeredBy: 'user', answeredAt: new Date().toISOString() })
      return true
    } catch (e) {
      const code = e instanceof DecisionApiError ? e.code : 'network'
      if (code === 'acceptance_plan_changed') {
        if (e instanceof DecisionApiError && e.decision?.acceptancePlan) put(e.decision)
        setNote('changed')
        void load()
      } else if (code === 'acceptance_plan_not_pending' || code === 'decision_not_pending') {
        closed.add(id)
        put({ ...d, status: 'withdrawn' })
        setNote('gone')
      } else setNote('unavailable')
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...planActing.value }
      delete acting[id]
      planActing.value = acting
    }
  }

  // ── 创作确认卡（kind=create_confirm）──────────────────────────────────────
  // 与验收方案卡同一套：只有本人能答；点了之后在原位翻成结果；刚改过就换成最新的那份并说一句；创作服务连不上就原位说一句、按钮留着。
  // 正在提交的按钮与卡上那句话沿用 planActing / planNotes（按卡号存，两种卡不会撞）。
  async function answerCreateConfirm(id: string, action: 'confirm' | 'reject', use?: 'original'): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    const cfm = d?.createConfirm
    if (!d || d.kind !== 'create_confirm' || !cfm || d.status !== 'pending' || inflight.value[id]) return false
    const g = generation
    inflight.value = { ...inflight.value, [id]: 'answer' }
    planActing.value = { ...planActing.value, [id]: action }
    const notes = { ...planNotes.value }
    delete notes[id]
    planNotes.value = notes
    const setNote = (n: 'changed' | 'unavailable' | 'gone') => { planNotes.value = { ...planNotes.value, [id]: n } }
    try {
      const got = await answerCreateConfirmDecision(id, { action, cardVersion: cfm.cardVersion, digest: cfm.digest, ...(use ? { use } : {}) })
      closed.add(id)
      put({ ...d, ...(got ?? {}), status: 'answered', answer: got?.answer ?? action, answeredBy: 'user', answeredAt: new Date().toISOString() })
      return true
    } catch (e) {
      const code = e instanceof DecisionApiError ? e.code : 'network'
      if (code === 'create_confirm_changed') {
        if (e instanceof DecisionApiError && e.decision?.createConfirm) put(e.decision)
        setNote('changed')
        void load()
      } else if (code === 'decision_not_pending') {
        closed.add(id)
        put({ ...d, status: 'withdrawn' })
        setNote('gone')
      } else setNote('unavailable')
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...planActing.value }
      delete acting[id]
      planActing.value = acting
      if (g === generation) landEnded(id)
    }
  }

  // ── 平台出图报价卡（kind=media_quote）──────────────────────────────────────
  // 与创作确认卡同一套：只有本人能答；点了之后在原位翻成结果，点「知道了」才收起。
  // 结局全部按码：批准 / 拒绝成功 → answered（answer 记 approved / rejected）；拒绝时发现已开工 → answered + 「已开始」；
  // 报价过期 → expired；刚在别处处理过 → 换成最新并说一句；灵光点不够 → 卡上换成「去买灵光点」；平台暂时连不上 → 原位说一句、按钮留着。
  async function answerMediaQuote(id: string, action: 'approve' | 'reject'): Promise<boolean> {
    const d = items.value.find((x) => x.id === id)
    const q = d?.mediaQuote
    if (!d || d.kind !== 'media_quote' || !q || d.status !== 'pending' || inflight.value[id]) return false
    const g = generation
    inflight.value = { ...inflight.value, [id]: 'answer' }
    planActing.value = { ...planActing.value, [id]: action === 'approve' ? 'confirm' : 'reject' }
    const notes = { ...planNotes.value }
    delete notes[id]
    planNotes.value = notes
    const setNote = (n: NonNullable<(typeof planNotes.value)[string]>) => { planNotes.value = { ...planNotes.value, [id]: n } }
    const settle = (patch: Partial<DecisionView>) => {
      closed.add(id)
      put({ ...d, ...patch, answeredBy: 'user', answeredAt: new Date().toISOString() })
    }
    try {
      const result = await answerMediaQuoteDecision(id, { action, requestDigest: q.requestDigest })
      settle({ status: 'answered', answer: result })
      void load()
      return true
    } catch (e) {
      const code = e instanceof DecisionApiError ? e.code : 'network'
      if (code === 'media_quote_started') {
        settle({ status: 'answered', answer: 'rejected' })
        setNote('started')
      } else if (code === 'media_quote_expired') {
        settle({ status: 'expired' })
        setNote('expired')
      } else if (code === 'media_quote_changed') {
        setNote('changed')
        void load()
      } else if (code === 'media_quote_insufficient') {
        if (e instanceof DecisionApiError && e.shortfall > 0) quoteShortfall.value = { ...quoteShortfall.value, [id]: e.shortfall }
        setNote('insufficient')
      } else if (code === 'decision_not_pending') {
        closed.add(id)
        put({ ...d, status: 'withdrawn' })
        setNote('gone')
      } else setNote('unavailable')
      return false
    } finally {
      const next = { ...inflight.value }
      delete next[id]
      inflight.value = next
      const acting = { ...planActing.value }
      delete acting[id]
      planActing.value = acting
      if (g === generation) landEnded(id)
    }
  }

  // ── DeepSeek 密钥卡（kind=agent_key.fill / agent_key.stop）──────────────────────
  // 填写卡：打开就是填写表单（版本给的，或云鸢自带的输入框）；表单的结果只用来请 relay 现问一次，卡翻成什么以 relay 读回的权威状态为准，不信框发来的消息，也不比任何序号。
  // 停止卡：点「停止使用」就是用户的确认，没有第二次确认；停的是卡上记的那一条授权（bindingId），已经退役就当成功。
  //   密钥保管应用暂时不可达时如实失败（「暂时没能停止」），状态不变，不自动补停，用户再点一次。
  //   冲突（授权刚变过）或这条授权已经不在：卡翻成「已被取代」，不自动再发新卡。
  // 终态（已完成 / 已拒绝 / 已过期 / 已被取代）只在原位说一句，点「知道了」才收起。
  /** 停止请求在路上的卡。 */
  const agentKeyActing = ref<Record<string, 'stop' | 'decline'>>({})
  /** 停止暂时没成（密钥保管应用不可达等）的卡：原位说一句，按钮还在，用户再点一次。 */
  const agentKeyStopFailed = ref<Record<string, boolean>>({})

  function settleAgentKey(id: string, status: AgentKeyDecisionStatus) {
    const d = items.value.find((x) => x.id === id)
    if (!d?.agentKey) return
    closed.add(id)
    put({ ...d, status: status === 'expired' ? 'expired' : 'answered', answeredBy: 'user', answeredAt: new Date().toISOString(), agentKey: { ...d.agentKey, status } })
  }
  function clearAgentKeyActing(id: string) {
    const acting = { ...agentKeyActing.value }
    delete acting[id]
    agentKeyActing.value = acting
  }
  function setAgentKeyStopFailed(id: string, failed: boolean) {
    const next = { ...agentKeyStopFailed.value }
    if (failed) next[id] = true
    else delete next[id]
    agentKeyStopFailed.value = next
  }

  async function stopAgentKeyCard(id: string): Promise<void> {
    const d = items.value.find((x) => x.id === id)
    const ak = d?.agentKey
    if (!d || !ak || ak.kind !== 'agent_key.stop' || ak.status !== 'pending' || d.status !== 'pending' || agentKeyActing.value[id]) return
    const bindingId = ak.target.bindingId
    if (!bindingId) return
    agentKeyActing.value = { ...agentKeyActing.value, [id]: 'stop' }
    setAgentKeyStopFailed(id, false)
    try {
      await stopAgentKey({ bindingId }, id)
      clearAgentKeyActing(id)
      settleAgentKey(id, 'completed')
    } catch (e) {
      const err = e instanceof AgentKeyError ? e : new AgentKeyError('request_unavailable')
      clearAgentKeyActing(id)
      if (err.transient) {
        const left = ak.expiresAt ? Date.parse(ak.expiresAt) - Date.now() : Infinity
        if (left <= 0) settleAgentKey(id, 'expired')
        else setAgentKeyStopFailed(id, true)
        return
      }
      if (err.code === 'conflict' || err.code === 'not_found') settleAgentKey(id, 'superseded')
      else toastError(currentAgentKeyWords(ak.agent).err[err.code === 'unauthorized' ? 'unauthorized' : 'fallback'])
    }
  }

  /** 填写卡 / 停止卡上的「暂不填写」「继续使用」：用户本人撤下这张卡，卡翻成「已拒绝」，不再自动发新卡。 */
  async function declineAgentKeyCard(id: string): Promise<void> {
    const d = items.value.find((x) => x.id === id)
    if (!d?.agentKey || d.agentKey.status !== 'pending' || d.status !== 'pending' || agentKeyActing.value[id]) return
    agentKeyActing.value = { ...agentKeyActing.value, [id]: 'decline' }
    try {
      await dismissDecision(id)
      settleAgentKey(id, 'declined')
    } catch (e) {
      if (e instanceof DecisionApiError && e.code === 'decision_not_pending') void load()
      else toastError(currentAgentKeyWords(d.agentKey.agent).err.fallback)
    } finally {
      clearAgentKeyActing(id)
    }
  }

  /**
   * 填写框报告「保存好了」之后：先请 relay 现问一次密钥保管应用（由它按「现在能不能用」收口这张卡），
   * 再读回这张卡的权威状态；已经不是待处理就按读回的翻面，还是待处理就保持原样。不看任何序号。
   */
  async function confirmAgentKeyFill(id: string): Promise<void> {
    const d = items.value.find((x) => x.id === id)
    const ak = d?.agentKey
    if (!d || !ak || ak.kind !== 'agent_key.fill' || ak.status !== 'pending') return
    try {
      await fetchKeySupport()
      const all = await listDecisions('all')
      const fresh = all.find((x) => x.id === id)
      if (fresh?.agentKey && fresh.agentKey.status !== 'pending') settleAgentKey(id, fresh.agentKey.status)
    } catch {
      // 读不到就保持原样，等 relay 推新状态。
    }
  }

  /** 再看一次结果：确认后还有没成的卡，重新读这张票（作业与逐项结果），卡面跟着翻。 */
  async function recheckStorageCleanup(id: string): Promise<void> {
    const d = items.value.find((x) => x.id === id)
    const sc = d?.storageCleanup
    const api = storageCleanupApi()
    if (!d || !sc || storageRechecking.value[id]) return
    storageRechecking.value = { ...storageRechecking.value, [id]: true }
    const errs = { ...storageRecheckErrors.value }
    delete errs[id]
    storageRecheckErrors.value = errs
    try {
      const got = await api.get(sc.id)
      const cur = items.value.find((x) => x.id === id)
      if (cur) put({ ...cur, storageCleanup: got })
    } catch (e) {
      storageRecheckErrors.value = { ...storageRecheckErrors.value, [id]: api.errorCode(e) }
    } finally {
      const next = { ...storageRechecking.value }
      delete next[id]
      storageRechecking.value = next
    }
  }

  // ── 想请你看一眼的页面 ─────────────────────────────────────────────────────
  const viewBusy = ref<Record<string, boolean>>({})
  function dropView(id: string) {
    closed.add(id)
    dropViewRecord(id)
  }
  function isViewBusy(id: string): boolean {
    return !!viewBusy.value[id]
  }
  function setViewBusy(id: string, on: boolean) {
    const next = { ...viewBusy.value }
    if (on) next[id] = true
    else delete next[id]
    viewBusy.value = next
  }

  const isBusyCode = (e: unknown): boolean => e instanceof DecisionApiError && (e.code === 'view.busy' || e.code === 'view.busy_opening')

  /** 打开失败：给一句人话；这条请求已经不在了的（已处理 / 过期 / 撤回）同时从牌堆拿掉。 */
  function viewOpenFailure(e: unknown): { text: string; drop: boolean } {
    if (!(e instanceof DecisionApiError)) return { text: debugTunnelMessage(''), drop: false }
    if (e.status === 404 || e.code === 'not_found') return { text: t('debug.err.askGone'), drop: true }
    if (e.status === 410 || e.code === 'view.gone') {
      return { text: t(e.reason === 'expired' ? 'inbox.err.viewExpired' : 'debug.err.askGone'), drop: true }
    }
    if (isBusyCode(e)) return { text: t('inbox.err.viewBusy'), drop: false }
    if (e.code === 'network') return { text: t('decision.err.network'), drop: false }
    if (e.code === 'forbidden' || (e.status === 403 && !e.code.includes('.'))) return { text: t('inbox.err.viewForbidden'), drop: false }
    // 额度、端口、机器不在线、机器版本太旧这些：沿用调试页的说法。
    return { text: debugTunnelMessage(e.code), drop: false }
  }

  // 别处正在打开同一页（409 busy）：几秒后重试，同一次点击用同一个幂等键，最终只会开一次。
  /**
   * 去看看：开好页面、进到请求里的那一页、记为已看。失败只报错，不动列表（已经不在了的除外）——用户还能再点。
   * 点击那一刻先同步开一个空窗，等页面开好再导过去：请求之后才 window.open 会被浏览器当弹窗拦掉。
   */
  const viewConnecting = ref<Record<string, boolean>>({})
  const isViewConnecting = (id: string) => !!viewConnecting.value[id]
  /** land：窗口由调用方在用户点击时开好，页面地址拿到后也由它核对并带过去（应用页的「打开调试页」）。 */
  async function openView(v: DebugAsk, path?: string, land?: (tunnel: DebugTunnel) => void): Promise<boolean> {
    if (viewsUnsupported.value || viewBusy.value[v.id]) return false
    setViewBusy(v.id, true)
    viewConnecting.value = { ...viewConnecting.value, [v.id]: false }
    const win = !land && typeof window !== 'undefined' ? window.open('', '_blank') : null
    const idempotencyKey = `open-${v.id}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
    try {
      let tries = 0
      for (;;) {
        try {
          const res = path ? await openDecision(v.id, idempotencyKey, path) : await openDecision(v.id, idempotencyKey)
          const url = res.tunnel?.enterUrl
          if (land) {
            if (res.tunnel) land(res.tunnel)
          } else if (url) {
            if (win && !win.closed) {
              win.opener = null
              win.location.href = url
            } else if (!window.open(url, '_blank', 'noopener')) {
              toastError(t('debug.ask.popupBlocked'))
            }
          } else {
            win?.close()
          }
          dropView(v.id)
          return true
        } catch (e) {
          if (isBusyCode(e) && tries < openRetry.max) {
            tries++
            await new Promise((r) => setTimeout(r, openRetry.waitMs))
            continue
          }
          throw e
        }
      }
    } catch (e) {
      win?.close()
      if (e instanceof DecisionApiError && e.code === 'ports.connecting') {
        viewConnecting.value = { ...viewConnecting.value, [v.id]: true }
        return false
      }
      const f = viewOpenFailure(e)
      toastError(f.text)
      if (f.drop) dropView(v.id)
      return false
    } finally {
      setViewBusy(v.id, false)
    }
  }
  /** 不用看了：从待看里拿掉（「调试」页的「已结束」里还查得到）。 */
  async function skipView(v: DebugAsk): Promise<boolean> {
    if (viewsUnsupported.value || viewBusy.value[v.id]) return false
    setViewBusy(v.id, true)
    try {
      await dismissDecision(v.id)
      dropView(v.id)
      return true
    } catch (e) {
      if (e instanceof DecisionApiError && (e.status === 404 || e.code === 'decision_not_pending')) {
        // 别处已经处理了（或已过期）：不放回。
        toastError(t('debug.err.askGone'))
        dropView(v.id)
      } else if (isBusyCode(e)) {
        toastError(t('inbox.err.skipBusy'))
      } else {
        toastError(decisionErrorText(e, 'decision.err.dismissFailed'))
      }
      return false
    } finally {
      setViewBusy(v.id, false)
    }
  }

  // ── 提醒真的出现在屏幕上：告诉 relay（inbox.surfaced，只带编号，不回包）────────────────────
  // 只在两处真正渲染时调用：顶栏入口为这一件播了到达提示；牌堆把这一张翻到了顶上（含窄屏深链）。
  // 页面在后台不发（转到前台再判）；服务端已经记过 surfacedAt 的不再发；标签页标题变化不算。
  let surfacedSender: ((id: string) => boolean) | null = null
  const reported = new Set<string>()
  function setSurfacedSender(fn: ((id: string) => boolean) | null) {
    surfacedSender = fn
    reported.clear()
  }
  function pageVisible(): boolean {
    return typeof document === 'undefined' || document.visibilityState === 'visible'
  }
  function reportShown(id: string): boolean {
    const r = viewRecords.value[id]
    if (!r || r.status !== 'pending' || r.surfacedAt || reported.has(id) || !pageVisible()) return false
    if (!surfacedSender || !surfacedSender(id)) return false
    reported.add(id)
    return true
  }

  // 「晚些再看」：不改状态、不同步到别的设备，只在这次打开页面期间把它排到牌堆末尾。
  // 刷新页面即恢复原来的顺序；入口上的数字照算（事还没处理）。
  const snoozed = ref<string[]>([])
  function snoozeView(id: string) {
    snoozed.value = [...snoozed.value.filter((x) => x !== id), id]
  }

  // ── 新事到达（顶栏入口播一次，不弹提示层）───────────────────────────────────
  // 新到的 = 还没提示过、仍待处理的事：
  //   - 提问、停下来的会话：这个浏览器还没提示过的；在线时推来的立刻算，离线期间错过的上线拉到列表后补提示一次，
  //     超过一天的只进入口与牌堆、不再提示；
  //   - 页面请求：看服务端——pending 且 surfacedAt 为空（与这一帧是新到还是内容更新无关），不记本机；页面在后台
  //     时先不播，转到前台再判，免得提示在没人看的地方播完了。
  // 样例（?inbox=）每次打开都要看到到达动效：不读本机记下的「提示过」。
  const surfaced = new Set<string>(config.mock && config.mockInbox ? [] : loadSurfaced())
  const arrivedViews = new Set<string>()
  const fresh = ref<FreshItem[]>([])
  function noteFresh(item: FreshItem) {
    if (item.kind === 'view') {
      const r = viewRecords.value[item.id]
      if (!r || r.status !== 'pending' || r.surfacedAt || arrivedViews.has(item.id) || !pageVisible()) return
      arrivedViews.add(item.id)
      fresh.value = [...fresh.value, item]
      return
    }
    const key = `${item.kind}:${item.key ?? item.id}`
    if (surfaced.has(key)) return
    if (Date.now() - Date.parse(item.createdAt) > CATCH_UP_MAX_AGE_MS) return
    surfaced.add(key)
    try {
      localStorage.setItem(SURFACED_KEY, JSON.stringify([...surfaced].slice(-SURFACED_MAX)))
    } catch {
      // 存不下就只在本次页面内不重复提示。
    }
    fresh.value = [...fresh.value, item]
  }
  /** 顶栏已经播过这一批：清掉并交回这一批。事还在入口与牌堆里，只是不再提示。 */
  function consumeFresh(): FreshItem[] {
    const batch = fresh.value
    fresh.value = []
    return batch
  }

  /** 当前登录账号的稳定编号（登出为空）。换了就整个清空、代次 +1（汇流 SR2-3）。 */
  // 点了按钮之后才有的结果（刚改过换成了最新的 / 暂时没连上 / 没办成的原因）：记下码的这一层直接弹浮层，
  // 不靠卡片挂着——点完翻到别的卡，结果回来照样弹。卡上的终态（已批准、已过期……）仍由卡片自己在原位显示。
  watchResultCodes(planNotes, (id, result) => {
    const kind = items.value.find((x) => x.id === id)?.kind
    if (!kind || (result !== 'changed' && result !== 'unavailable')) return null
    const code = `${kind}_${result}`
    const key = ERROR_KEYS[code] ?? accountOptions().errorKeys?.[code]
    if (!key) return null
    return result === 'unavailable' ? { text: t(key), tone: 'error' } : { text: t(key) }
  })
  const storageErrorText = (code: string) => storageCleanupApi().errorText(code)
  watchResultCodes(storageNotes, (_id, code) => ({ text: storageErrorText(code), tone: 'error' }))
  watchResultCodes(storageRecheckErrors, (_id, code) => ({ text: storageErrorText(code), tone: 'error' }))
  watchResultCodes(identityNotes, (_id, code) => ({ text: machineIdentityErrorText(new MachineIdentityError(code)), tone: 'error' }))
  watchResultCodes(mcpNotes, (_id, code) => ({ text: t(code === 'network' ? 'mcpc.err.network' : 'mcpc.err.generic'), tone: 'error' }))
  watchResultCodes(accessNotes, (_id, code) => {
    const words = accessDecisionMessages[locale.value]
    const key = (`note.${code}` as AccessMessageKey) in words ? (`note.${code}` as AccessMessageKey) : 'note.failed'
    return { text: words[key], tone: code === 'gone' ? 'info' : 'error' }
  })

  function setActor(id: string) {
    if (id === actorId) return
    actorId = id
    reset()
  }

  function reset() {
    generation++
    loadsInFlight = 0
    loading.value = false
    items.value = []
    loaded.value = false
    loadFailed.value = false
    inflight.value = {}
    agentKeyActing.value = {}
    agentKeyStopFailed.value = {}
    closed.clear()
    viewRecords.value = {}
    touched.clear()
    viewsUnsupported.value = false
    viewBusy.value = {}
    viewConnecting.value = {}
    reported.clear()
    arrivedViews.clear()
    snoozed.value = []
    fresh.value = []
    accessNotes.value = {}
    accessActing.value = {}
    accessSettling.value = []
    accessFetch.clear()
    accessAgain.clear()
    accessIncomplete.value = false
    unavailableSources.value = []
    planActing.value = {}
    planNotes.value = {}
    itemTouched.clear()
    endedInFlight.clear()
    pendingSwitches.clear()
    undelivered.value = []
    for (const timer of settleTimers.values()) clearTimeout(timer)
    settleTimers.clear()
  }

  return {
    items, deckCards, pending, count, isExpired, acknowledge, retryApproval, loaded, loadFailed, loading, load, applyUpdate, forget, isBusy, answer, dismiss, reset, isViewConnecting,
    views, viewCount, viewsUnsupported, isViewBusy, openView, skipView, setSurfacedSender, reportShown,
    snoozed, snoozeView, fresh, noteFresh, consumeFresh,
    accessNotes, accessActing, accessSettling, answerAccess, refreshAccess, acknowledgeAccess, setActor, accessIncomplete,
    agentKeyActing, agentKeyStopFailed, stopAgentKeyCard, declineAgentKeyCard, confirmAgentKeyFill,
    identityNotes, identityActing, answerMachineIdentity,
    mcpNotes, mcpActing, answerMcpChange,
    planActing, planNotes, quoteShortfall, answerAcceptancePlan, answerCreateConfirm, answerMediaQuote, unavailableSources,
    storageNotes, storageActing, answerStorageCleanup, storageRechecking, storageRecheckErrors, recheckStorageCleanup,
    refreshActionAsks, refreshWorkflowDecisions, answerWorkflow, undelivered, actionAskSettled, notePermissionSwitchResult,
  }
})
