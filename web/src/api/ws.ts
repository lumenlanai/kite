import { deliveryFailureMessage } from '../util/deliveryFailure'
import { PAGE_ID } from './pageIdentity'
import type { Pinia } from 'pinia'
import { t } from '../i18n'
import { laneStartedNotice } from '../util/laneStartedCopy'
import { useConnStore } from '../stores/conn'
import { useDirStore } from '../stores/dir'
import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { useNotifyStore } from '../stores/notify'
import { useAttachStore } from '../stores/attach'
import { realtimeFrame, realtimeMockOpen, realtimeOpen, terminalObserver, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useWebVersionStore } from '../stores/webVersion'
import { useActionAlertsStore } from '../stores/actionAlerts'
import { useWorkflowPushStore } from '../stores/workflowPush'
import { useActionAttentionStore } from '../stores/actionAttention'
import { useDecisionsStore } from '../stores/decisions'
import { useConvStore, type SnapshotWindow } from '../stores/conv'
import { useSessionDraftsStore } from '../stores/sessionDrafts'
import { useStagedStore } from '../stores/staged'
import { useGroupsStore } from '../stores/groups'
import { useBotsStore } from '../stores/bots'
import { useDeliveriesStore } from '../stores/deliveries'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { getLastTerminalSize } from './termSize'
import { useGitStatusStore, GIT_EXEC_TIMEOUT_MS } from '../stores/gitStatus'
import { useContainersStore } from '../stores/containers'
import { useAgentQuotaStore } from '../stores/agentQuota'
import { useAgentReadinessStore } from '../stores/agentReadiness'
import { useSessionPhaseStore } from '../stores/sessionPhase'
import { useSessionWatchlistStore } from '../stores/sessionWatchlist'
import { toast } from '../composables/useToast'
import { menuAnswerFailureMessage } from '../util/menuAnswerFailure'
import type { AdminOpenResult, AdminOutput, ContainerState, AgentQuotaRequest, AgentQuotaResponse, DirListResponse, Frame, WebVersion, GitStatusResponse, GitExecResponse, GitExecOp, DecisionView, FlowRunEvent, ReviewResolved, SessionCommandResponse, SessionError, SessionHistoryPage, SessionHistoryWindow, SessionKillResult, SessionPermissionSwitch, SessionPurpose, SessionStarted, TermMenu, TermSize, TermInputResult, TermMenuResult, ConvAnswer, ConvAnswerResult, ConvDelta, ConvEdit, ConvSubtaskProcess, ConvSnapshot, ConvSnapshotDenied, SessionDraftChanged, StagedList, TermDelivered, SessionPhase, SessionWatchlist, GroupEvent, BotEvent, FileTreeDelta, FileTreeUnwatch } from '../wire/events'
import { CapBotsV1, CapGroupsV1, SESSION_KIND_SHELL, SESSION_KIND_SSH } from '../wire/events'
import { decodeTermOutputBinary, encodeTermInputBinary } from '../wire/binary'
import { TermAckThrottle } from '../util/termAckThrottle'
import { isDeviceReply, isInputNoticeCode, isMouseReport, mouseReportKind } from '../util/termReports'
import type { FleetAgents, FleetDelta, FleetSnapshot } from '../wire/view'
import { config } from './config'
import { mockRunOptionRejection } from './validationFlags'
import { mockLightAction } from './mockLightAction'
import { acceptsKiteNotificationFrames } from './notifyAuthority'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'

// initialWinMock —— Windows 多盘 mock 形态的开关（`?winmock=1` / `?winmock=pre`）。
//
// 🔴 **必须在模块加载时取**，与 config.mock 同一时机：路由进入 /session 之后会把 query
// 整个清掉（location.search 变成空串），等到 requestDirList 被调用时再读就永远是 null。
// 这条是真踩到的——支给用户的那个链接因此打开就是普通 mock，而视觉门当时用
// addInitScript 注入 window 变量，绕开了用户真正会走的这条路，一点没照出来。
/** 点选的结局：applied=按键已写进终端；failed 带原因码；unconfirmed=等不到那台电脑的回应。 */
export interface MenuOutcome {
  /** forwarded：原生提问已经不在，答案作为一条消息进了对话的送达队列（卡片自己会显示送达到哪一步）。 */
  result: 'applied' | 'failed' | 'unconfirmed' | 'forwarded'
  reason?: string
  deliveryId?: string
}
/** 打开授权终端的结果：ok=false 时 code 是 relay 的错误码，或 no_reply（没等到回应）。 */
export interface AdminOpenOutcome {
  ok: boolean
  code?: string
}
/** 等回执的上限：旧 relay / 旧 daemon 不回，超过它就按「没有收到回应」交给调用方。 */
const MENU_RESULT_WAIT_MS = 8000
// 提问卡作答等结局：必须大于 relay 等 daemon 的 30 秒（它又大于 daemon 整次驱动的 20 秒），外层不能先放弃。
const CONV_ANSWER_WAIT_MS = 40_000
/** 打开授权终端等回执的上限：relay 要先过操作密码门、再让那台电脑准备好，超过它就按「没有回应」交给调用方。 */
const ADMIN_OPEN_WAIT_MS = 15_000
/** 授权终端一帧按键解码后的字节上限（relay 与那台电脑都只认这个大小以内的帧）。 */
const ADMIN_INPUT_CHUNK = 256

const initialWinMock = import.meta.env.DEV
  ? new URLSearchParams(window.location.search).get('winmock')
  : null
// initialQuotaDemo —— 支给用户看的智能体额度形态（`?quotaDemo=low|critical|out|stale|unsupported|unavailable|normal`，
// 同 winmock：必须在模块加载时取。mock 没有真连接，带上它时顺带标成已连接，额度才会去取。
const initialQuotaDemo = import.meta.env.DEV
  ? new URLSearchParams(window.location.search).get('quotaDemo')
  : null
import { SessionHistoryWindows } from './sessionHistoryWindows'
import { dropMockBlocker } from './machinePurposesMock'
import { TermMouseCoalescer } from '../util/termMouseCoalescer'
import { viewingSession } from '../util/viewingSession'
import { announceAppEvent, announceAppsChanged, announceFlowRun } from '../apps/flowRuns'
import { CapAppEventsV1, TypeAppEvent, TypeAppsChanged, type AppEvent } from '../wire/apps'
import { resolveNotifyTarget } from '../lib/notifyTarget'

// ?sessionSync=reloadFail 用：每个会话已经取过几次最新一窗（只在 dev mock 下读写）。
const mockSnapshotCalls = new Map<string, number>()
// mockFeed 不在此静态 import——改 init() 里条件动态 import，让 prod（config.mock 死常量 false）
// 把 mockFeed 种子数据从产物 tree-shake 掉。

// term.ack 每会话最小发送间隔：coalescer 每 rAF flush 一次（~60/s），按 100ms 节流到
// ≤10/s；帧极小（~40B），上行开销可忽略，同时让 relay 在途账本足够及时。
const TERM_ACK_MIN_INTERVAL_MS = 100

// 浏览器发送缓冲超过这个字节数就算网络卡顿：鼠标移动先不往里塞，只留最新一条。
const MOUSE_SEND_BUFFER_LIMIT = 16 * 1024

// 输入没送到时给用户看的原因：按原因分开措辞，不拿「请确认连接」去概括所有情形。
type InputNoticeKind = 'notSent' | 'unconfirmed' | 'offline' | 'tooFast' | 'writeFailed' | 'pasteUnavailable' | 'rejected'
const INPUT_NOTICE_KEYS = {
  notSent: 'err.ws.inputUnavailable',
  unconfirmed: 'err.ws.inputUnconfirmed',
  offline: 'err.ws.inputOffline',
  tooFast: 'err.ws.inputTooFast',
  writeFailed: 'err.ws.inputWriteFailed',
  pasteUnavailable: 'term.input.paste_unavailable',
  rejected: 'err.ws.inputRejected',
} as const

// relay / daemon 回的失败原因 → 提示种类。null = 不提示（会话已结束：终端本来就显示「已结束」，不是故障）。
function inputNoticeKindOf(reason: string | undefined): InputNoticeKind | null {
  switch (reason) {
    case 'session_unavailable':
    case 'session_ended':
      return null
    case 'machine_offline':
      return 'offline'
    case 'input_queue_full':
      return 'tooFast'
    case 'write_failed':
      return 'writeFailed'
    case 'paste_unavailable':
      return 'pasteUnavailable'
    default:
      return 'rejected'
  }
}

// KiteSocket 是 web ↔ relay 的单一连接：上行收快照 + agent 事件流，下行发命令。
// mock 模式下不开真连接，send* 直接驱动本地 store（便于离线对齐原型）。
export class KiteSocket {
  private ws: WebSocket | null = null
  private pinia!: Pinia
  private retry = 0
  /** 这个页面里连上过一次了：之后的 onopen 都是重连（运营确认检查只在重连时做，启动检查由 App 负责）。 */
  private openedBefore = false
  private closedByUser = false
  // 连接代次：disconnect 时递增，作废还没建成的 connect。
  private epoch = 0
  private timer: ReturnType<typeof setTimeout> | null = null
  private historyWindows = new SessionHistoryWindows({
    send: (frame) => this.send(frame),
    applyInitial: (sessionId, frames, newestSeq) => this.session.applyHistoryWindowState(sessionId, frames, newestSeq),
    applyNewer: (sessionId, frames, newestSeq) => this.session.applyHistoryWindowState(sessionId, frames, newestSeq),
    applyState: (sessionId, state, omitted) => this.session.applyHistoryStateSnapshot(sessionId, state, omitted),
    replaceVisibleHistory: (sessionId, pages) => this.session.replaceHistoryWindowPages(sessionId, pages),
    applyLive: (frame) => this.session.applyEvent(frame),
  })

  // 点选在等结局：requestId → 收到 term.menu.result（或等不到）时把结局交给调用方。
  private menuPending = new Map<string, { sessionId: string; resolve: (o: MenuOutcome) => void; timer: ReturnType<typeof setTimeout> }>()
  // 打开授权终端在等回执：requestId → 收到 admin.open.result（或等不到）时把结果交给调用方。
  private adminOpenPending = new Map<string, { runId: string; resolve: (r: AdminOpenOutcome) => void; timer: ReturnType<typeof setTimeout> }>()
  private adminOutputListeners = new Set<(o: AdminOutput) => void>()
  private adminDetachedListeners = new Set<(runId: string) => void>()
  // 提问卡作答在等结局：requestId → 收到 conv.answer.result（或等不到）时把结局交给调用方。
  private convAnswerPending = new Map<string, { sessionId: string; resolve: (o: MenuOutcome) => void; timer: ReturnType<typeof setTimeout> }>()
  private nativeInputPending = new Map<string, { sessionId: string; snapshot: string; seq: number; own?: string; timer: ReturnType<typeof setTimeout> }>()
  // 输入没送到的提示：按 (会话, 原因) 记「已提示」，同一故障在恢复前只弹一次。
  // 恢复 = 会话重新可用、连接重连成功，或这个会话有输入被确认写进了终端；不是等一段时间。
  private inputNoticed = new Set<string>()
  private noticeInputFailure(sessionId: string | undefined, kind: InputNoticeKind | null) {
    if (!kind) return
    const key = `${sessionId ?? ''}:${kind}`
    if (this.inputNoticed.has(key)) return
    this.inputNoticed.add(key)
    toast(t(INPUT_NOTICE_KEYS[kind]))
  }
  /** 故障恢复：清掉「已提示」，之后再失败会重新提示。不传会话 = 全部清（重连成功时）。 */
  resetInputNotices(sessionId?: string) {
    if (sessionId === undefined) {
      this.inputNoticed.clear()
      return
    }
    for (const key of this.inputNoticed) if (key.startsWith(`${sessionId}:`)) this.inputNoticed.delete(key)
  }
  /**
   * 会话挂起（电脑暂时连不上）时用户敲了键：本地不发，按原因提示一次。
   * 鼠标与终端自己的应答不是用户的输入，调用方不要拿它们来问。
   */
  noteTermInputBlocked(sessionId: string, reason: 'machine_offline') {
    this.noticeInputFailure(sessionId, inputNoticeKindOf(reason))
  }
  // 鼠标移动合并（一帧只发最后一条）。按下、松开、滚轮不进这里，键盘更不进。
  private mouseMoves = new TermMouseCoalescer({
    send: (sessionId, data) => void this.sendTermInputNow(sessionId, data),
    // 会话已结束 / 挂起了就不发：待发的那条移动没有意义。
    wanted: (sessionId) => this.session.isRunning(sessionId),
    // 浏览器发送缓冲堆着（网络卡顿）就先不塞，别让积压的鼠标挤掉卡顿期间敲的键。
    canSend: () => !this.ws || (this.ws.bufferedAmount ?? 0) < MOUSE_SEND_BUFFER_LIMIT,
  })
  private failNativeInput(requestId: string) {
    const pending = this.nativeInputPending.get(requestId)
    if (!pending) return
    clearTimeout(pending.timer)
    this.nativeInputPending.delete(requestId)
    this.session.recoverNativeInput(pending.sessionId, pending.snapshot, { kind: 'unconfirmed', seq: pending.seq, own: pending.own })
    this.noticeInputFailure(pending.sessionId, 'unconfirmed')
  }

  init(pinia: Pinia) {
    this.pinia = pinia
    // PTY watch 集上报：终端订阅集合变化即同步全量上报 relay，
    // relay 只向本连接投递被观看会话的 PTY 字节。同步（不去抖）保证「上报 watch → 请求快照」在同一
    // 控制面 FIFO 上先后有序（快照后的 live 帧不被门控误拦）；连发重集由 sendTermWatch 内容去重压噪。
    this.session.setTermWatchNotify(() => this.sendTermWatch())
    // Physical fleet/API deletion also invalidates the raw history LRU and any
    // in-flight request. This makes a late history.window unsolicited and safe.
    this.session.setSessionForgetNotify((sessionId) => this.historyWindows.forget(sessionId))
    // 对话视图（轻松模式）的订阅与快照请求：store 自己不碰连接，由这里接线。mock 下没有真连接，快照由演示服务直接回。
    this.conv.setTransport({
      watch: (ids) => this.sendConvWatch(ids),
      requestSnapshot: (sessionId, requestId, window) => this.requestConvSnapshot(sessionId, requestId, window),
    })
    // 用 import.meta.env.DEV（Vite 在 prod 编译期替换为 false）守门动态 import：prod 下整块是
    // 静态死代码 → Rollup 连 mockFeed chunk 都不产出（config.mock 是函数调用结果、非常量，单靠它
    // 无法消除该 import）。dev 下 config.mock 仍决定是否真注入。
    if (import.meta.env.DEV && config.mock) {
      void import('./mockStaged').then(({ setMockStagedSink }) => setMockStagedSink((l) => this.staged.apply(l)))
      void import('./mockChat').then(({ setMockConvSink }) =>
        setMockConvSink({ event: (ev) => this.conv.onEvent(ev), snapshot: (snap) => this.conv.onSnapshot(snap) }),
      )
      void import('./mockFeed').then(({ seedMock }) => {
        seedMock(this.fleet, this.session)
        // ?mockFleet=history（仅 dev）：重度账号——快照只带最近的已结束会话，较早的按页取。
        if (config.mockFleet.startsWith('history')) void import('./mockSessionHistory').then((m) => m.seedHistory(this.fleet))
        // 支给用户看额度的链接（?quotaDemo=…）：mock 没有真连接，标成已连接额度才会去取。
        if (initialQuotaDemo) this.conn.markConnected()
      })
      // mock 下补一次在途接入拉取（= 真连接 onopen 的 attach.refresh 对应物）：mock 无 WS onopen，
      // 缺这步 PiP 在离线原型与 E2E 恒空。
      if (surfaceVisible(SURFACE.attach)) void this.attach.refresh()
      realtimeMockOpen(this.pinia)
      // 等你决定：mock 下同样拉一次（走 api/decisions 的 mock 分支），让离线原型与视觉门看得到。
      void this.decisions.load()
      // 想请你看一眼的页面：mock 没有真连接，展示回报走一个会回声的假发送口（与 relay 一样：记下 surfacedAt 再广播
      // decision.updated），并把发出的编号记进 sessionStorage 供验收断言。
      void import('./mockFeed').then(({ mockDecisionsApi }) => {
        this.decisions.setSurfacedSender((id) => {
          try {
            const key = 'kite.validation.surfacedSent'
            sessionStorage.setItem(key, JSON.stringify([...JSON.parse(sessionStorage.getItem(key) ?? '[]'), id]))
          } catch {
            /* 记不下就不记，只影响验收断言 */
          }
          void mockDecisionsApi.surface(id).then((d) => d && this.decisions.applyUpdate(d))
          return true
        })
      })
      return
    }
    void this.connect()
  }

  // 上一次已上报的 watch 集（连接内内容去重）。null = 本连接尚未上报过任何集合——与空集的 key ''
  // 区分开（评审修①：若哨兵也用 ''，新连接无终端订阅时的空集会被去重吞掉，relay 侧保持「未声明」
  // 全量转发，门控对空闲标签页完全失效、且行为与注释宣称相反）。
  private lastTermWatchSent: string | null = null

  // sendTermWatch 全量上报当前观看集（幂等全集语义，抗乱序/丢步进）。socket 未开时静默跳过——onopen
  // 会补一次全量（lastTermWatchSent 已在 onopen 复位为 null，首报必发）。
  private sendTermWatch() {
    if (this.ws?.readyState !== WebSocket.OPEN) return
    const sids = this.session.watchedTermSids().sort()
    const key = sids.join('\n')
    if (key === this.lastTermWatchSent) return
    this.lastTermWatchSent = key
    this.send({ type: 'term.watch', payload: { sessionIds: sids } })
  }

  // git.exec 结果等待表：reqId → resolve，git.exec.response 帧到达时唤醒对应 Promise。
  private gitExecWaiters = new Map<string, (resp: GitExecResponse) => void>()
  private sessionStartListeners = new Set<(outcome: SessionStarted | SessionError) => void>()
  private sessionKillListeners = new Set<(result: SessionKillResult) => void>()
  private fileTreeDeltaListeners = new Set<(delta: FileTreeDelta) => void>()

  newSessionRequestID(prefix = 'start'): string {
    const random = globalThis.crypto?.randomUUID?.() ?? `${Date.now()}-${Math.random().toString(36).slice(2)}`
    return `${prefix}-${random}`
  }

  onSessionStartOutcome(listener: (outcome: SessionStarted | SessionError) => void): () => void {
    this.sessionStartListeners.add(listener)
    return () => this.sessionStartListeners.delete(listener)
  }

  /** 目录的增量到了（订阅过的目录有文件增删改，或监听被收回）。 */
  onFileTreeDelta(listener: (delta: FileTreeDelta) => void): () => void {
    this.fileTreeDeltaListeners.add(listener)
    return () => this.fileTreeDeltaListeners.delete(listener)
  }

  /** 退订一个目录的增量；没连上就算了（连接断开时电脑那边会放掉全部订阅）。 */
  sendFileTreeUnwatch(payload: FileTreeUnwatch) {
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'file.tree.unwatch', payload })
  }

  onSessionKillResult(listener: (result: SessionKillResult) => void): () => void {
    this.sessionKillListeners.add(listener)
    return () => this.sessionKillListeners.delete(listener)
  }

  // disconnect：登出时主动断开（防自动重连），让控制台回到未连接态。
  disconnect() {
    this.closedByUser = true
    // 换代：还在取 token 的那次 connect 回来后不再建连，旧连接上残留的帧也不再分发。
    this.epoch++
    if (this.timer) {
      clearTimeout(this.timer)
      this.timer = null
    }
    if (this.ws) {
      this.ws.onclose = null
      this.ws.onmessage = null
      this.ws.onopen = null
      this.ws.onerror = null
      this.ws.close()
      this.ws = null
    }
    // 主动断开也标连接面为离线（登出回到未连接态，Topbar 不再显「在线」）。
    this.markTransportDisconnected()
    this.session.clearNativeInputJournal()
  }

  // reconnect：换了登录身份（A→B）时用——断开旧身份的连接，再以当前身份重新连上。
  reconnect() {
    this.disconnect()
    void this.connect()
  }

  // 一条 web WS 是 relay quota pending 的关联边界。连接一断，旧 reqId 已不可能在新连接
  // 收到终态；同步撤销浏览器在途态，才能让 onopen→conn.connected 的轮询 watcher 立即重试。
  private markTransportDisconnected() {
    for (const requestId of this.nativeInputPending.keys()) this.failNativeInput(requestId)
    this.agentQuota.cancelInFlightForDisconnect()
    this.historyWindows.disconnected()
    this.session.resetTurnConnectionState()
    this.conn.markDisconnected()
  }

  private get fleet() {
    return useFleetStore(this.pinia)
  }
  private get session() {
    return useSessionStore(this.pinia)
  }
  private get dir() {
    return useDirStore(this.pinia)
  }
  private get gitStat() {
    return useGitStatusStore(this.pinia)
  }
  private get containers() {
    return useContainersStore(this.pinia)
  }
  private get agentQuota() {
    return useAgentQuotaStore(this.pinia)
  }
  private get conn() {
    return useConnStore(this.pinia)
  }
  private get notify() {
    return useNotifyStore(this.pinia)
  }
  private get attach() {
    return useAttachStore(this.pinia)
  }
  private get accessGate() {
    return useUsageGate(this.pinia)
  }
  private get webVersion() {
    return useWebVersionStore(this.pinia)
  }
  private get actionAlerts() {
    return useActionAlertsStore(this.pinia)
  }
  private get actionAttention() {
    return useActionAttentionStore(this.pinia)
  }
  private get workflowPush() {
    return useWorkflowPushStore(this.pinia)
  }
  private get conv() {
    return useConvStore(this.pinia)
  }
  private get sessionDrafts() {
    return useSessionDraftsStore(this.pinia)
  }
  private get staged() {
    return useStagedStore(this.pinia)
  }
  private get groups() {
    return useGroupsStore(this.pinia)
  }
  private get bots() {
    return useBotsStore(this.pinia)
  }
  private get deliveries() {
    return useDeliveriesStore(this.pinia)
  }
  private get decisions() {
    return useDecisionsStore(this.pinia)
  }

  private async connect() {
    this.closedByUser = false
    const epoch = this.epoch
    // 浏览器 WebSocket 不能设 Authorization 头：把 account JWT 经 ?token= 带上，
    // relay 的 bearerToken 从 query 兜底读取（与 REST 同一鉴权）。无 token 则不发起连接。
    let url: string
    try {
      const token = await accessToken()
      const u = new URL(config.wsURL, location.origin)
      u.searchParams.set('token', token)
      u.searchParams.set('notificationCategories', 'session')
      // 二进制 PTY 子流协商：开关开时连接 query 带 termBinary=1，relay 据此与本连接走
      // 二进制（仅当对端 daemon 也协商了二进制才真发二进制，否则回落 base64 JSON——web 两路都能解，零回归）。
      if (config.termBinary) u.searchParams.set('termBinary', '1')
      // 会话分页声明：relay 据此只推没结束的会话 + 最近几条已结束的（较早的按页取），并用 session.removed 通知删除。
      u.searchParams.set('sessionPaging', '1')
      u.searchParams.set('fleetDelta', '1')
      // 端到端流控声明：本端会对已消费（真正写入 xterm）的终端字节回 term.ack，
      // relay 据此做在途封顶——弱链路下不再让陈旧帧在内核缓冲堆成秒级（回显卡死 + 10s 写超时杀连接根因）。
      u.searchParams.set('termAck', '1')
      // 新 web 具备 watch 全集语义：relay 在 addWeb 前就以空集初始化，消除首帧
      // term.watch 到达前 legacy fail-open 短暂观看全部在跑会话的窗口。
      u.searchParams.set('termWatch', '1')
      // 声明认得页面类待决项（kind=view）：relay 只给声明了的连接发这类 decision.updated 帧，
      // 也只受理它们回报的 inbox.surfaced。旧标签页不声明，就收不到它们不认识的帧。
      // conv.stored.v1：认得「库里首屏 + 要尾页」；不声明的连接由 relay 按电脑端整窗应答。
      u.searchParams.set('caps', ['decision-kinds', CapGroupsV1, CapBotsV1, 'conv.stored.v1', CapAppEventsV1].join(','))
      url = u.toString()
    } catch {
      // 取不到 token（未登录 / 会话失效）→ 不连，交由登录门处理。
      return
    }
    // 取 token 期间断开或换了身份：这次连接作废。
    if (epoch !== this.epoch) return
    let sock: WebSocket
    try {
      sock = new WebSocket(url)
      // 收 BinaryMessage（PTY output 二进制帧）时以 ArrayBuffer 拿到原始字节。
      sock.binaryType = 'arraybuffer'
    } catch {
      this.scheduleReconnect()
      return
    }
    this.ws = sock
    // 每个回调只管自己这条连接：断开 / 换了身份之后，旧连接上迟到的事件一律不动新连接。
    const live = () => this.ws === sock && epoch === this.epoch
    sock.onopen = () => {
      if (!live()) return
      this.retry = 0
      this.fleet.resetAgentCache()
      // 连上 → 标连接面为在线（Topbar 收起断连指示、机群解除 stale 降级）。
      this.conn.markConnected()
      // watch 集全量上报：新连接在 relay 侧无 watch 态（默认全量转发），有终端在看
      // 时立即上报收窄；无终端时也发空集（明确「本连接暂不看任何 PTY」，压掉无谓字节）。
      // 复位为 null（非 ''）：空集 key 也是 ''，用 null 哨兵保证重连后首报必发（评审修①）。
      this.lastTermWatchSent = null
      this.sendTermWatch()
      // 断线期选中的 headless 会话没有 TerminalView 可在重连后补发，在此重试最新窗口。
      // TUI 不在此发，仍由组件保证 watch → snapshot → history 顺序。
      this.historyWindows.connected()
      // 端到端流控：新连接在 relay 侧是全新账本，复位本地 ack 去重态，
      // 让首次 flush 立即发 ack（尽快 engage 在途封顶）。
      this.termAck.reset()
      // 对话视图：新连接在 relay 侧没有订阅，重发订阅并为在看的会话重新取快照（断线期间漏掉的内容靠快照补齐）。
      this.lastConvWatchSent = null
      this.conv.resync()
      this.staged.resync()
      this.groups.resync()
      this.bots.resync()
      // 通知未读计数 DB 权威纠偏（fleet-authoritative 教训）：每次（重）连即主动 refetch
      // /unread-count，治跨 relay 重启 / 重连期间漏收 notification.* 帧导致的 stale 角标。
      if (acceptsKiteNotificationFrames()) {
        void this.notify.refreshUnread()
        if (this.notify.open) void this.notify.loadActive()
      }
      // 在途接入纠偏（同 notify 三段式）：治漏收 attach.closed 帧导致的幽灵 PiP。
      // 等你授权的单条请求在「等你决定」里，随 decisions 的重连重拉一起纠偏。
      void this.attach.refresh()
      // 版本自己连上时要做的事（公网：密钥请求、运营确认、发布页的纠偏）。
      realtimeOpen({ reconnect: this.openedBefore, pinia: this.pinia })
      // 连接建好之前装好的应用收不到通知：首次连上和重连都让顶栏重读一次应用列表。
      announceAppsChanged()
      // 断线期间的运行更新收不到了：让开着的应用自己按第几版补取。
      if (this.openedBefore) {
        announceFlowRun(null)
        announceAppEvent(null)
      }
      this.openedBefore = true
      // 重连成功 = 连接类故障恢复：之后再失败要重新提示。
      this.resetInputNotices()
      void this.accessGate.refetch()
      // 等你决定：待决项持久在 relay，每次（重）连整个拉一次纠偏——断线期间漏收的
      // decision.updated（别处答了 / 撤下 / 到期 / 新问的）都靠这一下补齐。
      // 想请你看一眼的页面也在同一份列表里（kind=all）。
      void this.decisions.load()
      // 展示回报（inbox.surfaced）只在连接开着时才发得出去；断开时清掉，重连后再按渲染判断。
      this.decisions.setSurfacedSender((id) => this.send({ type: 'inbox.surfaced', payload: { id } }))
    }
    sock.onmessage = (ev) => {
      if (!live()) return
      // 二进制子流：ArrayBuffer = PTY output 二进制帧，走 dispatchBinary（去 base64 直喂 xterm）；
      // 字符串 = JSON 控制面/事件帧，走 dispatch。relay 仅给协商了二进制的连接发 BinaryMessage，否则全是 JSON。
      if (typeof ev.data === 'string') this.dispatch(ev.data)
      else this.dispatchBinary(ev.data as ArrayBuffer)
    }
    sock.onclose = () => {
      if (!live()) return
      this.decisions.setSurfacedSender(null)
      this.mouseMoves.drop() // 挂着的鼠标移动没有意义了，不带到下一条连接上
      // 断开 → 标连接面离线（断连超阈由 conn store 自行降级机群为 stale；红线 G1：诚实可见）。
      this.markTransportDisconnected()
      if (!this.closedByUser) this.scheduleReconnect()
    }
    sock.onerror = () => {
      if (live()) sock.close()
    }
  }

  private scheduleReconnect() {
    const delay = Math.min(1000 * 2 ** this.retry, 30000)
    this.retry++
    if (this.timer) clearTimeout(this.timer)
    this.timer = setTimeout(() => void this.connect(), delay)
  }

  private dispatch(raw: string) {
    let f: Frame
    try {
      f = JSON.parse(raw)
    } catch {
      return
    }
    if (f.type === 'term.delivered') {
      const result = f.payload as TermDelivered
      // 提示只给发起这次发送的那一页：智能体、系统发起的和别的页面发起的结果不弹。
      const mine = result.origin?.kind === 'page' && result.origin.pageId === PAGE_ID
      if (result.outcome === 'failed' && mine) toast(deliveryFailureMessage(result.reason))
    }
    // 授权终端的三种下行帧：不进会话流、不记录内容。
    if (f.type === 'admin.open.result') {
      const r = f.payload as AdminOpenResult
      const pending = this.adminOpenPending.get(r.requestId)
      if (pending && pending.runId === r.runId) {
        clearTimeout(pending.timer)
        this.adminOpenPending.delete(r.requestId)
        pending.resolve({ ok: r.ok, ...(r.code ? { code: r.code } : {}) })
      }
      return
    }
    if (f.type === 'admin.output') {
      const o = f.payload as AdminOutput
      for (const listener of this.adminOutputListeners) listener(o)
      return
    }
    if (f.type === 'admin.detached') {
      const runId = (f.payload as { runId?: string })?.runId
      if (runId) for (const listener of this.adminDetachedListeners) listener(runId)
      return
    }
    if (f.type === 'term.menu.result') {
      const r = f.payload as TermMenuResult
      const pending = this.menuPending.get(r.requestId)
      if (pending && pending.sessionId === r.sessionId) {
        clearTimeout(pending.timer)
        this.menuPending.delete(r.requestId)
        pending.resolve({ result: r.result, reason: r.reason })
      }
      return
    }
    if (f.type === 'conv.answer.result') {
      const r = f.payload as ConvAnswerResult
      const pending = this.convAnswerPending.get(r.requestId)
      if (pending && pending.sessionId === r.sessionId) {
        clearTimeout(pending.timer)
        this.convAnswerPending.delete(r.requestId)
        // applied=已交给那台电脑去填，收卡以记录为准；stopped=填到一半停手，已填的留在终端里。
        pending.resolve(r.result === 'applied' ? { result: 'applied' } : { result: 'failed', reason: r.result === 'stopped' ? 'stopped' : r.reason })
      }
      return
    }
    if (f.type === 'term.input.result') {
      const result = f.payload as TermInputResult
      if (!result.requestId) {
        // 单键 / 鼠标没送到的告知：只发给敲键的这一页，不带编号、不写进会话历史。
        if (result.result === 'failed') {
          const kind = inputNoticeKindOf(result.reason)
          if (kind) this.session.recoverNativeInput(result.sessionId, undefined, { kind: 'notSent' })
          this.noticeInputFailure(result.sessionId, kind)
        }
        return
      }
      const pending = this.nativeInputPending.get(result.requestId)
      if (pending && pending.sessionId === result.sessionId) {
        clearTimeout(pending.timer)
        this.nativeInputPending.delete(result.requestId)
        if (result.result === 'written') {
          this.resetInputNotices(result.sessionId)
        } else {
          const kind = result.result === 'failed' ? 'notSent' : 'unconfirmed'
          this.session.recoverNativeInput(result.sessionId, pending.snapshot, { kind, seq: pending.seq, own: pending.own })
          this.noticeInputFailure(result.sessionId, result.result === 'failed' ? inputNoticeKindOf(result.reason) : 'unconfirmed')
        }
      }
      return
    }
    // 输入没送到不是会话级错误：新版本的 relay / daemon 不再推它，旧的还会推——一律不显示，
    // 不亮红横幅、不写错误行（真送不到时，发起的那一页会按原因收到自己的提示）。
    if (f.type === 'session.error' && isInputNoticeCode((f.payload as SessionError).code)) return
    if (f.type === 'session.started' || f.type === 'session.error') {
      const outcome = f.payload as SessionStarted | SessionError
      for (const listener of this.sessionStartListeners) listener(outcome)
    } else if (f.type === 'session.kill.result') {
      const result = f.payload as SessionKillResult
      for (const listener of this.sessionKillListeners) listener(result)
    }
    switch (f.type) {
      case 'fleet.snapshot':
        {
          const snapshot = f.payload as FleetSnapshot
          this.fleet.applySnapshot(snapshot)
          // fleet 是跨重连的父会话权威态：补偿漏收 done/suspended，并清掉其它标签页已删除会话的子项。
          // 快照只带一部分已结束会话，按「快照 + 已加载的已结束会话」整体对账；删除另有 session.removed 明说。
          this.session.reconcileFleetSessions(this.fleet.sessions)
          this.session.reconcileKillSessions(this.fleet.sessions)
        }
        break
      case 'fleet.delta':
        this.fleet.applyDelta(f.payload as FleetDelta)
        this.session.reconcileFleetSessions(this.fleet.sessions)
        this.session.reconcileKillSessions(this.fleet.sessions)
        break
      case 'fleet.agents':
        this.fleet.applyAgents(f.payload as FleetAgents)
        this.session.reconcileFleetSessions(this.fleet.sessions)
        this.session.reconcileKillSessions(this.fleet.sessions)
        break
      case 'fleet.same':
        this.fleet.markSame()
        this.session.reconcileFleetSessions(this.fleet.sessions)
        this.session.reconcileKillSessions(this.fleet.sessions)
        break
      case 'container.state':
        this.containers.apply(f.payload as ContainerState)
        break
      case 'session.removed': {
        // 某个会话被物理删除（可能是别的标签页 / 设备删的）：已加载的列表里同步拿掉，并清它的子项状态。
        const sid = (f.payload as { sessionId?: string } | undefined)?.sessionId
        if (sid) {
          this.fleet.removeSession(sid)
          this.session.forgetSession(sid)
        }
        break
      }
      case 'session.history.page':
        this.onHistoryPage(f.payload as SessionHistoryPage)
        break
      case 'session.history.window':
        this.historyWindows.receive(f.payload as SessionHistoryWindow)
        break
      case 'dir.list.response':
        this.dir.applyResponse(f.payload as DirListResponse)
        break
      case 'git.status.response':
        // 会话工作区 git 状态卡：按 sessionId+reqId 关联落 gitStatus store。
        this.gitStat.applyResponse(f.payload as GitStatusResponse)
        break
      case 'git.exec.response': {
        // 受控 git 写命令执行结果：按 reqId 唤醒等待方（requestGitExec 的 Promise）。
        const resp = f.payload as GitExecResponse
        const waiter = this.gitExecWaiters.get(resp.reqId)
        if (waiter) {
          this.gitExecWaiters.delete(resp.reqId)
          waiter(resp)
        }
        break
      }
      case 'agent.quota.response':
        // 智能体订阅额度（AC-05～AC-07）：按 reqId 回灌 machine+vendor 缓存；
        // 失败保留旧真值/stale 由 store 统一处理。
        this.agentQuota.applyResponse(f.payload as AgentQuotaResponse)
        break
      case 'agent.readiness':
        // DeepSeek 就绪检查结果：每台电脑 × 每个入口只留最新一份，整份替换。
        useAgentReadinessStore().apply(f.payload)
        break
      case 'session.phase':
        // 对话阶段只由服务端的状态机决定，网页只读。
        useSessionPhaseStore().applyPhase(f.payload as SessionPhase)
        break
      case 'session.watchlist':
        // 成员在等的观察与定时器：按 rev 取新，迟到的旧帧丢弃。
        useSessionWatchlistStore().apply(f.payload as SessionWatchlist)
        break
      case 'session.kill.result':
        // Command acknowledgement only. session.done / fleet.snapshot remains authoritative close.
        this.session.applyKillResult(f.payload as SessionKillResult)
        break
      case 'session.permission_switch':
        this.session.applyPermissionSwitch(f.payload as SessionPermissionSwitch)
        break
      case 'web.version':
        // 线上网页版本 / 最低兼容版本：每次（重）连都会来一帧，网页拿自己的构建版本比，决定提不提示刷新。
        this.webVersion.apply(f.payload as WebVersion)
        break
      case 'notification.new':
        {
          const item = f.payload as Parameters<typeof this.notify.applyNew>[0]
          // 通知面板交给平台之后云鸢不再往面板收条目。
          const intoPanel = acceptsKiteNotificationFrames()
          if (!intoPanel) break
          // 在线新通知：乐观插入 + 角标 +1；真未读数随后由 unread-count 帧 / 重连纠偏。
          this.notify.applyNew(item)
          // 回执：告诉 relay 这条到了这个网页。
          if (item?.id) this.send({ type: 'notification.received', payload: { id: item.id } })
          if (!intoPanel) break
          // 完成提醒此前只让铃铛角标静默 +1，用户盯着其它会话时仍像“什么都没收到”。
          // 仅信息类 turn.done 加轻量 toast；审批/提问已有专用卡，避免双重打扰。
          // 页面在前台、而且这一轮就在你正看着的对话里：不弹（铃铛照常）；页面在后台交给系统通知。
          if (item.notifType === 'turn.done' && document.visibilityState === 'visible') {
            const target = resolveNotifyTarget({ ...item, type: item.notifType })?.target
            const sid = target && target.kind === 'session' ? target.sessionId : ''
            if (sid && sid === viewingSession()) break
            toast([item.title, item.body].filter(Boolean).join(' · '))
          }
          // 行动里开了新的分路：和分路结束一样值得一句提示，文字按当前界面语言现拼。
          if (item.notifType === 'session.lane_started') {
            const lane = laneStartedNotice(item.payload)
            toast(lane ? `${lane.title} · ${lane.body}` : [item.title, item.body].filter(Boolean).join(' · '))
          }
          // 行动里有人在等你拍板：这件事以一张卡进「等你决定」（action.attention 叫醒决策牌堆去拉），
          // 顶栏入口播到达提示、铃铛里留这条通知；不再另弹提示条。导航红点乐观 +1，权威值由下一次 refresh 纠正。
          if (item.notifType === 'action.decision_requested') {
            this.actionAttention.noteDecisionRequested()
          }
          // 行动跑完了也要说一声：它可能跑了几十分钟，用户不会一直盯着。
          if (item.notifType === 'action.settled') {
            void this.actionAttention.refresh()
            toast([item.title, item.body].filter(Boolean).join(' · '))
          }
        }
        break
      case 'action.progress':
        // 「这个行动动了」：只说该看了，正文以读接口为准。
        // 推送丢了只是慢一点（低频兜底刷新仍在），不会据一条过期推送渲染出错误状态。
        {
          const payload = f.payload as {
            projectId?: string
            revision?: number
            state?: string
            done?: number
            total?: number
          }
          if (typeof payload?.projectId === 'string' && payload.projectId.trim()) {
            this.actionAlerts.progressed({
              projectId: payload.projectId,
              revision: payload.revision ?? 0,
              state: payload.state ?? '',
              done: payload.done ?? 0,
              total: payload.total ?? 0,
            })
          }
        }
        break
      case 'action.attention':
        this.actionAttention.apply(f.payload as { waiting?: number; projectIds?: string[] })
        // 行动的提问出现 / 被答 / 被作废、工作流行动停下来等你 / 等待结束，都会推这一帧：
        // 「等你决定」里这两类卡据此各拉一次（新卡进牌堆时顶栏入口照常播到达提示）。
        void this.decisions.refreshActionAsks()
        void this.decisions.refreshWorkflowDecisions()
        break
      case 'workflow.updated':
        // 受控工作流行动刚落过库：只带标识与状态，面板据此回源。
        {
          const payload = f.payload as { runId?: string; status?: string; version?: number }
          if (typeof payload?.runId === 'string' && payload.runId.trim()) {
            this.workflowPush.updated({
              runId: payload.runId,
              status: payload.status ?? '',
              version: payload.version ?? 0,
            })
            // 等人的那一刻红点要跟着动（权威值由 refresh 纠正）。
            if (payload.status === 'waiting_user' || payload.status === 'awaiting_approval') {
              void this.actionAttention.refresh()
            }
          }
        }
        break
      case 'notification.unread-count':
        if (!acceptsKiteNotificationFrames()) break
        // 权威未读计数纠偏（DB 权威，整体覆盖治 stale）。
        this.notify.applyUnread(f.payload as Parameters<typeof this.notify.applyUnread>[0])
        break
      case 'notification.read-state':
        if (!acceptsKiteNotificationFrames()) break
        // 同账号 App/Web 任一端已读：条目范围 + 权威未读在同一帧内收敛。
        this.notify.applyReadState(f.payload as Parameters<typeof this.notify.applyReadState>[0])
        break
      case 'authz.pending-new':
      case 'attach.pending-new':
      case 'attach.request.resolved':
        // 跨机待授权、智能体接入请求的到达与终结。这两类请求在「等你决定」里，
        // 卡的增删只认 decision.updated；这几帧照收不误（服务端契约没动），这里不再往任何 store 里写。
        break
      case 'delegation.updated':
        // 委派任务状态变更。**这一帧现在没有消费者**：
        // 委派页已退役，它的任务记录并进了审计，而审计是按需拉取的只读投影，不吃乐观 upsert。
        // 帧本身照收不误——服务端契约一个字没动，这里只是不再往任何 store 里写。
        break
      case 'attach.closed':
        // 接入被收回 / TTL 到期 / 远端断开：拆对应 PiP。
        this.attach.applyClosed(f.payload as Parameters<typeof this.attach.applyClosed>[0])
        break
      case 'file.tree.delta':
        for (const listener of [...this.fileTreeDeltaListeners]) listener(f.payload as FileTreeDelta)
        break
      case 'file.tree.response':
      case 'file.stat.response':
      case 'file.put.init.response':
      case 'file.put.result':
      case 'file.get.response':
      case 'file.op.result':
      case 'file.read.response':
      case 'file.write.response':
      case 'session.changes.response':
      case 'session.command.response':
      case 'session.file-diff.response':
        // 远程文件中转 + 在线读写：按 reqId 解出对应 pending Promise。
        this.resolveFile((f.payload as { reqId?: string })?.reqId, f.payload)
        break
      case 'term.size':
        // PTY 权威尺寸通告：他端 resize 的抄送（relay 已排除本连接回声）
        // → 记权威行列 + 本端让位 follower（TerminalView 据 store 响应钉行列/缩放，不再 fit-上报打乒乓）。
        this.session.applyTermSize(f.payload as TermSize)
        break
      case 'term.menu':
        // CLI 选项菜单旁路探测：直播态，喂独立 per-session ref（非 reactive transcript——
        // 菜单是叠加输入辅助，进 rows 会与终端字节流打架）。Options 空 = 菜单消失，清 chips。
        this.session.applyTermMenu(f.payload as TermMenu)
        break
      case 'conv.event':
        // 对话页的直播变化：由 conv store 按版本折进条目表，缺口会自己重取快照。
        this.conv.onEvent(f.payload as ConvDelta)
        break
      case 'conv.snapshot':
        this.conv.onSnapshot(f.payload as ConvSnapshot)
        break
      case 'session.draft':
        // 某个对话的草稿有了 / 没了（本账号的另一台设备或标签页改的）：会话卡片上的「草稿」小标据此更新。
        this.sessionDrafts.applyFrame(f.payload as SessionDraftChanged)
        break
      case 'group.event':
        // 群聊的一次变化：整群 / 成员 / 话题 / 发言 / 群文件 / 群被删除；旧的由 store 按 rev 丢弃。
        this.groups.applyEvent(f.payload as GroupEvent)
        break
      case 'bot.event':
        // 自动化的一次变化：自动化本身 / 一次运行 / 被删除；旧的由 store 按 rev 丢弃。
        this.bots.applyEvent(f.payload as BotEvent)
        break
      case 'session.staged':
        // 忙时暂存列表：整份推送，版本更旧的由 store 丢弃。
        this.staged.apply(f.payload as StagedList)
        break
      case 'conv.edit':
        // 「这一次编辑」的差异原文：按请求编号认回复。
        this.resolveFile((f.payload as ConvEdit).requestId, f.payload)
        break
      case 'conv.subtask.process':
        // 子任务自己的过程：按请求编号认回复。
        this.resolveFile((f.payload as ConvSubtaskProcess).requestId, f.payload)
        break
      case 'conv.snapshot.denied':
        // 取快照被拒（限流 / 正忙）：store 按退避重发，用尽后给「重试」。
        this.conv.onSnapshotDenied(f.payload as ConvSnapshotDenied)
        break
      case 'term.delivered':
        // 消息送达回执：气泡与「等待送达」提示条据此更新。
        this.deliveries.applyDelivered(f.payload as TermDelivered)
        break
      case 'review.resolved':
        // 评审已终结：别处答复了同一件事，「等你决定」里也拿掉（其它终态以 decision.updated 为准）。
        {
          const resolved = f.payload as ReviewResolved
          if (resolved?.status === 'answered' && resolved.reqId) this.decisions.forget(resolved.reqId)
        }
        break
      case 'flow.run':
        announceFlowRun((f.payload as FlowRunEvent).missed ? null : (f.payload as FlowRunEvent))
        break
      case TypeAppEvent:
        announceAppEvent(f.payload as AppEvent)
        break
      case TypeAppsChanged:
        announceAppsChanged()
        break
      case 'decision.updated':
        // 待决项变化：pending 插入/更新，其它状态从「等你决定」拿掉，会话页评审卡同步收。
        this.decisions.applyUpdate(f.payload as DecisionView)
        break
      default: {
        // 版本插件只能接手 PLUGIN_FRAMES 里那几种（公网：云服务器状态、密钥请求、发布），登记时已核过；其余交给会话流。
        if (f.type === this.accessGate.stateFrame) {
          void this.accessGate.refetch()
          break
        }
        const own = realtimeFrame(f.type)
        if (own) own(f.payload, this.pinia)
        else if (!this.historyWindows.bufferLive(f)) this.session.applyEvent(f)
      }
    }
  }

  // ── 远程文件中转：promise 式 reqId 配对，控制帧走 wire、字节走 OSS/HTTP（见 api/files.ts）──
  private filePending = new Map<string, { resolve: (v: unknown) => void; timer: ReturnType<typeof setTimeout> }>()

  private resolveFile(reqId: string | undefined, payload: unknown) {
    if (!reqId) return
    const p = this.filePending.get(reqId)
    if (!p) return
    clearTimeout(p.timer)
    this.filePending.delete(reqId)
    p.resolve(payload)
  }

  // sendFileRequest 发一个文件控制帧并等其 reqId 对应的响应（超时拒绝，不挂死）。
  //
  // timeoutMs 默认 30s——列树 / 整理 / 小文件预览都是秒级的事，等更久只是让用户对着转圈。
  // 但「远程机器先把字节推上对象存储、再回地址」这类请求（大文件取走、媒体在线播放）本身就是
  // 按上行带宽计的分钟级动作：一个 400MB 的包在家用上行上要走好几分钟。30s 掐在这里，用户看到的
  // 是「请求超时」，而那台机器其实还在老老实实地传——所以这类调用点自己传更长的窗口。
  // 上界仍受 relay 侧来源记录 TTL（10 分钟）约束，不能开得比它还长，否则响应回来也认不出主人了。
  sendFileRequest<R>(
    type: Frame['type'],
    payload: Record<string, unknown> & { reqId: string },
    timeoutMs = 30_000,
  ): Promise<R> {
    return new Promise<R>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.filePending.delete(payload.reqId)
        reject(new Error(t('err.ws.timeout')))
      }, timeoutMs)
      this.filePending.set(payload.reqId, { resolve: resolve as (v: unknown) => void, timer })
      if (import.meta.env.DEV && config.mock) {
        clearTimeout(timer)
        this.filePending.delete(payload.reqId)
        // dev-only mock 文件响应（M3）：覆盖文件树 / 富预览读，供离线演示 / E2E 打真 FilePreview 组件闭环；
        // 写 / 上传 / 下载仍不支持（预览无需）。真模式走 daemon 字节旁路，本分支零参与。
        void (async () => {
          try {
            const { mockFileTree, mockFileRead, mockFileStat } = await import('./mockFiles')
            if (type === 'file.tree.request') return resolve(mockFileTree(payload as never) as R)
            if (type === 'file.read.request') return resolve(mockFileRead(payload as never) as R)
            if (type === 'file.stat.request') return resolve(mockFileStat(payload as never) as R)
            const chat = await import('./mockChat')
            if (type === 'session.changes.request') return resolve(chat.mockSessionChanges(payload as never) as R)
            if (type === 'session.file-diff.request') return resolve(chat.mockSessionFileDiff(payload as never) as R)
            reject(new Error('mock file ops are not supported')) // i18n-allow: 只在 dev 的 mock 分支抛出，生产构建会摇掉
          } catch (e) {
            reject(e instanceof Error ? e : new Error(String(e)))
          }
        })()
        return
      }
      this.send({ type, payload })
    })
  }

  // 对话命令（目前只有 DeepSeek 对话的 /mcp）：由会话所在电脑就地执行并回结果，不经过排队、立即发送、强制送达，也不开模型轮次。
  // 照 session.changes 的请求应答写法；15 秒没有回包（或没连上）按「没能读到」处理，由界面用浮层说明。
  async runSessionCommand(sessionId: string, text: string): Promise<SessionCommandResponse> {
    const reqId = globalThis.crypto?.randomUUID?.() ?? `sc_${Date.now()}_${Math.round(Math.random() * 1e9)}`
    try {
      return await this.sendFileRequest<SessionCommandResponse>('session.command.request', { reqId, sessionId, text }, 15_000)
    } catch {
      return { reqId, sessionId, state: 'unavailable', reason: 'daemon_timeout', args: '' }
    }
  }

  // 二进制 PTY output 帧：解头取 sessionId/seq/字节，推给订阅本终端的 TerminalView term.write
  // （去 base64 直喂 xterm）。坏帧丢弃不污染终端。无订阅者（未点开该终端）时 store 内部丢弃（实时流）。
  private dispatchBinary(buf: ArrayBuffer) {
    const out = decodeTermOutputBinary(new Uint8Array(buf))
    if (!out) return
    // 记每会话最近收到的 seq——TerminalView 真正把字节写入 xterm（coalescer flush）后
    // 以此值回 term.ack，relay 据此推进在途账本（端到端流控）。
    this.termAck.noteRecv(out.sessionId, out.seq)
    this.session.applyTermOutputBytes(out.sessionId, out.data, out.seq)
  }

  // ── 端到端流控 ack──
  // 「已消费」口径 = 字节真正写入 xterm（TerminalView coalescer flush / 快照应用后调），而非收到即 ack——
  // 后台标签页 rAF 暂停时自然停 ack → relay 在途封顶自动暂停该会话推流（省流量），聚焦回来缺口自愈补最新屏。
  private termAck = new TermAckThrottle(
    (sessionId, seq) => this.send({ type: 'term.ack', payload: { sessionId, seq } }),
    TERM_ACK_MIN_INTERVAL_MS,
  )

  ackTermConsumed(sessionId: string) {
    if (import.meta.env.DEV && config.mock) return
    this.termAck.consumed(sessionId)
  }

  // legacy 旧 relay 页只消费当前一页，绝不再根据 hasMore 自动拉尽。
  // 新主路是按字节的 history.window：首次两页，接近上沿才取更旧一页。
  private onHistoryPage(page: SessionHistoryPage) {
    if (!page || !page.sessionId) return
    this.session.applyHistoryPage(page.sessionId, page.frames ?? [], page.nextSeq ?? 0)
  }

  // 返回帧是否已经交给浏览器 WS。生命周期乐观态只能在 true 时推进：断线窗口里本地把 Enter
  // 当成新一轮、但 relay 根本没收到时，会留下永不回声的 optimistic generation，进而把重连后
  // 到达的合法 turn.done 错判成旧轮，让子智能体继续显示 active。
  private send(f: Frame): boolean {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      try {
        this.ws.send(JSON.stringify(f))
        return true
      } catch {
        return false
      }
    }
    return false
  }

  // 发一条二进制帧：PTY input 走 BinaryMessage（去 base64）。仅协商了二进制时调用。
  private sendBinary(buf: Uint8Array): boolean {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      try {
        this.ws.send(buf)
        return true
      } catch {
        return false
      }
    }
    return false
  }

  // ── 下行命令（组件调用）──

  // 起一个新会话（路由键 machineId，会话尚未诞生）。mock 分支造一个本地 session 演示。
  // initialPrompt：随 session.start 下发，daemon 起 PTY 后按既有
  // initialPromptDelay 自动敲进终端（观察路镜像会话带初始任务用；relay 原样透传）。
  // permissionMode（机器级「各 agent 默认权限档」）：vendor 专属档位串，daemon 按档位表翻启动参数；
  // 普通 web 自报值会由 relay 覆盖成机器权威配置；唯一例外 attended 只会收窄，用于 Attach 观察会话。
  // purpose：这个会话是来干什么的。目前只有记忆治理这一种；
  // 🔴 自报的不作数——relay 会核一遍（机器与智能体必须就是该账号配的记忆智能体），
  // 核不过就清空：会话照起，只是不会被算成一次整理。
  startSession(machineId: string, agent: string, workspace: string, model?: string, initialPrompt?: string, permissionMode?: string, transport?: 'pty' | 'acp', requestId?: string, purpose?: SessionPurpose, effort?: string, attachments?: string[]) {
    // 发起新会话即清掉上一次起会话失败的横幅：本轮还没结果，不该挂着旧错误。
    this.session.clearStartupBanner()
    if (import.meta.env.DEV && config.mock) {
      const rejected = mockRunOptionRejection(model, effort)
      if (rejected) {
        const outcome: SessionError = { requestId, machineId, code: rejected, message: 'rejected' }
        for (const listener of this.sessionStartListeners) listener(outcome)
        return undefined
      }
      const sid = 's_' + Math.random().toString(36).slice(2, 8)
      const now = new Date().toISOString()
      this.fleet.upsertSession({
        id: sid,
        machineId,
        agent,
        vendor: agent === 'codex' ? 'codex' : agent === 'opencode' ? 'opencode' : 'claude-code',
        workspace,
        running: true,
        ...(model ? { model } : {}),
        ...mockLightAction(sid, agent),
        startedAt: now,
        updatedAt: now,
      })
      const outcome = { requestId, sessionId: sid, machineId, agent, vendor: agent, workspace, ...(model ? { model } : {}) }
      this.session.applyEvent({ type: 'session.started', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
      this.fleet.selectSession(sid)
      // mock 无 daemon：初始任务同 sendTermInput 记进 __kiteTermInputLog，统一 E2E 断言面。
      if (initialPrompt) this.logMockTermInput(sid, initialPrompt)
      return sid
    }
    // [残影修·出生即对宽度] 带上缓存的真实终端尺寸，让 daemon PTY 出生即对宽度、免初始 80×24→真实宽度跳变
    // （残影根因）。首个会话尚无缓存 → 不带、daemon 回落 80×24（向后兼容）。
    const correlatedRequestID = requestId ?? this.newSessionRequestID()
    terminalObserver().startAttempt(machineId, correlatedRequestID)
    if (!this.send({
      type: 'session.start',
      payload: {
        machineId,
        requestId: correlatedRequestID,
        agent,
        workspace,
        model,
        ...(initialPrompt || attachments?.length ? { initialPrompt: initialPrompt || "", initialDeliveryId: correlatedRequestID } : {}),
        ...(attachments?.length ? { attachments } : {}),
        ...(permissionMode ? { permissionMode } : {}),
        ...(transport ? { transport } : {}),
        ...(purpose ? { purpose } : {}),
        ...(effort ? { effort } : {}),
        ...(getLastTerminalSize() ?? {}),
      },
    })) {
      const outcome: SessionError = { requestId: correlatedRequestID, machineId, code: 'send_failed', message: t('err.ws.startNotSent') }
      this.session.applyEvent({ type: 'session.error', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
    }
    return undefined
  }

  // 开一个远端原生 shell 终端：kind=shell 的 session.start（agent/model 不带）。
  // relay 据 kind 走 shell 专属安全闸（owner-only + scope 含 shell + 审计）；daemon 起登录 shell 进 PTY。
  // workspace 可选（空则 daemon 回落默认工作区）。mock 分支造一个本地 shell 会话演示。
  // 返回值：mock 分支返回新会话 id（供接入观察 PiP 绑定镜像会话）；真连回 undefined
  // （会话 id 随后经 session.started 到达，观察路由 attach store 追踪最新会话绑定）。
  // initialPrompt：同 startSession——shell 会话的「初始命令」，daemon 同一注入机制。
  openShell(machineId: string, workspace: string, initialPrompt?: string, requestId?: string, shellProfile?: 'cmd' | 'powershell'): string | undefined {
    // 同 startSession：起新 shell 会话即清旧的起会话失败横幅。
    this.session.clearStartupBanner()
    if (import.meta.env.DEV && config.mock) {
      const sid = 's_' + Math.random().toString(36).slice(2, 8)
      const now = new Date().toISOString()
      this.fleet.upsertSession({
        id: sid,
        machineId,
        agent: 'shell',
        vendor: 'shell',
        workspace,
        tui: true,
        kind: SESSION_KIND_SHELL,
        running: true,
        ...mockLightAction(sid, ''), // 终端没有标题：和真实会话一样走列表的兜底名，不把内部的 shell 当名字
        startedAt: now,
        updatedAt: now,
      })
      const outcome = { requestId, sessionId: sid, machineId, agent: 'shell', vendor: 'shell', workspace }
      this.session.applyEvent({ type: 'session.started', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
      this.fleet.selectSession(sid)
      if (initialPrompt) this.logMockTermInput(sid, initialPrompt)
      return sid
    }
    // [残影修·出生即对宽度] 同 startSession：shell 也带上缓存的真实终端尺寸，PTY 出生即对宽度。
    const correlatedRequestID = requestId ?? this.newSessionRequestID()
    terminalObserver().startAttempt(machineId, correlatedRequestID)
    if (!this.send({
      type: 'session.start',
      payload: {
        machineId,
        requestId: correlatedRequestID,
        agent: '',
        workspace,
        kind: SESSION_KIND_SHELL,
        ...(shellProfile ? { shellProfile } : {}),
        ...(initialPrompt ? { initialPrompt } : {}),
        ...(getLastTerminalSize() ?? {}),
      },
    })) {
      const outcome: SessionError = { requestId: correlatedRequestID, machineId, code: 'send_failed', message: t('err.ws.startNotSent') }
      this.session.applyEvent({ type: 'session.error', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
    }
    return undefined
  }

  // 开一个服务器的终端（kind=ssh）：字节经 relay 直连服务器，不经过任何 daemon，所以 machineId 为空、改带 serverId。
  // 终端字节沿用 term.* 帧，其余行为与 openShell 一致。同一台服务器每点一次「打开终端」都新开一个，不接回已有的。
  // mock 分支每次造一个本地会话演示。
  openSSH(serverId: string, requestId?: string): string | undefined {
    return this.openRelayTerminal(SESSION_KIND_SSH, serverId, requestId)
  }

  // 开一台团队主机的终端（kind=shell + serverId，machineId 为空）：字节经 relay 到主机代理，同样不经过 daemon。
  // serverId 是主机资产编号，由团队版传入；行为与 openSSH 一致（每次新开）。
  openHostShell(serverId: string, requestId?: string): string | undefined {
    return this.openRelayTerminal(SESSION_KIND_SHELL, serverId, requestId)
  }

  private openRelayTerminal(kind: typeof SESSION_KIND_SSH | typeof SESSION_KIND_SHELL, serverId: string, requestId?: string): string | undefined {
    this.session.clearStartupBanner()
    if (import.meta.env.DEV && config.mock) {
      const sid = 's_' + Math.random().toString(36).slice(2, 8)
      const now = new Date().toISOString()
      this.fleet.upsertSession({
        id: sid,
        machineId: '',
        serverId,
        agent: 'shell',
        vendor: 'shell',
        workspace: '',
        tui: true,
        kind,
        running: true,
        ...mockLightAction(sid, ''),
        startedAt: now,
        updatedAt: now,
      })
      const outcome = { requestId, sessionId: sid, machineId: '', agent: 'shell', vendor: 'shell', workspace: '' }
      this.session.applyEvent({ type: 'session.started', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
      this.fleet.selectSession(sid)
      return sid
    }
    const correlatedRequestID = requestId ?? this.newSessionRequestID()
    if (!this.send({
      type: 'session.start',
      payload: {
        machineId: '',
        serverId,
        requestId: correlatedRequestID,
        agent: '',
        workspace: '',
        kind,
        ...(getLastTerminalSize() ?? {}),
      },
    })) {
      const outcome: SessionError = { requestId: correlatedRequestID, machineId: '', code: 'send_failed', message: t('err.ws.startNotSent') }
      this.session.applyEvent({ type: 'session.error', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
    }
    return undefined
  }

  // 用容器开对话：只带 containerId、不带 machineId（两个都带会被拒）；停止的容器由 relay 唤醒，工作区固定在 /workspace，agent 取这台容器的。
  // 受理后容器经 container.state 进入准备中；前提不满足（已有一台在用、一键使用暂停……）回 session.error（带码）。
  // mock 分支演示两种结果：被拒（回码），受理（稍后给一个会话号）；不造真会话。
  openContainer(containerId: string, requestId?: string): void {
    this.session.clearStartupBanner()
    const correlatedRequestID = requestId ?? this.newSessionRequestID()
    if (import.meta.env.DEV && config.mock) {
      void import('./containersUiMock').then(({ mockStartContainer }) => {
        const r = mockStartContainer(containerId)
        if (!r.code) {
          // ?mockSession=1：受理后稍等一下会话「起来」，演示里用来走通「跳到新对话」与「会话属于这台容器」（默认不造，免得夹具页被跳走）。
          if (new URLSearchParams(location.search).get('mockSession') !== '1') return
          setTimeout(() => {
            const started: SessionStarted = { requestId: correlatedRequestID, sessionId: `s_mock_${containerId}`, machineId: '', agent: '', vendor: '', workspace: '' }
            for (const listener of this.sessionStartListeners) listener(started)
          }, 300)
          return
        }
        const outcome: SessionError = { requestId: correlatedRequestID, machineId: '', code: r.code, message: r.code }
        for (const listener of this.sessionStartListeners) listener(outcome)
      })
      return
    }
    if (!this.send({
      type: 'session.start',
      payload: {
        machineId: '',
        containerId,
        requestId: correlatedRequestID,
        agent: '',
        workspace: '',
        ...(getLastTerminalSize() ?? {}),
      },
    })) {
      const outcome: SessionError = { requestId: correlatedRequestID, machineId: '', code: 'send_failed', message: t('err.ws.startNotSent') }
      this.session.applyEvent({ type: 'session.error', payload: outcome })
      for (const listener of this.sessionStartListeners) listener(outcome)
    }
  }

  // mock 专用：把「本应进 PTY 的写入」记到 window.__kiteTermInputLog，供真 Chrome E2E 断言（仅 DEV+mock）。
  private logMockTermInput(sessionId: string, data: string) {
    try {
      const w = window as unknown as { __kiteTermInputLog?: { sessionId: string; data: string }[] }
      ;(w.__kiteTermInputLog ??= []).push({ sessionId, data })
    } catch {
      /* 无 window（SSR/测试）忽略 */
    }
  }

  // stop 只中断当前 turn（会话存活、可续）。
  sendStop(sessionId: string) {
    if (import.meta.env.DEV && config.mock) {
      this.session.running[sessionId] = false
      // 对话视图的演示：按约定回一条带 stop 的状态（合成帧）。
      void import('./mockChat').then((m) => m.mockOnStop(sessionId))
      return
    }
    this.send({ type: 'session.stop', payload: { sessionId } })
  }

  // 点开 headless 会话时按需预热最近两个反向历史窗口；relay 建连不再主动回放 running
  // 会话，旧 history.page 的 hasMore 也不再自动拉尽。TUI 的顺序由下方 snapshot 链负责。
  requestHistory(sessionId: string) {
    if (!sessionId) return
    const fleetSess = this.fleet.sessions.find((s) => s.id === sessionId)
    // TUI 要求严格恢复顺序：watch → snapshot → history，由 requestTermSnapshot
    // 在快照入队后发起预热。headless 无 snapshot 链，选中即预热。
    if (fleetSess?.tui) return
    if (import.meta.env.DEV && config.mock) return // mock 无 relay 历史
    this.historyWindows.warmHeadless(sessionId)
  }

  prefetchOlderHistory(sessionId: string, ratioFromTop: number) {
    if (sessionId) this.historyWindows.prefetchOlder(sessionId, ratioFromTop)
  }

  restoreLatestHistory(sessionId: string) {
    if (sessionId) this.historyWindows.restoreLatest(sessionId)
  }

  // 请求列某机器某目录的子目录（工作区目录浏览器）。path 空=家目录起点。
  // 生成 reqId 占位 loading；relay 路由给 daemon，响应经 dir.list.response 回灌 dir store。
  requestDirList(machineId: string, path = '', mode?: 'git') {
    if (!machineId) return
    const reqId = (crypto.randomUUID?.() ?? `d_${Date.now()}_${Math.round(Math.random() * 1e6)}`)
    this.dir.begin(reqId)
    if (import.meta.env.DEV && config.mock) {
      // E2E 响应黑洞注入口：置 window.__KITE_MOCK_DIR_BLACKHOLE__=true 后 mock 不回
      // dir.list.response（begin 已置 loading）——供真 Chrome E2E 取证 8s 超时诚实降级路径。
      // prod 摇树（config.mock 死常量），零泄漏面。
      if ((window as unknown as { __KITE_MOCK_DIR_BLACKHOLE__?: boolean }).__KITE_MOCK_DIR_BLACKHOLE__) return
      // Windows 多盘形态注入口：置 window.__KITE_MOCK_DIR_WINDOWS__=true 后
      // mock 回一台 Windows 机的真实形态——家目录在 C:，另有 D:/E: 两个固定盘上的仓，外加
      // 盘符列表。旧版 daemon 只扫家目录所在的那一个盘，这一屏里 D:/E: 的仓一条都没有。
      // ?winmock=1 让这一屏能直接用一个链接支到人眼前，不必先在控制台里注入变量；
      // ?winmock=pre 回**修复前**的形态（默认扫描根恒为家目录、响应不带盘符）——视觉门的
      // before/ 需要它：并排看到「以前这一屏只有 C 盘」才是这一版真正的证据。
      const winMock = (window as unknown as { __KITE_MOCK_DIR_WINDOWS__?: boolean }).__KITE_MOCK_DIR_WINDOWS__
        || initialWinMock !== null
      const winPre = initialWinMock === 'pre'
      if (winMock) {
        if (mode === 'git' && winPre) {
          this.dir.applyResponse({
            reqId,
            machineId,
            path: 'C:\\Users\\me',
            entries: [],
            // 修复前：默认扫描根只有家目录，D:/E: 上的仓一条都扫不到；响应也不带盘符。
            repos: [
              { name: 'kite', path: 'C:\\Users\\me\\Projects\\kite' },
              { name: 'robin', path: 'C:\\Users\\me\\Projects\\robin' },
            ],
          })
          return
        }
        if (mode === 'git') {
          this.dir.applyResponse({
            reqId,
            machineId,
            path: 'C:\\Users\\me',
            entries: [],
            volumes: ['C:\\', 'D:\\', 'E:\\'],
            repos: [
              { name: 'kite', path: 'C:\\Users\\me\\Projects\\kite' },
              { name: 'robin', path: 'C:\\Users\\me\\Projects\\robin' },
              { name: 'clariscale', path: 'D:\\work\\clariscale' },
              { name: 'beemail', path: 'D:\\work\\beemail' },
              { name: 'deerlight', path: 'D:\\src\\deerlight' },
              { name: 'flicker', path: 'E:\\repos\\flicker' },
            ],
          })
          return
        }
        const winTree: Record<string, string[]> = {
          'C:\\': ['Users', 'dev'],
          'D:\\': ['work', 'src'],
          'E:\\': ['repos'],
        }
        this.dir.applyResponse({
          reqId,
          machineId,
          path: path || 'C:\\Users\\me',
          volumes: ['C:\\', 'D:\\', 'E:\\'],
          entries: (winTree[path] ?? ['Projects', 'Downloads']).map((name) => ({ name, isDir: true })),
        })
        return
      }
      // git 仓库视图：mock 合成仓列表（按活跃度序），供离线 E2E 一键选。
      if (mode === 'git') {
        this.dir.applyResponse({
          reqId,
          machineId,
          path: '~',
          entries: [],
          repos: [
            { name: 'kite', path: '/home/me/kite' },
            { name: 'robin', path: '/home/me/work/robin' },
            { name: 'beemail', path: '/home/me/work/beemail' },
            { name: 'sandbox', path: '/srv/repos/sandbox' },
          ],
        })
        return
      }
      // mock 无 daemon：合成一棵目录树让 DirPicker / 接入弹框授权目录浏览可离线 E2E。
      const p = path || '~'
      const tree: Record<string, string[]> = {
        '~': ['kite', 'robin', 'build', 'logs'],
        '~/kite': ['apps', 'docs', 'internal'],
        '~/kite/apps': ['kite-daemon', 'kite-relay', 'kite-web'],
        '~/robin': ['src', 'docs'],
        '~/build': ['out', 'cache'],
        '/home/me/work': ['api', 'web', 'infra'],
        '/srv/repos': ['kite', 'sandbox'],
      }
      const parent = p === '~' || p.indexOf('/') < 0 ? undefined : p.slice(0, p.lastIndexOf('/')) || '~'
      this.dir.applyResponse({
        reqId,
        machineId,
        path: p,
        parent,
        entries: (tree[p] ?? []).map((name) => ({ name, isDir: true })),
      })
      return
    }
    this.send({ type: 'dir.list.request', payload: { reqId, machineId, path, mode } })
  }

  // 请求某会话工作区的 git 状态（会话侧栏 git 卡）。只带 sessionId——
  // machineId/workspace 由 relay 反查会话登记值权威覆写（客户端自报不被信任）。
  // 响应经 git.status.response 回灌 gitStatus store；8s 无响应转「未能获取」可重试。
  requestGitStatus(sessionId: string) {
    if (!sessionId) return
    const reqId = crypto.randomUUID?.() ?? `g_${Date.now()}_${Math.round(Math.random() * 1e6)}`
    this.gitStat.begin(sessionId, reqId)
    if (import.meta.env.DEV && config.mock) {
      const w = window as unknown as {
        __KITE_MOCK_GIT_BLACKHOLE__?: boolean
        __KITE_MOCK_GIT_STATUS__?: Partial<GitStatusResponse>
      }
      // E2E 响应黑洞注入口（对齐 dir.list 手法）：不回响应，取证 8s 超时诚实缺省路径。
      if (w.__KITE_MOCK_GIT_BLACKHOLE__) return
      // mock 合成一份典型仓状态（可被 __KITE_MOCK_GIT_STATUS__ 覆盖，供 E2E 断言各渲染态）。
      this.gitStat.applyResponse({
        reqId,
        sessionId,
        isRepo: true,
        branch: 'release/v0.5.9',
        hasUpstream: true,
        ahead: 2,
        behind: 0,
        staged: 1,
        unstaged: 3,
        untracked: 2,
        lastCommitShortSha: 'abc1234',
        lastCommitSubject: 'feat(kite): 会话工作区 git 状态卡', // i18n-allow: mock 样本，生产构建会摇掉
        localBranches: ['release/v0.5.9', 'main', 'feat/gitcard-sync-branch'],
        ...(w.__KITE_MOCK_GIT_STATUS__ ?? {}),
      })
      return
    }
    this.send({ type: 'git.status.request', payload: { reqId, sessionId } })
  }

  // 请求当前会话对应的 provider 额度。payload 由 agentQuota store 构造，只含
  // reqId/sessionId/force；machine/agent/vendor 由 relay 按会话登记值权威覆写，web 不自报。
  requestAgentQuota(req: AgentQuotaRequest) {
    if (!req?.reqId || !req.sessionId) return
    if (import.meta.env.DEV && config.mock) {
      // 离线原型给一份明确 mock 真值；prod 死分支摇树，不会伪造线上额度。
      // 视觉门可经 window.__KITE_MOCK_AGENT_QUOTA__ 换一份响应（'hang' = 一直不回，看读取中 / 刷新中）。
      const nowSec = Math.round(Date.now() / 1000)
      const w = (mins: number, used: number, resetIn: number) => ({ windowDurationMins: mins, usedPercent: used, resetsAt: nowSec + resetIn })
      const demos: Record<string, Partial<AgentQuotaResponse> | 'hang'> = {
        low: { buckets: [{ windows: [w(300, 82, 5400), w(10080, 40, 4 * 86400)] }] },
        critical: { buckets: [{ windows: [w(300, 93, 3000), w(10080, 61, 4 * 86400)] }] },
        out: { buckets: [{ windows: [w(300, 100, 2400), w(10080, 72, 2 * 86400)] }] },
        stale: { status: 'unavailable', stale: true, fetchedAtMs: Date.now() - 12 * 60_000, buckets: [{ windows: [w(300, 47, 7200), w(10080, 55, 3 * 86400)] }] },
        unsupported: { status: 'unsupported', errorCode: 'agent_quota_not_exported', buckets: null as never, fetchedAtMs: null as never },
        unavailable: { status: 'timeout', buckets: null as never, fetchedAtMs: null as never },
        loading: 'hang',
      }
      const override =
        (window as unknown as { __KITE_MOCK_AGENT_QUOTA__?: Partial<AgentQuotaResponse> | 'hang' }).__KITE_MOCK_AGENT_QUOTA__ ??
        (initialQuotaDemo ? demos[initialQuotaDemo] : undefined)
      if (override === 'hang') return
      const respond = () => {
        const resp: AgentQuotaResponse = {
          reqId: req.reqId,
          sessionId: req.sessionId,
          status: 'ok',
          fetchedAtMs: Date.now(),
          buckets: [
            {
              id: 'mock',
              windows: [
                { source: 'primary', windowDurationMins: 300, usedPercent: 34, resetsAt: nowSec + 2 * 3600 },
                { source: 'secondary', windowDurationMins: 10080, usedPercent: 58, resetsAt: nowSec + 3 * 86400 },
              ],
            },
          ],
          ...(override ?? {}),
        }
        // 视觉门里写成 null 的字段表示「这次响应没有这一项」（JSON 传不了 undefined）。
        for (const [k, v] of Object.entries(override ?? {})) if (v === null) delete (resp as unknown as Record<string, unknown>)[k]
        this.agentQuota.applyResponse(resp)
      }
      if (req.force) setTimeout(respond, 900)
      else respond()
      return
    }
    this.send({ type: 'agent.quota.request', payload: req })
  }

  // requestGitExec 发起一条受控 git 写命令：卡片同步 / 切分支干净时的机械直执行路。
  // begin 卡片 spinner → 发 git.exec.request → 按 reqId 等 git.exec.response（33s 超时合成 refused=timeout）。
  // 返回结果 Promise：视图据 ok/refused/error 决定刷新卡片 / 回退注入交 agent / 显错。
  requestGitExec(sessionId: string, op: GitExecOp, branch?: string): Promise<GitExecResponse> {
    const reqId = crypto.randomUUID?.() ?? `x_${Date.now()}_${Math.round(Math.random() * 1e6)}`
    this.gitStat.beginExec(sessionId, op)
    return new Promise<GitExecResponse>((resolve) => {
      const finish = (resp: GitExecResponse) => {
        this.gitStat.endExec(sessionId, resp)
        resolve(resp)
      }
      if (import.meta.env.DEV && config.mock) {
        const w = window as unknown as {
          __KITE_MOCK_GIT_EXEC__?: Partial<GitExecResponse>
          __KITE_MOCK_GIT_EXEC_BLACKHOLE__?: boolean
        }
        // E2E 黑洞注入口：合成 refused=timeout，取证「超时回退注入」路径而不真等 33s。
        if (w.__KITE_MOCK_GIT_EXEC_BLACKHOLE__) {
          finish({ reqId, sessionId, op, refused: 'timeout' })
          return
        }
        // mock 默认合成执行成功（可被 __KITE_MOCK_GIT_EXEC__ 覆盖成 refused/error，供 E2E 断言各分支）。
        finish({ reqId, sessionId, op, ok: true, ahead: 0, behind: 0, ...(w.__KITE_MOCK_GIT_EXEC__ ?? {}) })
        return
      }
      const timer = setTimeout(() => {
        this.gitExecWaiters.delete(reqId)
        finish({ reqId, sessionId, op, refused: 'timeout' })
      }, GIT_EXEC_TIMEOUT_MS)
      this.gitExecWaiters.set(reqId, (resp) => {
        clearTimeout(timer)
        finish(resp)
      })
      this.send({ type: 'git.exec.request', payload: { reqId, sessionId, op, branch } })
    })
  }

  // kill 终结会话进程（杀进程，不可续）。mock 分支本地置 not-running 并从机群移除会话。
  killSession(sessionId: string) {
    const requestId = this.newSessionRequestID('kill')
    this.session.beginKill(sessionId, requestId)
    if (import.meta.env.DEV && config.mock) {
      this.session.running[sessionId] = false
      this.fleet.removeSession(sessionId)
      dropMockBlocker(sessionId)
      this.session.forgetSession(sessionId)
      // 接入反向联动（镜像 relay closeAttachesForSession 语义）：被杀会话是某接入的
      // 发起会话 → 收回接入 + 连带移除镜像会话（大小屏一起关）；是镜像会话 → 收回接入（拆 PiP）。
      for (const att of this.attach.active.slice()) {
        if (att.originSessionId === sessionId && att.mirrorSessionId) {
          this.session.running[att.mirrorSessionId] = false
          this.fleet.removeSession(att.mirrorSessionId)
          this.session.forgetSession(att.mirrorSessionId)
          this.attach.applyClosed({ attachId: att.id })
        } else if (att.mirrorSessionId === sessionId) {
          this.attach.applyClosed({ attachId: att.id })
        }
      }
      this.session.completeKill(sessionId)
      return requestId
    }
    if (!this.send({ type: 'session.kill', payload: { requestId, sessionId } })) {
      this.session.failKill(sessionId, requestId, t('err.ws.closeNotSent'))
    }
    return requestId
  }

  // 真·交互 TUI 镜像：把 xterm onData 的按键 / 粘贴字节写入远端 PTY stdin。
  // data 是 xterm 归一后的终端字节串（控制序列 / 普通字符 / IME 整串中文）。
  //   - 二进制子流开：编码二进制 input 帧（去 base64）发 BinaryMessage——relay 据协商择路
  //     （daemon 二进制则透传、否则回落 base64 JSON）。
  //   - 默认：按 UTF-8 编码再 base64 走 JSON term.input（忠实透传，含 CJK）。mock 无 daemon，本地无操作。
  sendTermInput(sessionId: string, data: string, opts?: { paste?: boolean }) {
    if (!sessionId || !data) return false
    // 鼠标上报：移动一帧只发最后一条；按下、松开、滚轮原样立即发（先把挂着的那条移动发出去，位置不乱）。
    // 键盘与其它输入不经过这里，不被合并、不被拖慢。mock 无 daemon，也不用合并。
    if (!(import.meta.env.DEV && config.mock)) {
      const kind = mouseReportKind(data)
      if (kind === 'move') {
        this.mouseMoves.add(sessionId, data)
        return true
      }
      if (kind) this.mouseMoves.flush(sessionId)
    }
    return this.sendTermInputNow(sessionId, data, opts?.paste === true)
  }

  // paste：这段字是用户填入的粘贴意图，由后台按终端此刻的状态决定加不加粘贴标记；带它时一律走 JSON 帧（二进制帧没有这个字段）。
  private sendTermInputNow(sessionId: string, data: string, paste = false) {
    const startsTurn = data === '\r' || data === '\n' || data === '\r\n'
    // 本口**不做**尺寸控制权认领：它同时承载程序化注入（attach briefing、
    // git 卡预填、跨机 composer）与 xterm 自动应答（快照行列未知窗口内 DSR/鼠标上报可漏过 follower 门）
    // ——两者都不是「用户在本端终端交互」，在此认领会把被动端错标 controller、重燃乒乓。认领只发生在
    // 显式交互面：TerminalView keydown/粘贴、移动端键条/草稿层、CLI 菜单点选（sendTermMenuSelect）。
    if (import.meta.env.DEV && config.mock) {
      if (startsTurn) this.session.noteUserTurnStart(sessionId)
      // mock 无 daemon（字节无处落）：记到 window 供真 Chrome E2E 断言「补全期间无 PTY 写入 / 发送投递了解析后文本」
      // 仅 DEV+mock，生产零副作用。
      this.logMockTermInput(sessionId, data)
      return true
    }
    // 终端自己的上报（设备应答、鼠标）不是用户输入：字节照发，但不进确认等待与输入记录。
    const deviceReply = isDeviceReply(data)
    const mouseReport = isMouseReport(data)
    const terminalReport = deviceReply || mouseReport
    const trace = startsTurn || (data.length > 1 && !terminalReport)
    const requestId = trace ? this.newSessionRequestID('key') : undefined
    const snapshot = !terminalReport ? this.session.rememberNativeInput(sessionId, data) : ''
    const seq = this.session.inputLineSeq(sessionId)
    // 一次发出多个字符的输入（粘贴、注入）按「一次输入」单独记录；单个按键与回车属于正在输入的那一行。
    const own = !terminalReport && data.length > 1 && data !== '\r\n' ? data : undefined
    if (requestId) {
      const timer = setTimeout(() => this.failNativeInput(requestId), 12000)
      this.nativeInputPending.set(requestId, { sessionId, snapshot, seq, own, timer })
    }
    let sent: boolean
    if (config.termBinary && !trace && !paste) {
      sent = this.sendBinary(encodeTermInputBinary(sessionId, data))
    } else {
      sent = this.send({ type: 'term.input', payload: { sessionId, dataB64: strToB64(data), ...(paste ? { paste: true } : {}), ...(requestId ? { requestId } : {}) } })
    }
    // 真 TUI 下一轮没有 session.prompt 帧：独立 Enter 成功交给 WS 后才解除上一轮屏障。
    // 只认独立 Enter 字节，避免 bracketed paste 内嵌换行被误判为提交。
    if (startsTurn && sent) this.session.noteUserTurnStart(sessionId)
    if (trace && import.meta.env.DEV) console.info('kite.input.web', { sessionId, requestId, bytes: new TextEncoder().encode(data).length, result: sent ? 'queued' : 'not_sent' })
    if (!sent) {
      if (requestId) {
        const pending = this.nativeInputPending.get(requestId)
        if (pending) clearTimeout(pending.timer)
        this.nativeInputPending.delete(requestId)
      }
      // 鼠标上报一秒能有几十条，没发出去也不是用户的输入，不为它弹提示。
      if (!mouseReport) {
        this.session.recoverNativeInput(sessionId, undefined, { kind: 'notSent', seq, own })
        this.noticeInputFailure(sessionId, 'notSent')
      }
    }
    return sent
  }

  // ── 管理员授权通道（授权终端）──
  // 打开：本连接自己发 admin.open，成为这次申请的查看者；回执里的 code 由调用方按码说话（op_password_required 要先过操作密码门再重发）。
  openAdminTerminal(runId: string, cols: number, rows: number): Promise<AdminOpenOutcome> {
    if (!runId) return Promise.resolve({ ok: false, code: 'not_found' })
    if (import.meta.env.DEV && config.mock) return Promise.resolve({ ok: true })
    const requestId = crypto.randomUUID()
    return new Promise<AdminOpenOutcome>((resolve) => {
      const timer = setTimeout(() => {
        this.adminOpenPending.delete(requestId)
        resolve({ ok: false, code: 'no_reply' })
      }, ADMIN_OPEN_WAIT_MS)
      this.adminOpenPending.set(requestId, { runId, resolve, timer })
      if (!this.send({ type: 'admin.open', payload: { requestId, runId, cols, rows } })) {
        clearTimeout(timer)
        this.adminOpenPending.delete(requestId)
        resolve({ ok: false, code: 'no_reply' })
      }
    })
  }

  // 授权终端的按键（密码就是这样一串按键）：只经这一个口下发，一帧至多 256 字节，不记日志、不进任何存储。
  sendAdminInput(runId: string, data: string): boolean {
    if (!runId || !data) return false
    if (import.meta.env.DEV && config.mock) return true
    const bytes = new TextEncoder().encode(data)
    let sent = true
    for (let i = 0; i < bytes.length; i += ADMIN_INPUT_CHUNK) {
      sent = this.send({ type: 'admin.input', payload: { runId, data: bytesToB64(bytes.subarray(i, i + ADMIN_INPUT_CHUNK)) } }) && sent
    }
    return sent
  }

  sendAdminResize(runId: string, cols: number, rows: number) {
    if (!runId || cols <= 0 || rows <= 0) return
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'admin.resize', payload: { runId, cols, rows } })
  }

  /** 弹框关了：这条连接不再看这次申请，relay 把它放回等你处理。 */
  sendAdminClose(runId: string) {
    if (!runId) return
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'admin.close', payload: { runId } })
  }

  onAdminOutput(runId: string, listener: (o: AdminOutput) => void): () => void {
    const own = (o: AdminOutput) => {
      if (o.runId === runId) listener(o)
    }
    this.adminOutputListeners.add(own)
    return () => this.adminOutputListeners.delete(own)
  }

  onAdminDetached(runId: string, listener: () => void): () => void {
    const own = (id: string) => {
      if (id === runId) listener()
    }
    this.adminDetachedListeners.add(own)
    return () => this.adminDetachedListeners.delete(own)
  }

  // 真·交互 TUI 镜像：终端尺寸变化 → 远端 pty.Setsize（agent 收 SIGWINCH 重排）。
  // transient=瞬态抖动帧（「重绘」jiggle）：relay 照转 daemon 但不抄送 term.size。
  sendTermResize(sessionId: string, cols: number, rows: number, transient?: boolean) {
    if (!sessionId || cols <= 0 || rows <= 0) return
    if (import.meta.env.DEV && config.mock) {
      // mock 无 daemon：记到 window 供真 Chrome E2E 断言（follower 不上报 /
      // claim 后恢复上报 / 「重绘」rows∓1 jiggle 帧对）。仅 DEV+mock，prod 死常量摇树零泄漏。
      const w = window as unknown as {
        __kiteTermResizeLog?: Array<{ sessionId: string; cols: number; rows: number; transient?: boolean }>
      }
      ;(w.__kiteTermResizeLog ??= []).push({ sessionId, cols, rows, ...(transient ? { transient } : {}) })
      return
    }
    this.send({ type: 'term.resize', payload: { sessionId, cols, rows, ...(transient ? { transient: true } : {}) } })
  }

  // 真 TUI 图片/文件上传：小文件内联 base64，daemon 落 workspace + 注入路径。
  // digest= 上传字节 sha256-hex 完整性证据，daemon 到达即校；空 = 跳过校验（向后兼容）。
  sendTermAttach(sessionId: string, mime: string, name: string, dataB64: string, digest?: string) {
    if (!sessionId || !dataB64) return
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'term.attach', payload: { sessionId, mime, name, dataB64, digest } })
  }

  // 大文件终端附件走 blob 通道：term.attach 只带 dataRef（帧极小），daemon
  // 经 fetchBlob 取回——绕 inline base64 撞 4MB 单帧上限。dataRef 由调用方预先暂存得到（web 的会话附件已改走 OSS，目前没有调用方）。
  // digest= blob 字节 sha256-hex，daemon 取回后即校；空 = 跳过校验（向后兼容）。
  sendTermAttachRef(sessionId: string, mime: string, name: string, dataRef: string, digest?: string) {
    if (!sessionId || !dataRef) return
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'term.attach', payload: { sessionId, mime, name, dataRef, digest } })
  }

  // 拖 workspace 内已存在文件/目录进终端 = 注入文件引用：不带字节，
  // 只把已有相对路径交给 daemon——daemon 沙箱解析后调 ttySpec.formatFileRef 按 vendor 注入（裸 / @）。
  // 引用格式 SSOT 在 daemon，web 绝不自拼 @path。
  sendTermAttachPath(sessionId: string, root: string, relPath: string) {
    if (!sessionId || !root || !relPath) return
    if (import.meta.env.DEV && config.mock) return
    this.send({ type: 'term.attach-path', payload: { sessionId, root, relPath } })
  }

  // 真 TUI 重连补屏：点开/重连终端时请求当前回滚缓冲，一次性重放。
  requestTermSnapshot(sessionId: string): boolean {
    if (!sessionId) return false
    if (import.meta.env.DEV && config.mock) return false
    const sent = this.send({ type: 'term.snapshot.request', payload: { sessionId } })
    // onTermOutput 订阅已同步触发 term.watch；只在 snapshot 真入队后预热，
    // 因此同一 websocket FIFO 顺序稳定为 watch → snapshot → history。
    if (sent) this.historyWindows.warmAfterSnapshot(sessionId)
    return sent
  }

  // CLI 选项点选：把 term.menu 的某项回传 daemon，daemon 翻译成按键注入 PTY（数字+回车 /
  // 方向键步数+回车）。menuId 由 daemon 注入前重探校验（stale guard）。menuId 空 = 无效，不发。
  //
  // 点选一定有结局：返回的 Promise 在收到回执时兑现 applied / failed(原因码)，等不到（旧 relay / 旧 daemon 不回，
  // 或掉线）按 unconfirmed 兑现——绝不静默。自己会把失败讲给用户的调用方传 own，其余的由这里弹一句人话。
  sendTermMenuSelect(sessionId: string, menuId: string, optionIndex: number, opts?: { own?: boolean }): Promise<MenuOutcome> {
    if (!sessionId || !menuId) return Promise.resolve({ result: 'failed', reason: 'menu_changed' })
    // CLI 菜单点选恒为显式用户交互（移动端主交互路）→ 认领尺寸控制权（
    // 与「最后交互者胜」一致：点完菜单的这端应按自己容器排版）。
    this.session.claimTermSize(sessionId)
    if (import.meta.env.DEV && config.mock) {
      return import('./mockChat').then((m) => m.mockOnMenuSelect(sessionId, menuId, optionIndex))
    }
    const requestId = crypto.randomUUID()
    const outcome = new Promise<MenuOutcome>((resolve) => {
      const timer = setTimeout(() => {
        this.menuPending.delete(requestId)
        resolve({ result: 'unconfirmed', reason: 'no_reply' })
      }, MENU_RESULT_WAIT_MS)
      this.menuPending.set(requestId, { sessionId, resolve, timer })
    })
    if (!this.send({ type: 'term.menu.select', payload: { sessionId, menuId, optionIndex, requestId } })) {
      const pending = this.menuPending.get(requestId)
      if (pending) {
        clearTimeout(pending.timer)
        this.menuPending.delete(requestId)
      }
      if (!opts?.own) toast(menuAnswerFailureMessage('offline'))
      return Promise.resolve({ result: 'failed', reason: 'offline' })
    }
    return outcome.then((o) => {
      if (o.result !== 'applied' && o.result !== 'forwarded' && !opts?.own) toast(menuAnswerFailureMessage(o.reason))
      return o
    })
  }

  // 提问卡作答（轻松模式）：answers 与卡上的题按位对应，discuss 是放弃这一组、回到输入框。结局经 conv.answer.result 回来；
  // 等不到按 unconfirmed 兑现——绝不静默。失败由调用方按码讲给用户。
  // requestId 是「这张卡 + 这一份答案」的客户端请求号：同一份答案重试要沿用同一个，relay 才认得出是重放、不会让那台电脑再填一遍；
  // 不传则每次新生成（只给不会重试的调用）。
  sendConvAnswer(
    sessionId: string,
    waitId: string,
    body: { answers: NonNullable<ConvAnswer['answers']>; replaces?: string } | { discuss: true },
    requestId: string = crypto.randomUUID(),
  ): Promise<MenuOutcome> {
    if (!sessionId || !waitId) return Promise.resolve({ result: 'failed', reason: 'menu_changed' })
    if (import.meta.env.DEV && config.mock) {
      return Promise.resolve(import('./mockChat').then((m) => m.mockOnConvAnswer(sessionId, waitId, 'answers' in body ? body.answers : 'chat', 'answers' in body ? body.replaces : undefined)))
    }
    const outcome = new Promise<MenuOutcome>((resolve) => {
      const timer = setTimeout(() => {
        this.convAnswerPending.delete(requestId)
        resolve({ result: 'unconfirmed', reason: 'no_reply' })
      }, CONV_ANSWER_WAIT_MS)
      this.convAnswerPending.set(requestId, { sessionId, resolve, timer })
    })
    if (!this.send({ type: 'conv.answer', payload: { sessionId, waitId, requestId, ...body } })) {
      const pending = this.convAnswerPending.get(requestId)
      if (pending) {
        clearTimeout(pending.timer)
        this.convAnswerPending.delete(requestId)
      }
      return Promise.resolve({ result: 'failed', reason: 'offline' })
    }
    return outcome
  }

  // 对话视图订阅（轻松模式）：全量替换本连接要看的会话集合，空集 = 退订。内容没变不重发；socket 没开时静默跳过，
  // onopen 会补一次。
  private lastConvWatchSent: string | null = null
  sendConvWatch(sessionIds: string[]) {
    if (import.meta.env.DEV && config.mock) return
    if (this.ws?.readyState !== WebSocket.OPEN) return
    const ids = [...sessionIds].sort().slice(0, 64)
    const key = ids.join('\n')
    if (key === this.lastConvWatchSent) return
    this.lastConvWatchSent = key
    this.send({ type: 'conv.watch', payload: { sessionIds: ids } })
  }

  // 请求某个会话的对话快照；requestId 用来认回复；不带窗口 = 最新一窗，beforeSeq + limit = 往上翻，afterSeq = 往后取，
  // aroundSeq = 以某条为锚取一窗，index / indexOnly / indexSinceSeq = 导航索引。mock 下由演示服务直接回。
  requestConvSnapshot(sessionId: string, requestId: string, window: SnapshotWindow = {}) {
    if (import.meta.env.DEV && config.mock) {
      if (window.record) {
        void import('./historyMock').then(async ({ mockRecordReply }) => {
          const mc = await import('./mockChat')
          await mc.mockReady()
          const r = mockRecordReply(sessionId, requestId, window)
          setTimeout(() => (r.snap ? this.conv.onSnapshot(r.snap) : this.conv.onSnapshotDenied(r.denied!)), mc.mockLatency())
        })
        return
      }
      void import('./mockChat').then(async ({ mockSnapshot, mockReady, mockLatency, mockTailGate }) => {
        await mockReady()
        // 预览场景压住尾巴：电脑上的尾巴压住不回（之后由 __kiteReleaseTail 放出），或一直回「正忙」。
        const gate = mockTailGate(sessionId, requestId, window)
        if (gate === 'hold') return
        if (gate === 'busy') return void setTimeout(() => this.conv.onSnapshotDenied({ sessionId, requestId, reason: 'mock_tail_pending' }), mockLatency())
        // ?sessionSync=reloadFail：头一次最新一窗照常回，之后的整窗重取一直没有回音（看「重新载入」失败那一行）。
        const plain = !window.beforeSeq && !window.afterSeq && !window.aroundSeq && !window.indexOnly && !window.record
        if (config.mockSessionSync === 'reloadFail' && plain && (mockSnapshotCalls.set(sessionId, (mockSnapshotCalls.get(sessionId) ?? 0) + 1).get(sessionId) ?? 0) > 1) return
        setTimeout(() => this.conv.onSnapshot(mockSnapshot(sessionId, requestId, window)), mockLatency())
      })
      return
    }
    this.send({ type: 'conv.snapshot.request', payload: { sessionId, requestId, ...window } })
  }

  // 取一次编辑的差异（点动作行里的文件名）：回复按 requestId 认；超时拒绝。
  requestConvEdit(sessionId: string, actionId: string, index: number, timeoutMs = 15_000): Promise<ConvEdit> {
    const requestId = globalThis.crypto?.randomUUID?.() ?? `ce_${Date.now()}_${Math.round(Math.random() * 1e9)}`
    return new Promise<ConvEdit>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.filePending.delete(requestId)
        reject(new Error(t('err.ws.timeout')))
      }, timeoutMs)
      this.filePending.set(requestId, { resolve: resolve as (v: unknown) => void, timer })
      if (import.meta.env.DEV && config.mock) {
        clearTimeout(timer)
        this.filePending.delete(requestId)
        void import('./mockChat').then((m) => resolve(m.mockConvEdit(sessionId, requestId, actionId, index)))
        return
      }
      this.send({ type: 'conv.edit.request', payload: { sessionId, requestId, actionId, index } })
    })
  }

  // 取子任务自己的过程（点开子任务弹窗）：回复按 requestId 认；超时拒绝（弹窗按「暂时看不到」处理）。
  requestConvSubtask(sessionId: string, actionId: string, q: { beforeSeq?: number; sinceRev?: number; epoch?: string }, timeoutMs = 15_000): Promise<ConvSubtaskProcess> {
    const requestId = globalThis.crypto?.randomUUID?.() ?? `cs_${Date.now()}_${Math.round(Math.random() * 1e9)}`
    return new Promise<ConvSubtaskProcess>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.filePending.delete(requestId)
        reject(new Error(t('err.ws.timeout')))
      }, timeoutMs)
      this.filePending.set(requestId, { resolve: resolve as (v: unknown) => void, timer })
      if (import.meta.env.DEV && config.mock) {
        clearTimeout(timer)
        this.filePending.delete(requestId)
        void import('./mockChat').then((m) => resolve(m.mockConvSubtask(sessionId, requestId, actionId, q)))
        return
      }
      this.send({ type: 'conv.subtask.request', payload: { sessionId, requestId, actionId, ...q } })
    })
  }
}

// strToB64 把 xterm onData 的终端字节串按 UTF-8 编码后 base64。
// 控制序列（ESC[A 等全 ASCII）与 IME 整串中文都忠实透传——daemon 解 base64 写进 PTY，
// claude（UTF-8 locale）原样读到。
function strToB64(s: string): string {
  return bytesToB64(new TextEncoder().encode(s))
}

function bytesToB64(bytes: Uint8Array): string {
  let bin = ''
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i])
  return btoa(bin)
}

export const kite = new KiteSocket()
