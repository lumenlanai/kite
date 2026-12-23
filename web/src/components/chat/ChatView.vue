<script setup lang="ts">
// 对话页的版面与呈现：一栏对话 + 栏底的圆角输入框（输入框由宿主经 composer 槽放进来）。对话栏在主区居中，随可用宽度放宽（上限 860px），
// 两侧余下的非工作区用页面底色压下去、宽时加两道极淡的竖线。变更收成对话栏顶上的一条小条（ChatChangesBar）：
// 同宽、吸顶、跟着栏居中，点开往下长出变更卡、盖在消息上面。
// 条目来自智能体自己的对话记录投影出的统一消息；这里只做呈现：连续同类动作合并、一轮结束必有结束标记、
// 「正在工作」只看本轮是否 running。不读屏幕、不模拟任何状态——发送、停止、回答都交给宿主。
import { computed, nextTick, onBeforeUnmount, onMounted, provide, reactive, ref, watch } from 'vue'
import ImageViewer, { type ViewerImage } from '../ImageViewer.vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import { anchorOf, type DialogAnchor } from '../../lib/dialogMotion'
import { interpolate, locale, t } from '../../i18n'
import { isEditableTarget } from '../../util/clipboard'
import { keepPhrases } from '../../util/keepPhrases'
import { chatMessages } from '../../i18n/chat'
import { convMessages } from '../../i18n/conv'
import { chatSwitchMessages } from '../../i18n/chatSwitch'
import { uiModeMessages } from '../../i18n/uiMode'
import { LOCAL_SEQ_BASE, runningTurnOf } from '../../util/chatModel'
import { DELIVER_REASON_WAITING_TOOL } from '../../wire/events'
import { navTicks, navWeightOfEntry, type NavIndex } from '../../util/chatNav'
import { agentModelLabel } from '../../util/modelLabel'
import ChatActionRow from './ChatActionRow.vue'
import ChatRunningRow from './ChatRunningRow.vue'
import ChatSubtaskDialog, { type SubtaskQuery } from './ChatSubtaskDialog.vue'
import ChatSubtaskBar from './ChatSubtaskBar.vue'
import ChatChangesBar from './ChatChangesBar.vue'
import ChatDiffViewer from './ChatDiffViewer.vue'
import ChatFilePreview from './ChatFilePreview.vue'
import { chatImageViewerKey, type ChatImageSource } from './chatImages'
import { chatPathsKey, type ChatPathSource, type ResolvedPath } from './chatPaths'
import { chatEditsKey, type EditNth } from './chatEdits'
import { fileProbeKey, useFileProbe } from './useFileProbe'
import { chatVideoKey, type ChatVideoHub } from './chatVideos'
import ChatThought from './ChatThought.vue'
import ChatSubtaskLine from './ChatSubtaskLine.vue'
import ChatNavRail from './ChatNavRail.vue'
import { chatExpandKey } from './chatExpand'
import { useRenderWindow, type RenderView } from './useRenderWindow'
import ChatUserBubble from './ChatUserBubble.vue'
import ChatNotice from './ChatNotice.vue'
import ModelStopLine from '../modelstop/ModelStopLine.vue'
import type { ModelStopLogin } from '../../i18n/modelStop'
import ChatTurnFailure from './ChatTurnFailure.vue'
import { dsrFailureView, isDsrCode, type DsrAction } from '../../util/dsrFailure'
import type { ConvBodyRef, ConvSubtaskProcess, SessionPhaseValue, TurnFailure } from '../../wire/events'
import type { SessionWatchlist } from '../../wire/watchlist'
import HoldMark from '../agentloop/HoldMark.vue'
import { holdEndText, holdKind } from '../../util/watchHolds'
import FilePreviewModal from '../FilePreviewModal.vue'
import { chatBodyKey } from './chatBody'
import type { ModelStopView } from '../../wire/view'
import ChatWaitingCard from './ChatWaitingCard.vue'
import ChatQuestionCard, { type FormAnswer } from './ChatQuestionCard.vue'
import type { QuestionLocal } from '../../stores/questionLocal'
import { chatAskMessages } from '../../i18n/chatAsk'
import { turnEndTime } from './chatTurnTime'
import ChatStatusKite from './ChatStatusKite.vue'
import ChatWorkingLine from './ChatWorkingLine.vue'
import { chatClockKey } from './chatClock'
import { chatModelLabelsKey } from './chatModelLabels'
import { useChatColumn } from './chatColumn'
import { chatRows, formatDuration, integrationSources, stableRows, type ActionEntry, type ChatEntry, type ChatRow, type KeyFill, type WorkdirChanges, type WorkdirFile } from './chatTypes'

const props = defineProps<{
  entries: ChatEntry[]
  /** 智能体的叫法，如「Claude」。 */
  agent: string
  /** 这台电脑模型清单里的名字（取值 → 名字），分隔线上的模型优先用它。 */
  modelLabels?: Record<string, string>
  /** 记录读取的进展：ready 之外都不画对话，只说一句状态。 */
  load: 'ready' | 'loading' | 'failed' | 'offline' | 'gone' | 'resuming'
  /** 恢复中已等的秒数（≥10 秒起显示）。 */
  resumeWaited?: number
  /** 没有消息时的说明；缺省是「还没有消息，在下面说点什么吧」。记录页传「这个对话还没有内容」。 */
  emptyText?: string
  /** 缺密钥这一轮的下一步（只有 DeepSeek 对话会给）：能填写 / 更换给按钮，填不了只说去哪里填。 */
  keyFill?: KeyFill
  /** 这个智能体 / 会话对话页处理不了，只能在极客模式里用。 */
  availability?: 'ok' | 'terminalOnly' | 'degraded' | 'managedVersion'
  /** 极客模式里也看不到别的（DeepSeek）：「换成极客模式」没有用，改成更新这台电脑上的云鸢。 */
  geekless?: boolean
  /** 往上还有更早的；到顶时向宿主要。 */
  olderMore?: boolean
  /** 被卸掉的一侧：自动预取不再取，只有用户在边缘朝那一侧有滚动意图时才放行一次。 */
  olderHeld?: boolean
  newerHeld?: boolean
  /** 对话区的补齐状态：pending 满 400ms 出同步浮层，failed 给「重试」。 */
  sync?: 'idle' | 'pending' | 'failed'
  loadingOlder?: boolean
  /** 这个文件夹自会话开始以来的改动；拿不到时变更小条整条不出现。 */
  workdir?: WorkdirChanges
  /** 一个文件相对会话基线的差异原文（unified diff）。 */
  loadDiff: (path: string) => Promise<string>
  /** 一次编辑本身的差异原文：按动作里的第几处改动取（设计 I48）。 */
  loadEditDiff: (actionId: string, index: number, ref?: ConvBodyRef) => Promise<string>
  /** 子任务自己的过程（弹窗里看）：按派出它的那条动作的编号取；回看页回「对话不在进行」。 */
  loadSubtask: (actionId: string, q: SubtaskQuery) => Promise<ConvSubtaskProcess>
  /** 把拖进来的文件亮出落点。 */
  dropping?: boolean
  /** 各张等待卡的本页状态（按菜单编号）：pending=已点选、等那台电脑落实（卡面即时显示「已选择：xx」）；failure=没成功，给用户的一句话。 */
  waitLocal?: Record<string, QuestionLocal>
  /** 这些卡所在的会话：提问卡按它记没交的作答。 */
  sessionId?: string
  /** 路径判断：正文与动作行里的路径滚进视野才成批问；没有时路径照原文。文件卡（Codex 引用的文件、上传的附件）也经它问。 */
  files?: Pick<ChatPathSource, 'resolve' | 'locate' | 'probe'>
  /** 会话所在那台电脑此刻在不在线（取设备列表）；不在线时文件卡一律显示「电脑离线」、不去问。缺省按在线。 */
  machineOnline?: boolean
  /** 会话所在电脑的名字（离线提示里用）。 */
  machineName?: string
  /** 别人发的 / 智能体看过的图片向那台电脑取预览；没有时只画本页自己发的。 */
  images?: ChatImageSource
  /** 视频卡的取址中心（首帧、播放地址）；没有时视频附件仍画文件卡。 */
  videos?: ChatVideoHub
  /** 会话上读回的最近一次「模型报错停下」；只对应最后一个因模型报错停下的那一轮，更早的几轮读不到原因，说「未识别」那一句。 */
  modelStop?: ModelStopView | null
  /** 后台说这一家怎么登录；登录失效的停下那一行据此告诉用户去终端敲什么。 */
  login?: ModelStopLogin | null
  /** 对话阶段（relay 的状态机）；准备中时对话区说一句「正在准备」。缺省 = 旧服务端没给。 */
  phase?: SessionPhaseValue
  /** 正在换成的模式（已取好叫法）；有值时末尾状态行说「正在换成…」。 */
  switchingMode?: string
  /** 这一轮答完后终端里还在跑的后台任务数（Claude Code 对话）；只在 phase=ready 且大于 0 时让最近一轮的结尾行说出来，不改任何发送 / 排队判断。 */
  backgroundShells?: number
  /** 成员在等的观察与定时器（relay 的 session.watchlist）；有值且这一轮是最近一轮时，结尾行原位改说它在等什么。 */
  watchlist?: SessionWatchlist
  /** 历史记录视图：对话已结束，不画输入框上方的子任务条。 */
  record?: boolean
  /** 最近一轮失败的事实（码 + 厂商给的补充）；有就在对话末尾画原因与下一步。会话仍可继续发送。 */
  failure?: { code: string; failure?: TurnFailure | null } | null
  /** 刻度条的数据（宿主已按能力位选好：整段索引 + 本页还没进记录的发送，或降级时只用已加载的条目算）。 */
  nav?: NavIndex | null
  navState?: 'none' | 'loading' | 'ready' | 'unsupported'
  /** 缓存窗之后还有（离开尾部）：到底时向宿主要后面的。 */
  newerMore?: boolean
  loadingNewer?: boolean
  /** 缓存不含尾部：不自动贴底，「回到最新」恒显示。 */
  detached?: boolean
  /** 离开尾部期间尾部来过新内容。 */
  tailNew?: boolean
  /** 跳到未加载区：在途 / 失败。 */
  jump?: { seq: number; state: 'loading' | 'failed' } | null
  /** 空闲时（没有一轮开着）在压缩上下文：压缩开始的时刻（毫秒）。有一轮开着时压缩挂在那一轮上，不走这里。 */
  idleCompactingSince?: number
  /** 强制送达（对话级）：available = 已交出、还没读的最新一条上出现按钮；busy = 正在强制送达；缺省 = 不出现。 */
  force?: 'none' | 'available' | 'busy'
  /** 排队里不止一句。 */
  forceAll?: boolean
  /** 普通终端整队撤回，代管队列单条撤回。 */
  queueWithdraw?: 'none' | 'available' | 'busy'
  managedQueue?: boolean
  /** 输入框里有没发的话或附件：未确认气泡的「放回输入框」置灰。 */
  putBackBlocked?: boolean
}>()
const emit = defineEmits<{
  pick: [entry: Extract<ChatEntry, { kind: 'waiting' }>, index: number]
  /** 提问卡交答案（一道或几道题）/ 先不答、回到对话。 */
  answerForm: [entry: Extract<ChatEntry, { kind: 'waiting' }>, answers: FormAnswer[], label: string]
  chatForm: [entry: Extract<ChatEntry, { kind: 'waiting' }>]
  geek: []
  /** OpenCode 1.x：去设备页的「编码工具」改用云鸢维护的版本。 */
  openTools: []
  retryLoad: []
  retryDelivery: [deliveryId: string]
  withdrawDelivery: [deliveryId: string]
  putBackDelivery: [deliveryId: string]
  forceQueued: []
  stopTurn: []
  withdrawReply: [entry: Extract<ChatEntry, { kind: 'waiting' }>]
  resendReply: [entry: Extract<ChatEntry, { kind: 'waiting' }>]
  updateMachine: []
  fillKey: [action: 'setup' | 'replace']
  failureAction: [action: DsrAction]
  /** intent：用户在被挡住的那一侧边缘有滚动意图（一次意图只放行一次）。 */
  older: [opts?: { intent: true }]
  /** 离开尾部时往后取。 */
  newer: [opts?: { intent: true }]
  /** 补不上之后点「重试」。 */
  retrySync: []
  /** 跳到缓存外的一条（按 seq）。 */
  jump: [seq: number]
  /** 跳转定位完成 / 用户放弃：收起在途与失败浮条。 */
  jumpClear: []
  /** 离开尾部时「回到最新」。 */
  latest: []
  /** 可视区的 seq 范围（guard = 上下各 4 屏内）。 */
  viewport: [range: { lo: number; hi: number; guardLo: number; guardHi: number }]
}>()
const words = computed(() => chatMessages[locale.value])
const conv = computed(() => convMessages[locale.value])
const mode = computed(() => ({ mode: uiModeMessages[locale.value].geekName }))
const durTpl = computed(() => ({ min: words.value.durMin, sec: words.value.durSec }))

// 在跑的动作做完那一刻，那一行不是猛地消失：在原位多留一小会儿、高度收到 0；动作这时已经并进了上一组（chatRows）。
type RunningRow = Extract<ChatRow, { type: 'running' }>
type ViewRow = ChatRow | (RunningRow & { leaving: true })
// 收起的过渡走完由那一行自己通知（gone）；这个定时是兜底（减少动态效果时没有过渡、不会有通知）。
const RUN_ROW_LEAVE_MS = 600
// 行对象按 key 与上一次对齐（I2）：内容没变的行是上一次的同一个对象，只有变化的行换新；全部没变时数组也是上一次的本身。
let prevRowMap: ReadonlyMap<string, ChatRow> = new Map()
const baseRows = computed(() => {
  const kept = stableRows(prevRowMap, chatRows(props.entries))
  prevRowMap = kept.byKey
  return kept.rows
})
const leavingRow = ref<{ at: number; row: RunningRow } | null>(null)
let leavingTimer: ReturnType<typeof setTimeout> | null = null
function clearLeaving() {
  if (leavingTimer) clearTimeout(leavingTimer)
  leavingTimer = null
  leavingRow.value = null
}
watch(baseRows, (now, prev) => {
  if (now.some((r) => r.type === 'running')) return clearLeaving()
  const was = prev.findIndex((r) => r.type === 'running')
  if (was < 0) return
  if (leavingTimer) clearTimeout(leavingTimer)
  leavingRow.value = { at: was, row: prev[was] as RunningRow }
  leavingTimer = setTimeout(clearLeaving, RUN_ROW_LEAVE_MS)
})
// 离场行同样按身份复用：同一个在跑行只造一次离场形态。
const leavingViews = new WeakMap<RunningRow, ViewRow>()
const rows = computed<ViewRow[]>(() => {
  const l = leavingRow.value
  if (!l) return baseRows.value
  let view = leavingViews.get(l.row)
  if (!view) {
    view = { ...l.row, leaving: true }
    leavingViews.set(l.row, view)
  }
  const out: ViewRow[] = [...baseRows.value]
  out.splice(Math.min(l.at, out.length), 0, view)
  return out
})
// 倒序找最后一条满足条件的条目编号：不复制整段数组。
function lastEntryId(match: (e: ChatEntry) => boolean): string | undefined {
  const list = props.entries
  for (let i = list.length - 1; i >= 0; i--) if (match(list[i]!)) return list[i]!.id
  return undefined
}
const lastUserId = computed(() => lastEntryId((e) => e.kind === 'user' && e.sender.kind === 'user')) // 云鸢送的、别的会话发来的都不是用户亲手写的话，「已读」只跟着用户自己的最后一条（本机气泡另算，见 show-delivered）
const runningTurn = computed(() => runningTurnOf(props.entries))
// 强制送达按钮只挂在排队中的最后一条（画成气泡的那种）上：原生能力一次送出排队里的全部，一个按钮就够。
const lastQueuedBubbleId = computed(() => lastEntryId((e) => e.kind === 'user' && e.delivery === 'native_queued' && (e.sender.kind === 'user' || e.attachments.length > 0)))
// 代管队列取消当前轮后先送队首。终端自己的队列仍把操作挂在最后一条。
const forceBubbleId = computed(() => {
  if (props.managedQueue) return props.entries.find((e) => e.kind === 'user' && e.delivery === 'native_queued')?.id
  return lastEntryId((e) => e.kind === 'user' && (e.sender.kind === 'user' || e.attachments.length > 0) && (e.delivery === 'native_queued' || (e.delivery === 'unread' && e.deliveryReason === DELIVER_REASON_WAITING_TOOL)))
})
const lastModelStopTurn = computed(() => lastEntryId((e) => e.kind === 'turn' && e.endReason === 'model_error'))

// 「正在工作 · 用时」：只看最后一轮是否 running，时间从记录里的开始时间算（刷新页面也不归零）。
// 秒级时钟由 ChatView 提供出去，只有要计时的子组件（正在工作行、子任务行 / 条 / 弹框）自己读；
// ChatView 的渲染不读它（I4）。结束分隔线只读本地日界：同一天内值不变，不会因时钟跳动重渲染。
const now = ref(Date.now())
provide(chatClockKey, now)
provide(chatModelLabelsKey, computed(() => props.modelLabels))
const dayStart = computed(() => new Date(now.value).setHours(0, 0, 0, 0))
let tick: ReturnType<typeof setInterval> | null = null
// 有一张开着的等待卡：这一轮停在等你，状态行写「在等你选择」，不写「正在工作」。
// 终端上已经离开这一题、只是在等结果时不算在等你：状态行照常写本轮的状态。
// 不挡输入的提问（waitQueued）智能体问完照常往下做，不让这一轮停在「等你」：卡留在原位，状态行照常写「正在工作」。
// 提问写「在等你选择」，审批与普通选项写「在等你决定」，和卡上的叫法一致。
const openWaiting = computed(() => props.entries.find((e): e is Extract<ChatEntry, { kind: 'waiting' }> => e.kind === 'waiting' && e.state === 'open' && !e.waitQueued && e.phase !== 'left' && (!runningTurn.value || e.turn === runningTurn.value.turn)))
// 压缩上下文：挂在开着的这一轮上，或（空闲时手动压缩）挂在对话上。等你的卡优先于压缩，压缩优先于「正在工作」。
const compactingSince = computed(() => (runningTurn.value ? runningTurn.value.compactingSince : props.idleCompactingSince))
const compacting = computed(() => !openWaiting.value && (runningTurn.value ? runningTurn.value.compactingSince !== undefined : props.idleCompactingSince !== undefined))
// 状态行风筝的姿态：准备中 > 等你 > 压缩 > 工作中。
const lineKite = computed<'preparing' | 'working' | 'compacting' | 'waiting'>(() => {
  if (props.phase === 'preparing' && !runningTurn.value) return 'preparing'
  if (openWaiting.value) return 'waiting'
  if (compacting.value) return 'compacting'
  return 'working'
})
// 状态行的文字与用时由 ChatWorkingLine 自己算；这里只给等你的那一句（它不随时钟变）。
const waitText = computed(() => (openWaiting.value ? (openWaiting.value.waitKind === 'question' ? chatAskMessages[locale.value].askWaitingLine : chatAskMessages[locale.value].askDecideLine) : ''))
const lastFailedTurn = computed(() => lastEntryId((e) => e.kind === 'turn' && e.state === 'done' && isDsrCode(e.endReason)))
// 每轮结束的分隔线（XKW6 追加 2）：做完、被停下、没做成、对话结束这几种，前面加上本地时区的结束时间；
// 模型侧停下与写了具体原因的失败照旧；没有结束时间（旧数据）只写原来的内容。
function endText(e: Extract<ChatEntry, { kind: 'turn' }>): string {
  const base = endBase(e)
  const at = base ? endTime(e) : null
  return at ? interpolate(words.value.turnEndAt, { at: at.label, text: base }) : base
}
function endTime(e: Extract<ChatEntry, { kind: 'turn' }>) {
  if (e.endReason === 'model_error') return null
  if (e.state === 'done' && isDsrCode(e.endReason) && endBase(e) !== words.value.turnFailed) return null
  return turnEndTime(e.endedAt, dayStart.value, locale.value)
}
const lastTurnId = computed(() => lastEntryId((e) => e.kind === 'turn'))
// 答完了、后台还有任务在跑：只对最近一轮，且对话在 ready（等你与失败不走这里）；数变成 0 立刻回到原来的结尾。
function backgroundEndText(e: Extract<ChatEntry, { kind: 'turn' }>): string {
  const holds = props.phase === 'ready' && e.id === lastTurnId.value ? holdEndText(props.watchlist) : ''
  if (holds) return holds
  const n = props.backgroundShells ?? 0
  if (props.phase !== 'ready' || n <= 0 || e.id !== lastTurnId.value) return ''
  return interpolate(n === 1 ? words.value.turnBackgroundOne : words.value.turnBackground, { n })
}
/** 结尾行的等待图标：只在这一行写的就是在等什么、且后台没有任务在跑时出现；后台在跑仍是原来的点。 */
function holdMark(e: Extract<ChatEntry, { kind: 'turn' }>) {
  if ((props.backgroundShells ?? 0) > 0 || !backgroundEndText(e) || endBase(e) !== holdEndText(props.watchlist)) return null
  return holdKind(props.watchlist)
}
function endBase(e: Extract<ChatEntry, { kind: 'turn' }>): string {
  if (e.endReason === 'model_error') return words.value.turnModelStopped
  // 云鸢失败码：最近一轮的原因与下一步在下面的卡片里，这里只留一句；更早的几轮把原因写在分隔线上。
  // 没有具体原因的失败（agent_error）这一行也只留这一句，「原因不明」由卡片说。
  if (e.state === 'done' && isDsrCode(e.endReason)) return (props.failure && e.id === lastFailedTurn.value) || e.endReason === 'agent_error' ? words.value.turnFailed : dsrFailureView(e.endReason, locale.value).reason
  if (e.state === 'interrupted') return words.value.turnStopped
  // daemon 定稿：done + endReason 表示这一轮没做成，会话仍可继续。
  if (e.state === 'done' && e.endReason) return words.value.turnFailed
  if (e.state === 'ended') return words.value.turnEnded
  const background = backgroundEndText(e)
  if (background) return background
  return e.durationMs ? interpolate(words.value.turnDone, { t: formatDuration(e.durationMs, durTpl.value) }) : ''
}
const switchWords = computed(() => chatSwitchMessages[locale.value])
/** 分隔线：从这一轮起换成的模型 · 深度（原样取值转成可读名）。 */
function switchedText(model: string, effort?: string): string {
  return interpolate(switchWords.value.timelineSwitched, { target: agentModelLabel(model, effort, props.modelLabels) })
}
function noteText(k: 'compacted' | 'model_changed' | 'resumed'): string {
  return k === 'compacted' ? words.value.compacted : k === 'model_changed' ? words.value.modelChanged : words.value.resumed
}
const stateText = computed(() => {
  switch (props.load) {
    case 'loading':
      return conv.value.loading
    case 'resuming':
      return (props.resumeWaited ?? 0) >= 10 ? interpolate(conv.value.resumingWaited, { n: props.resumeWaited ?? 0 }) : conv.value.resuming
    case 'offline':
      return conv.value.unavailableOffline
    case 'gone':
      return conv.value.unavailableGone
    default:
      return ''
  }
})

// 版式（用户评审 v4 / v5）：
//   · 不到 780px：对话栏占满，不画竖线、两侧不另上色；
//   · 其余：对话栏 = 可用宽 − 两侧各 48，最宽 860，在主区居中——两侧对称，没有挂件压在一边。
const root = ref<HTMLElement | null>(null)
const scroller = ref<HTMLElement | null>(null)
const column = ref<HTMLElement | null>(null)
// 宽度与左右留白只在 chatColumn.ts 里定，群聊页共用同一份。
const { layout, frame } = useChatColumn(root)
let colRo: ResizeObserver | null = null

// 变更小条：有改动才挂。来源是用到的集成；「对话里编辑的」是记录里编辑 / 新建工具成功写过的路径（记录被截断、
// 没有改动内容的那次也算——工具说写成了），给卡上按来源筛。
const changes = computed(() => (props.workdir?.state === 'ok' && props.workdir.files.length ? props.workdir : null))
const sources = computed(() => integrationSources(props.entries))
const edited = computed(() => {
  const out = new Set<string>()
  for (const e of props.entries) {
    if (e.kind !== 'action' || (e.actionKind !== 'edit' && e.actionKind !== 'write' && e.actionKind !== 'delete') || e.status !== 'done') continue
    const p = e.change?.path ?? e.summary.path
    if (p) out.add(p)
  }
  return [...out]
})

// 看差异：变更卡里的文件（自会话开始）与动作行里的一次编辑（这一次编辑）用同一个框，同一时刻只开一个。
const diffView = ref<{ file: WorkdirFile | null; scope: 'session' | 'edit'; nth: EditNth | null; edit: { actionId: string; index: number; ref?: ConvBodyRef } | null; anchor: DialogAnchor | null }>({
  file: null, scope: 'session', nth: null, edit: null, anchor: null,
})
function openDiff(file: WorkdirFile, e: MouseEvent) {
  diffView.value = { file, scope: 'session', nth: null, edit: null, anchor: anchorOf(e) }
}
function loadDiffFor(path: string): Promise<string> {
  const v = diffView.value
  if (v.scope === 'edit' && v.edit) return props.loadEditDiff(v.edit.actionId, v.edit.index, v.edit.ref)
  return props.loadDiff(path)
}
provide(chatEditsKey, {
  open(a, nth, from) {
    const c = a.change
    if (!c || !a.edit) return
    const status = c.op === 'create' ? 'added' : c.op === 'delete' ? 'deleted' : 'modified'
    diffView.value = { file: { path: c.path, status, added: c.added, removed: c.removed }, scope: 'edit', nth, edit: a.edit, anchor: anchorOf(from) }
  },
})

// 完整输出：动作行与命令块经 chatBodyKey 交来引用，点开是只读的预览弹框（翻页取全文）。
const bodyView = ref<{ name: string; blobId: string; bytes: number } | null>(null)
provide(chatBodyKey, {
  open(ref, name) {
    if (props.sessionId) bodyView.value = { name, blobId: ref.id, bytes: ref.bytes }
  },
})

// 看大图：整页一个查看器，气泡与动作行经 chatImageViewerKey 交过来（哪一组、第几张、从哪儿点开）。
const viewer = ref<{ open: boolean; images: ViewerImage[]; index: number; anchor: DialogAnchor | null }>({ open: false, images: [], index: 0, anchor: null })
provide(chatImageViewerKey, {
  open(images, index, from) {
    viewer.value = { open: true, images, index, anchor: anchorOf(from) }
  },
  urlOf: (path) => props.images?.urlOf(path),
  want: (paths) => props.images?.want(paths),
})
// 文件小卡：正文与动作行经 chatPathsKey 拿到判断与打开；点开就是文件预览（可下载）。
const filePreview = ref<(ResolvedPath & { mediaUrl?: string; autoplay?: boolean; onMediaReady?: (url: string, obtainedAt: number, durationMs?: number) => void }) | null>(null)
// 没有判断来源（宿主没给）就不打记号，路径照原文。
// 文件卡与路径记号用同一个来源对象：同一页同一路径只问一次（缓存按来源对象记）。
if (props.files) {
  const src = props.files
  const source: ChatPathSource = { resolve: src.resolve, probe: src.probe, locate: src.locate, open: (p) => (filePreview.value = p) }
  provide(chatPathsKey, source)
  const probeHub = useFileProbe({
    source: () => source,
    online: () => props.machineOnline !== false,
    machineName: () => props.machineName ?? '',
    readonly: () => !!props.record,
  })
  provide(fileProbeKey, probeHub)
  // 视频卡：取址与状态在 props.videos；点画面打开同一个文件预览浮层，并带上已有的播放地址（本页暂存的先给，其次新鲜的缓存）。
  const videos = props.videos
  if (videos) {
    provide(chatVideoKey, {
      ...videos,
      open(path) {
        const loc = probeHub.locate(path)
        if (!loc) return
        filePreview.value = { ...loc, mediaUrl: videos.playUrl(path), autoplay: true, onMediaReady: (url, at, d) => videos.ready(path, url, at, d) }
      },
    })
  }
}

// 子任务弹窗（KQ3 设计 I1–I3、I10）：从输入框上方的子任务条打开；开关弹窗都不动正文的滚动位置
// （不写 scrollTop、不 scrollIntoView）。开着期间正文不跟随（following 为假）：新内容只记「有新消息」并锚定当前行；
// 关上时若正文已不在最底，记为「已松手」，位置原样不动。父条目消失（撤回、换窗）不关弹窗，保留最后一份；只有用户能关。
const subtaskView = ref<{ id: string; anchor: DialogAnchor | null } | null>(null)
const subtaskLive = computed<ActionEntry | null>(() => {
  const id = subtaskView.value?.id
  if (!id) return null
  return (props.entries.find((e) => e.kind === 'action' && e.id === id && e.subtask) as ActionEntry | undefined) ?? null
})
let subtaskLast: ActionEntry | null = null
const subtaskAction = computed<ActionEntry | null>(() => {
  const v = subtaskView.value
  if (!v) return null
  if (subtaskLive.value) subtaskLast = subtaskLive.value
  return subtaskLast && subtaskLast.id === v.id ? subtaskLast : null
})
function openSubtask(id: string, e: MouseEvent) {
  subtaskLast = null
  subtaskView.value = { id, anchor: anchorOf(e) }
}
function closeSubtask() {
  subtaskView.value = null
  const el = scroller.value
  if (el && el.scrollHeight - el.scrollTop - el.clientHeight > BOTTOM_EPS) released.value = true
}
// 切换对话：弹窗里的内容属于旧对话，直接收起（不是用户在正文里翻动，不改松手状态）。
watch(() => props.sessionId, () => (subtaskView.value = null))

function toBottom() {
  const el = scroller.value
  if (!el) return
  released.value = false
  el.scrollTop = el.scrollHeight
}

// 回到最新（用户评审 v4）：往上翻过一屏的四分之一以上才出现；离开底部期间又来了新内容，按钮上带一个小圆点和「有新消息」。
// 回到底部（滚回去或点按钮）就自动消失；停在底部时内容变长（新消息、流式增长）就跟着到底。
// 缓存不含尾部（detached，跳到很早的地方之后）：按钮恒显示，尾部来过新内容时带圆点；点了由宿主整窗换成最新一窗再贴底。
const away = ref(false)
const fresh = ref(false)
// 「跟随」与「回到最新」按钮分开判：按钮用 away（离底超过 max(48, 四分之一屏) 才出现）；
// 跟随用 released——用户往上滚过就立刻松手（哪怕只滚了一两下，还没到按钮出现的距离），内容再变高也不拉回去；
// 只有回到真正的底部（几个像素内）、或点「回到最新」/程序主动贴底，才重新跟随。否则正在输出时往上滑，头几下总被拉回底部。
const released = ref(false)
// 跳转定位期间不贴底（定位本身会让「离底」一时判不准）。
const holdFollow = ref(false)
const following = () => !released.value && !props.detached && !holdFollow.value && !subtaskView.value
function atBottom(el: HTMLElement) {
  return el.scrollHeight - el.scrollTop - el.clientHeight < Math.max(48, el.clientHeight * 0.25)
}
const BOTTOM_EPS = 4
// 分清用户滚动与程序滚动：渲染窗自己写 scrollTop（锚定补偿、定位）后登记落点，随后的滚动事件按落点认；
// 点刻度 / 子任务这类定位在一小段时间内整体不算用户滚动。贴底、回到最新只会往下，不会被误认。
let lastTop = 0
let expectTop: number | null = null
let ignoreUserUntil = 0
function wrote(top: number) {
  expectTop = top
}
function ignoreUserScroll(ms: number) {
  ignoreUserUntil = Date.now() + ms
}
function onScroll() {
  const el = scroller.value
  if (!el) return
  const top = el.scrollTop
  const own = expectTop !== null && Math.abs(top - expectTop) <= 1
  if (own) expectTop = null
  // 内容变矮（渲染窗把行换成估高占位、占位重算高度）时，浏览器把 scrollTop 夹到新的最大值：上一次的位置已经超出现在能到的最底，
  // 这次落在最底只是被夹过来的，既不是用户滚到底（不能因此恢复跟随），也不是用户往上滚。
  const maxTop = el.scrollHeight - el.clientHeight
  const clamped = lastTop > maxTop + 1 && top >= maxTop - 1
  if (clamped) {
    // 保持原状
  } else if (maxTop - top <= BOTTOM_EPS) released.value = false
  else if (top < lastTop && !own && Date.now() >= ignoreUserUntil) released.value = true
  lastTop = top
  away.value = !atBottom(el)
  if (!away.value) fresh.value = false
  rw.capture()
  rw.schedule()
}
let wantLatest = false
function toLatest() {
  if (props.detached) {
    wantLatest = true
    emit('latest')
    return
  }
  const el = scroller.value
  if (!el) return
  released.value = false
  const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  el.scrollTo({ top: el.scrollHeight, behavior: reduce ? 'auto' : 'smooth' })
}
watch(
  () => props.detached,
  async (d, was) => {
    if (d || !was || !wantLatest) return
    wantLatest = false
    await nextTick()
    rw.refresh()
    toBottom()
  },
)
// 用户松手后又来了新内容（还没到「离底」那么远）也要给出按钮，不然既不跟随、也没有回去的入口。
const showLatest = computed(() => away.value || !!props.detached || (released.value && fresh.value))
const showFresh = computed(() => (props.detached ? !!props.tailNew : fresh.value))
const lastId = computed(() => props.entries[props.entries.length - 1]?.id)
let seenLast: string | undefined
function onColumnResize() {
  if (following()) toBottom()
  else {
    if (lastId.value !== seenLast && !props.detached) fresh.value = true
    rw.restore()
  }
  seenLast = lastId.value
}
// 首次读到内容才无条件到底；之后（重新载入、整窗换新）只有还在跟随时才到底，用户翻上去看的位置不能被抽走。
let everReady = props.load === 'ready'
watch(
  () => props.load === 'ready',
  async (ok) => {
    if (!ok) return
    const first = !everReady
    everReady = true
    await nextTick()
    if (first || following()) toBottom()
  },
)

// ── 渲染窗：只挂视口附近的行，其余合成占位；展开状态上提到这里，卸载再挂回照旧。 ──
const expandState = reactive(new Map<string, boolean>())
provide(chatExpandKey, {
  get: (k) => expandState.get(k) ?? false,
  set: (k, v) => (v ? expandState.set(k, true) : expandState.delete(k)),
})
const list = ref<HTMLElement | null>(null)
// 跳转目标在定位完成前钉住不卸。
const jumpPin = ref<string | null>(null)
function rowWeight(r: ViewRow): number {
  return r.type === 'entry' ? navWeightOfEntry(r.entry) : 40
}
function rowPinned(r: ViewRow): boolean {
  if (r.type === 'running') return true
  if (r.key === jumpPin.value) return true
  return r.type === 'entry' && r.entry.kind === 'waiting' && r.entry.state === 'open'
}
function rowSeqs(r: ViewRow): number[] {
  const all = r.type === 'entry' || r.type === 'thought' ? [r.entry.seq] : r.type === 'subtask' ? [r.action.seq] : r.actions.map((a) => a.seq)
  return all.filter((q) => q > 0 && q < LOCAL_SEQ_BASE)
}
// 往上 / 往后：视口离缓存边缘不到 3 屏、或那一侧剩下的行不到 40 行就向宿主要（I3.5）。
const PREFETCH_SCREENS = 3
const PREFETCH_ROWS = 40
const activeIds = ref<Set<string>>(new Set())
let lastViewport = ''
function onView(v: RenderView) {
  const all = rows.value
  if (v.first >= 0) {
    const ids = new Set<string>()
    let lo = Infinity
    let hi = -Infinity
    for (let i = v.first; i <= v.last; i++) {
      const r = all[i]!
      if (r.type === 'entry' && r.entry.kind === 'user') ids.add(r.entry.id)
      for (const q of rowSeqs(r)) {
        lo = Math.min(lo, q)
        hi = Math.max(hi, q)
      }
    }
    let gLo = lo
    let gHi = hi
    for (let i = v.guardFirst; i >= 0 && i <= v.guardLast; i++) {
      for (const q of rowSeqs(all[i]!)) {
        gLo = Math.min(gLo, q)
        gHi = Math.max(gHi, q)
      }
    }
    const same = ids.size === activeIds.value.size && [...ids].every((x) => activeIds.value.has(x))
    if (!same) activeIds.value = ids
    if (Number.isFinite(lo)) {
      const key = `${lo}|${hi}|${gLo}|${gHi}`
      if (key !== lastViewport) {
        lastViewport = key
        emit('viewport', { lo, hi, guardLo: gLo, guardHi: gHi })
      }
    }
  }
  if (props.load !== 'ready' || v.height <= 0 || holdFollow.value) return
  if (props.olderMore && !props.loadingOlder && (v.aboveTop < PREFETCH_SCREENS * v.height || v.first < PREFETCH_ROWS)) emit('older')
  if (props.detached && props.newerMore && !props.loadingNewer && (v.belowBottom < PREFETCH_SCREENS * v.height || all.length - 1 - v.last < PREFETCH_ROWS)) emit('newer')
}
// 行模板里的事件处理器与函数 ref 按行 key 各记一份（I3）：数据没变时行组件拿到的每个 prop 都与上一次引用相等；
// 处理器被调用时才按 key 从当前 rows 查那一行，不在模板里写引用循环变量的内联函数。
type WaitingEntry = Extract<ChatEntry, { kind: 'waiting' }>
interface RowHandlers {
  retry: () => void
  withdraw: () => void
  putBack: () => void
  answerForm: (answers: FormAnswer[], label: string) => void
  chatForm: () => void
  withdrawReply: () => void
  resendReply: () => void
  pick: (index: number) => void
}
function rowEntry(key: string): ChatEntry | undefined {
  const r = rows.value.find((x) => x.key === key)
  return r?.type === 'entry' ? r.entry : undefined
}
const handlerMemo = new Map<string, RowHandlers>()
function rowHandlers(key: string): RowHandlers {
  let h = handlerMemo.get(key)
  if (h) return h
  const waiting = (): WaitingEntry | undefined => {
    const e = rowEntry(key)
    return e?.kind === 'waiting' ? e : undefined
  }
  const deliveryId = (): string | undefined => {
    const e = rowEntry(key)
    return e?.kind === 'user' ? e.deliveryId : undefined
  }
  h = {
    retry: () => {
      const id = deliveryId()
      if (id) emit('retryDelivery', id)
    },
    withdraw: () => {
      const id = deliveryId()
      if (id) emit('withdrawDelivery', id)
    },
    putBack: () => {
      const id = deliveryId()
      if (id) emit('putBackDelivery', id)
    },
    answerForm: (answers, label) => {
      const e = waiting()
      if (e) emit('answerForm', e, answers, label)
    },
    chatForm: () => {
      const e = waiting()
      if (e) emit('chatForm', e)
    },
    withdrawReply: () => {
      const e = waiting()
      if (e) emit('withdrawReply', e)
    },
    resendReply: () => {
      const e = waiting()
      if (e) emit('resendReply', e)
    },
    pick: (index) => {
      const e = waiting()
      if (e) emit('pick', e, index)
    },
  }
  handlerMemo.set(key, h)
  return h
}
const refMemo = new Map<string, (el: unknown) => void>()
function rowRef(key: string): (el: unknown) => void {
  let f = refMemo.get(key)
  if (!f) {
    f = (el) => rw.track(key, el as Element | null)
    refMemo.set(key, f)
  }
  return f
}
// 行被卸载（key 不在 rows 里）时丢掉它的记忆。
watch(
  baseRows,
  () => {
    for (const k of handlerMemo.keys()) if (!prevRowMap.has(k)) handlerMemo.delete(k)
    for (const k of refMemo.keys()) if (!prevRowMap.has(k)) refMemo.delete(k)
  },
  { flush: 'post' },
)
const rw = useRenderWindow<ViewRow>({
  rows: () => rows.value,
  weight: rowWeight,
  scroller,
  list,
  pinned: rowPinned,
  stickTail: () => !props.detached && !away.value,
  following,
  toBottom,
  wrote,
  onView,
})
const blocks = rw.blocks
// 补页 / 往后取的「正在读取」行出现、消失会改变视口上方的高度：同样锚定。
watch(() => [props.loadingOlder, props.loadingNewer], () => rw.restore(), { flush: 'post' })

// ── 刻度条与跳转 ──
const ticks = computed(() => (props.nav ? navTicks(props.nav.entries) : []))
const showRail = computed(() => layout.value.mode === 'center' && props.load === 'ready' && ticks.value.length > 0 && !(props.availability && props.availability !== 'ok'))
const reduceMotion = () => !!window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
let unpinTimer: ReturnType<typeof setTimeout> | null = null
function releasePin(ms: number) {
  if (unpinTimer) clearTimeout(unpinTimer)
  unpinTimer = setTimeout(() => {
    unpinTimer = null
    jumpPin.value = null
    holdFollow.value = false
    rw.schedule()
  }, ms)
}
/** 把一行定位到可视区顶边 + 16px：先钉住挂上，再按实测位置滚过去（≤ 2 屏平滑，否则直接到位）。 */
async function goToRow(key: string, smoothOk: boolean) {
  const el = scroller.value
  if (!el) return
  holdFollow.value = true
  jumpPin.value = key
  rw.refresh()
  await nextTick()
  const top = rw.rowTop(key)
  const far = top === null || Math.abs(top - el.scrollTop) > 2 * el.clientHeight
  const smooth = smoothOk && !far && !reduceMotion()
  ignoreUserScroll(smooth ? 900 : 200)
  rw.scrollToKey(key, JUMP_OFFSET, smooth)
  away.value = !atBottom(el)
  released.value = el.scrollHeight - el.scrollTop - el.clientHeight > BOTTOM_EPS
  rw.schedule()
  // 平滑滚动走完之前钉着；直接到位的等两帧（周边的行挂上、量完）再放开。
  releasePin(smooth ? 800 : 120)
}
const JUMP_OFFSET = 16
/** 点刻度 / 标签：在缓存里就直接滚过去，不在就交给宿主按 seq 取一窗。 */
function onTick(seq: number, id: string) {
  if (props.jump) emit('jumpClear')
  const row = rows.value.find((r) => r.type === 'entry' && r.entry.id === id)
  if (row) {
    void goToRow(row.key, true)
    return
  }
  holdFollow.value = true
  emit('jump', seq)
}
// 跳转在途：请求发出 300ms 内回来就不显示浮条（避免闪）。
const jumpPillShown = ref(false)
// 补齐中：pending 满 400ms 才出浮层（短暂补齐不闪）；failed 立刻出；离开尾部（detached）时不显示。
const SYNC_PILL_DELAY_MS = 400
const syncDelayed = ref(false)
let syncTimer: ReturnType<typeof setTimeout> | null = null
watch(
  () => props.sync ?? 'idle',
  (st) => {
    if (syncTimer) clearTimeout(syncTimer)
    syncTimer = null
    if (st === 'pending') {
      syncDelayed.value = false
      syncTimer = setTimeout(() => (syncDelayed.value = true), SYNC_PILL_DELAY_MS)
    } else syncDelayed.value = st === 'failed'
  },
  { immediate: true },
)
const syncShown = computed(() => !props.detached && props.load === 'ready' && (props.sync === 'failed' || (props.sync === 'pending' && syncDelayed.value)))
let pillTimer: ReturnType<typeof setTimeout> | null = null
watch(
  () => props.jump?.state ?? null,
  (st) => {
    if (pillTimer) clearTimeout(pillTimer)
    pillTimer = null
    if (st === 'loading') {
      jumpPillShown.value = false
      pillTimer = setTimeout(() => (jumpPillShown.value = true), 300)
    } else jumpPillShown.value = st === 'failed'
    if (!st && !jumpPin.value) holdFollow.value = false
  },
  { immediate: true },
)
// 目标进了缓存（跳转那一窗回来了）：以它为中心挂上、无动画定位到顶边 + 16，再清掉跳转。
// 目标在跳之前被撤回：定位到窗口里 seq ≥ 它的第一条用户发言；都没有就定位到锚条（seq ≤ 它的最后一条）。
watch(
  () => [props.jump?.seq, props.jump?.state, props.entries] as const,
  async () => {
    const j = props.jump
    if (!j || j.state !== 'loading') return
    const seqs = props.entries.filter((e) => e.seq > 0 && e.seq < LOCAL_SEQ_BASE).map((e) => e.seq)
    if (!seqs.length || Math.min(...seqs) > j.seq || Math.max(...seqs) < j.seq) return
    const all = rows.value
    const isUser = (r: ViewRow) => r.type === 'entry' && r.entry.kind === 'user'
    const target =
      all.find((r) => isUser(r) && r.type === 'entry' && r.entry.seq === j.seq) ??
      all.find((r) => isUser(r) && r.type === 'entry' && r.entry.seq >= j.seq) ??
      [...all].reverse().find((r) => rowSeqs(r).some((q) => q <= j.seq))
    if (!target) return
    if (!all.some((r) => rw.mounted.value.has(r.key))) rw.reset()
    await goToRow(target.key, false)
    emit('jumpClear')
  },
  { flush: 'post' },
)
function retryJump() {
  const j = props.jump
  if (j) emit('jump', j.seq)
}
// 跳转失败时用户自己滚动：收起浮条。
function onUserScrollIntent() {
  if (props.jump?.state === 'failed') emit('jumpClear')
}

// 取页的滚动意图（I5）：只认用户输入（滚轮、触摸拖动、对话区里的翻页键），程序滚动、贴底、重排都不算。
// 被卸掉的那一侧 held 时，用户在边缘（视口那一侧不到 1 屏；内容不够滚也算）朝那一侧输入，一串输入（相邻间隔不到 300ms）只放行第一个符合条件的事件。
const INTENT_BURST_MS = 300
const intentAt = { up: -Infinity, down: -Infinity }
const intentFired = { up: false, down: false }
function pageIntent(dir: 'up' | 'down') {
  const t = Date.now()
  if (t - intentAt[dir] >= INTENT_BURST_MS) intentFired[dir] = false
  intentAt[dir] = t
  if (intentFired[dir]) return
  const el = scroller.value
  if (!el || props.load !== 'ready') return
  if (dir === 'up') {
    if (!props.olderHeld || !props.olderMore || props.loadingOlder || el.scrollTop >= el.clientHeight) return
    intentFired.up = true
    emit('older', { intent: true })
  } else {
    if (!props.detached || !props.newerHeld || !props.newerMore || props.loadingNewer || el.scrollHeight - el.scrollTop - el.clientHeight >= el.clientHeight) return
    intentFired.down = true
    emit('newer', { intent: true })
  }
}
function onScrollWheel(e: WheelEvent) {
  onUserScrollIntent()
  if (e.ctrlKey || !e.deltaY) return
  pageIntent(e.deltaY < 0 ? 'up' : 'down')
}
let touchY: number | null = null
function onTouchStart(e: TouchEvent) {
  onUserScrollIntent()
  touchY = e.touches[0]?.clientY ?? null
}
function onTouchMove(e: TouchEvent) {
  const y = e.touches[0]?.clientY
  if (y === undefined || touchY === null) return
  const dy = y - touchY
  touchY = y
  if (dy) pageIntent(dy > 0 ? 'up' : 'down') // 手指往下拖 = 内容往上走
}
function onScrollKey(e: KeyboardEvent) {
  if (e.ctrlKey || e.metaKey || e.altKey || isEditableTarget(e.target)) return
  if (e.key === 'PageUp' || e.key === 'ArrowUp' || e.key === 'Home') pageIntent('up')
  else if (e.key === 'PageDown' || e.key === 'ArrowDown' || e.key === 'End') pageIntent('down')
}

// 右侧空白里的滚轮滚对话流（I1.2）：缩放手势不转发；按行 / 按页的滚动换算成像素；浮层自己能滚时让它滚。
function onGutterWheel(e: WheelEvent) {
  if (e.ctrlKey) return
  const t = e.target instanceof Element ? e.target : null
  if (t?.closest('[data-nav-scrollable]')) return
  const el = scroller.value
  if (!el) return
  const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaMode === 2 ? e.deltaY * el.clientHeight : e.deltaY
  if (!dy) return
  if (typeof el.scrollBy === 'function') el.scrollBy({ top: dy })
  else el.scrollTop += dy
  onUserScrollIntent()
  pageIntent(dy < 0 ? 'up' : 'down')
  e.preventDefault()
}
onMounted(() => {
  if (column.value && typeof ResizeObserver !== 'undefined') {
    seenLast = lastId.value
    colRo = new ResizeObserver(onColumnResize)
    colRo.observe(column.value)
  }
  rw.refresh()
  tick = setInterval(() => (now.value = Date.now()), 1000)
  void nextTick(toBottom)
})
onBeforeUnmount(() => {
  if (syncTimer) clearTimeout(syncTimer)
  colRo?.disconnect()
  if (tick) clearInterval(tick)
  if (leavingTimer) clearTimeout(leavingTimer)
  if (unpinTimer) clearTimeout(unpinTimer)
  if (pillTimer) clearTimeout(pillTimer)
})
</script>

<template>
  <div
    ref="root"
    class="chv"
    :class="[`lay-${layout.mode}`, { 'chat-dropping': dropping, only: availability && availability !== 'ok' }]"
    :style="frame"
    data-testid="chat-view"
    :data-layout="layout.mode"
  >
    <div v-if="availability && availability !== 'ok'" class="chv-only" :class="{ managed: availability === 'managedVersion' }" data-testid="chat-terminal-only">
      <p v-if="availability === 'managedVersion'" class="chv-managed-t" data-testid="chat-managed-version"><template v-for="(s, i) in keepPhrases(words.managedVersion)" :key="i"><span v-if="s.keep" class="chv-keep">{{ s.text }}</span><template v-else>{{ s.text }}</template></template></p>
      <p v-else-if="geekless">{{ words.needUpdate }}</p>
      <p v-else>{{ interpolate(availability === 'terminalOnly' ? words.terminalOnly : words.degraded, mode) }}</p>
      <div v-if="availability === 'managedVersion'" class="chv-btns">
        <button type="button" class="chv-btn chv-btn-main" data-testid="chat-to-tools" @click="emit('openTools')">{{ words.toTools }}</button>
        <button type="button" class="chv-btn" data-testid="chat-to-geek" @click="emit('geek')">{{ interpolate(words.toGeek, mode) }}</button>
      </div>
      <button v-else-if="geekless" type="button" class="chv-btn" data-testid="chat-to-update" @click="emit('updateMachine')">{{ words.toUpdate }}</button>
      <button v-else type="button" class="chv-btn" data-testid="chat-to-geek" @click="emit('geek')">{{ interpolate(words.toGeek, mode) }}</button>
    </div>
    <template v-else>
      <!-- 变更小条：在滚动区外、对话栏顶上，消息滚动时它不动；展开的卡片挂到 body，盖在消息上面。 -->
      <div v-if="changes && entries.length" class="chv-top" data-testid="chat-top">
        <div class="chv-col">
          <ChatChangesBar :workdir="changes" :sources="sources" :edited="edited" @open="openDiff" />
        </div>
      </div>
      <!-- 滚动元素只占「左侧空白 + 正文栏」这么宽：滚动条贴在正文栏右边缘；右侧空白是单独一层（刻度条在这里），滚轮转发给对话流。 -->
      <div class="chv-body">
        <div ref="scroller" class="chv-scroll" data-testid="chat-scroll" @scroll.passive="onScroll" @wheel.passive="onScrollWheel" @touchstart.passive="onTouchStart" @touchmove.passive="onTouchMove" @keydown="onScrollKey">
          <div ref="column" class="chv-col">
            <p v-if="stateText" class="chv-empty" :class="{ 'chv-resuming': load === 'resuming' }" role="status" data-testid="chat-state" :data-load="load"><ChatStatusKite v-if="load === 'resuming'" state="working" class="chv-resume-ic" />{{ stateText }}</p>
            <div v-else-if="load === 'failed'" class="chv-failed" data-testid="chat-load-failed">
              <p>{{ conv.loadFailed }}</p>
              <button type="button" class="chv-btn" @click="emit('retryLoad')">{{ conv.loadRetry }}</button>
            </div>
            <template v-else>
              <p v-if="loadingOlder" class="chv-older" role="status" data-testid="chat-older-loading">{{ conv.loading }}</p>
              <p v-if="!entries.length && emptyText !== ''" class="chv-empty" data-testid="chat-empty">{{ emptyText ?? words.empty }}</p>
              <div ref="list" class="chv-rows" data-testid="chat-rows">
                <template v-for="b in blocks" :key="b.key">
                  <div v-if="b.type === 'gap'" class="chv-gap" data-testid="chat-gap" :style="{ height: `${b.px}px` }" aria-hidden="true"></div>
                  <div v-else :ref="rowRef(b.key)" class="chv-row" :data-row-key="b.key">
                    <ChatActionRow v-if="b.row.type === 'actions'" :expand-key="b.row.key" :kind="b.row.kind" :server="b.row.server" :actions="b.row.actions" :halted="b.row.halted" />
                    <ChatRunningRow v-else-if="b.row.type === 'running'" :kind="b.row.kind" :command="b.row.command" :leaving="'leaving' in b.row" @gone="clearLeaving" />
                    <ChatThought v-else-if="b.row.type === 'thought'" :text="b.row.entry.text ?? ''" :expand-key="b.row.key" />
                    <ChatSubtaskLine v-else-if="b.row.type === 'subtask'" :action="b.row.action" @open="openSubtask" />
                    <template v-else>
                      <ChatNotice v-if="b.row.entry.kind === 'user' && b.row.entry.sender.kind !== 'user' && !b.row.entry.attachments.length" :text="b.row.entry.text" :sender="b.row.entry.sender" :delivery="b.row.entry.delivery" :refs="b.row.entry.refs" />
                      <ChatUserBubble
                        v-else-if="b.row.entry.kind === 'user'"
                        :entry="b.row.entry"
                        :show-delivered="b.row.entry.id === lastUserId || b.row.entry.id.startsWith('local:')"
                        :key-fill="keyFill"
                        :force="b.row.entry.id === forceBubbleId ? force : 'none'"
                        :force-all="forceAll"
                        :managed-queue="managedQueue"
                        :queue-withdraw="managedQueue || b.row.entry.id === lastQueuedBubbleId ? queueWithdraw : 'none'"
                        @force="emit('forceQueued')"
                        @fill-key="(a) => emit('fillKey', a)"
                        :onRetry="rowHandlers(b.key).retry"
                        @update="emit('updateMachine')"
                        :onWithdraw="rowHandlers(b.key).withdraw"
                        :put-back-blocked="putBackBlocked"
                        :onPutBack="rowHandlers(b.key).putBack"
                        @stop="emit('stopTurn')"
                        :geekless="geekless"
                        @geek="emit('geek')"
                      />
                      <div v-else-if="b.row.entry.kind === 'text'" class="chv-text" data-testid="chat-text">
                        <MarkdownRenderer :text="b.row.entry.text" :embeds="b.row.entry.embeds" variant="chat" />
                      </div>
                      <ChatQuestionCard
                        v-else-if="b.row.entry.kind === 'waiting' && b.row.entry.waitKind === 'question'"
                        :entry="b.row.entry"
                        :agent="agent"
                        :local-state="b.row.entry.menuId ? waitLocal?.[b.row.entry.menuId] : undefined"
                        :session-id="sessionId"
                        :onSubmit="rowHandlers(b.key).answerForm"
                        :onChat="rowHandlers(b.key).chatForm"
                        :onWithdraw="rowHandlers(b.key).withdrawReply"
                        :onResend="rowHandlers(b.key).resendReply"
                        :geekless="geekless"
                        @geek="emit('geek')"
                        @update="emit('updateMachine')"
                      />
                      <ChatWaitingCard
                        v-else-if="b.row.entry.kind === 'waiting'"
                        :entry="b.row.entry"
                        :agent="agent"
                        :local-state="b.row.entry.menuId ? waitLocal?.[b.row.entry.menuId] : undefined"
                        :geekless="geekless"
                        :onPick="rowHandlers(b.key).pick"
                        @geek="emit('geek')"
                        @update="emit('updateMachine')"
                      />
                      <template v-else-if="b.row.entry.kind === 'turn' && endText(b.row.entry)">
                        <div class="chv-end" data-testid="chat-turn-end" :data-state="b.row.entry.state">
                          <HoldMark v-if="holdMark(b.row.entry)" :key="watchlist?.sessionId" class="chv-hold" :kind="holdMark(b.row.entry)!" />
                          <i v-else-if="backgroundEndText(b.row.entry)" class="chv-pulse" aria-hidden="true"></i>
                          <span :title="endTime(b.row.entry)?.title">{{ endText(b.row.entry) }}</span>
                        </div>
                        <ModelStopLine v-if="b.row.entry.endReason === 'model_error'" class="chv-stop" :stop="b.row.entry.id === lastModelStopTurn ? modelStop : null" :login="login" :can-terminal="!geekless" @terminal="emit('geek')" />
                      </template>
                      <p v-else-if="b.row.entry.kind === 'note'" class="chv-note">{{ noteText(b.row.entry.noteKind) }}</p>
                      <p v-else-if="b.row.entry.kind === 'switched'" class="chv-note chv-switched" role="separator" data-testid="chat-switched">
                        <span>{{ b.row.entry.permissionMode ? t('sm.conv.switched', { mode: b.row.entry.permissionMode }) : switchedText(b.row.entry.model, b.row.entry.effort) }}</span>
                      </p>
                    </template>
                  </div>
                </template>
              </div>
              <p v-if="detached && loadingNewer" class="chv-older" role="status" data-testid="chat-newer-loading">{{ conv.loading }}</p>
              <ChatTurnFailure v-if="failure && !runningTurn && !detached" :code="failure.code" :failure="failure.failure" :model-labels="props.modelLabels" @action="(a) => emit('failureAction', a)" />
              <Transition name="km-line">
                <ChatWorkingLine
                  v-if="((phase === 'preparing' && !runningTurn) || runningTurn || phase === 'turn_running' || idleCompactingSince !== undefined) && !detached"
                  :kite="lineKite"
                  :started-at="runningTurn?.startedAt"
                  :compacting-since="compactingSince"
                  :wait-text="waitText"
                  :switching-mode="switchingMode"
                  :bare="!runningTurn && phase === 'turn_running'"
                  :data-testid="lineKite === 'preparing' ? 'chat-preparing' : 'chat-working'"
                  :data-waiting="openWaiting ? true : undefined"
                  :data-compacting="compacting ? true : undefined"
                />
              </Transition>
            </template>
          </div>
        </div>
        <div class="chv-gutter" data-testid="chat-gutter" @wheel="onGutterWheel">
          <ChatNavRail v-if="showRail" :ticks="ticks" :total="nav?.total ?? 0" :active="activeIds" :jumping="jump?.state === 'loading' ? jump.seq : undefined" @go="onTick" />
        </div>
        <div v-if="syncShown" class="chv-sync" :class="{ 'above-latest': showLatest }" data-testid="chat-sync-pill" :data-state="sync" role="status">
          <template v-if="sync === 'failed'">
            <span>{{ conv.syncFailed }}</span>
            <button type="button" class="chv-jump-retry" data-testid="chat-sync-retry" @click="emit('retrySync')">{{ conv.syncRetry }}</button>
          </template>
          <template v-else>{{ conv.syncLoading }}</template>
        </div>
        <div v-if="jump && jumpPillShown" class="chv-jump" role="status" data-testid="chat-jump-pill" :data-state="jump.state">
          <template v-if="jump.state === 'loading'">{{ conv.loading }}</template>
          <template v-else>
            <span>{{ conv.loadFailed }}</span>
            <button type="button" class="chv-jump-retry" data-testid="chat-jump-retry" @click="retryJump">{{ conv.loadRetry }}</button>
          </template>
        </div>
      </div>
      <div class="chv-foot">
        <div class="chv-col">
          <Transition name="chv-latest">
            <button v-if="showLatest" type="button" class="chv-latest" :class="{ fresh: showFresh }" data-testid="chat-to-latest" :data-fresh="showFresh" :data-detached="detached ? '' : undefined" @click="toLatest">
              <i v-if="showFresh" class="chv-latest-dot" aria-hidden="true"></i>
              <span>{{ showFresh ? words.newContent : words.toLatest }}</span>
              <i class="wb-ico" style="--src: url(/icons/chat/arrow-down.svg)" aria-hidden="true"></i>
            </button>
          </Transition>
          <ChatSubtaskBar :entries="entries" :record="record" @open="openSubtask" />
          <slot name="composer" />
        </div>
      </div>
    </template>
    <ImageViewer
      :open="viewer.open"
      :images="viewer.images"
      :index="viewer.index"
      :anchor="viewer.anchor"
      @update:index="(i) => (viewer.index = i)"
      @close="viewer.open = false"
    />
    <ChatFilePreview v-if="filePreview" :file="filePreview" @close="filePreview = null" />
    <Teleport v-if="bodyView && sessionId" to="body">
      <FilePreviewModal :name="bodyView.name" :conv-body="{ sessionId, blobId: bodyView.blobId, bytes: bodyView.bytes }" @close="bodyView = null" />
    </Teleport>
    <ChatSubtaskDialog :action="subtaskAction" :anchor="subtaskView?.anchor ?? null" :load="loadSubtask" @close="closeSubtask" />
    <ChatDiffViewer :file="diffView.file" :load="loadDiffFor" :anchor="diffView.anchor" :scope="diffView.scope" :nth="diffView.nth" @close="diffView.file = null" />
  </div>
</template>

<style scoped>
.chv { position: relative; display: flex; flex-direction: column; flex: 1; min-height: 0; height: 100%; background: var(--paper); }
.chv-body { position: relative; display: flex; flex-direction: column; flex: 1; min-height: 0; }
/* 滚动元素：居中版式宽 = 左侧空白 + 正文栏（滚动条落在正文栏右边缘）；占满版式整宽。锚定由渲染窗自己做（overflow-anchor 关掉）。 */
.chv-scroll { position: relative; flex: 1; min-height: 0; width: calc(var(--chv-x) + var(--chv-col)); overflow-y: auto; overscroll-behavior: contain; scrollbar-gutter: stable; overflow-anchor: none; }
.chv.lay-full .chv-scroll { width: 100%; }
/* 右侧空白：单独一层，滚轮转发给对话流；刻度条在这里。 */
.chv-gutter { position: absolute; top: 0; bottom: 0; left: calc(var(--chv-x) + var(--chv-col)); right: 0; z-index: 2; }
.chv.lay-full .chv-gutter { display: none; }
.chv-top { position: relative; z-index: 2; flex: none; padding-top: 12px; }
.chv-top + .chv-body > .chv-scroll .chv-col { padding-top: 12px; }
/* 消息滚到小条底下时，上沿渐隐，不留一行被硬切开的半截字。 */
.chv-top + .chv-body > .chv-scroll { -webkit-mask-image: linear-gradient(to bottom, transparent 0, #000 12px); mask-image: linear-gradient(to bottom, transparent 0, #000 12px); }
.chv-col { box-sizing: border-box; width: var(--chv-col); margin-left: var(--chv-x); padding: 0 var(--chv-pad); }
.chv-scroll .chv-col { display: flex; flex-direction: column; gap: 6px; width: auto; padding-top: 20px; padding-bottom: 24px; }
/* 行的容器与每一行：行间距与原来的栏内间距一致；没挂上的连续行合成一个占位块。 */
.chv-rows, .chv-row { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.chv-gap { flex: none; }
/* 补齐最新内容中 / 没补上：对话区底部居中一枚胶囊，绝对定位盖在内容上、不占位（出现与消失前后每一行的位置与高度都不变）。 */
.chv-sync {
  position: absolute; bottom: 12px; left: calc(var(--chv-x) + var(--chv-col) / 2); z-index: 3; transform: translateX(-50%);
  display: inline-flex; align-items: center; gap: 10px; height: 32px; padding: 0 14px;
  border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink);
  font-size: 12.5px; white-space: nowrap;
  box-shadow: 0 6px 18px rgba(var(--shadow-rgb), 0.16), 0 1px 3px rgba(var(--shadow-rgb), 0.1);
}
.chv.lay-full .chv-sync { left: 50%; }
/* 「回到最新」浮在同一处时让到它上面。 */
.chv-sync.above-latest { bottom: 52px; }
/* 跳转在途 / 失败：对话流上方居中一枚胶囊（与「回到最新」同一种样式）。 */
.chv-jump {
  position: absolute; top: 12px; left: calc(var(--chv-x) + var(--chv-col) / 2); z-index: 3; transform: translateX(-50%);
  display: inline-flex; align-items: center; gap: 10px; height: 32px; padding: 0 14px;
  border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink);
  font-size: 12.5px; white-space: nowrap;
  box-shadow: 0 6px 18px rgba(var(--shadow-rgb), 0.16), 0 1px 3px rgba(var(--shadow-rgb), 0.1);
}
.chv.lay-full .chv-jump { left: 50%; }
.chv-jump-retry { padding: 2px 8px; border: 0; border-radius: 6px; background: none; font: inherit; color: var(--azure-ink); cursor: pointer; }
.chv-jump-retry:hover { background: var(--paper-3); }
.chv-text { min-width: 0; margin: 4px 0; font-size: 14.5px; line-height: 1.7; color: var(--ink); overflow-wrap: anywhere; }
.chv-end { display: flex; align-items: center; gap: 12px; margin: 10px 0 14px; font-size: 12px; color: var(--ink-faint); }
.chv-end::before, .chv-end::after { content: ''; flex: 1; height: 1px; background: var(--line-2); }
.chv-stop { margin: -4px 0 14px; }
.chv-note { margin: 8px 0; text-align: center; font-size: 12px; color: var(--ink-faint); }
.chv-switched { display: flex; align-items: center; gap: 10px; margin: 14px 0; }
.chv-switched::before, .chv-switched::after { content: ''; flex: 1; height: 1px; background: var(--line-2); }
.chv-switched > span { min-width: 0; overflow-wrap: anywhere; }
.chv-older { margin: 0; text-align: center; font-size: 12px; color: var(--ink-faint); }
.km-line-enter-active { transition: opacity var(--km-dur-enter) var(--km-ease-out), transform var(--km-dur-enter) var(--km-ease-out); }
.km-line-leave-active { transition: opacity var(--km-dur-fade) var(--km-ease-in); }
.km-line-enter-from { opacity: 0; transform: translateY(4px); }
.km-line-leave-to { opacity: 0; }
.chv-hold { flex: none; width: 13px; height: 13px; margin: 0 -5px 0 0; }
.chv-pulse { width: 8px; height: 8px; border-radius: 50%; background: var(--azure); animation: chv-pulse 1.4s ease-in-out infinite; }
@keyframes chv-pulse { 50% { opacity: .3; } }
.chv-foot { position: relative; flex: none; padding: 4px 0 14px; }
.chv-foot .chv-col { position: relative; background: linear-gradient(to bottom, transparent, var(--paper) 14px); }
/* 回到最新：栏底居中的一枚胶囊，带字带阴影，浮在内容之上、和正文明显分开。 */
.chv-latest {
  position: absolute; left: 50%; bottom: calc(100% + 6px); z-index: 3; transform: translateX(-50%);
  display: inline-flex; align-items: center; gap: 6px; height: 32px; padding: 0 14px 0 12px;
  border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink);
  font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer;
  box-shadow: 0 6px 18px rgba(var(--shadow-rgb), 0.16), 0 1px 3px rgba(var(--shadow-rgb), 0.1);
}
.chv-latest:hover { background: var(--paper-3); }
.chv-latest:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.chv-latest .wb-ico { width: 14px; height: 14px; color: var(--ink-2); }
.chv-latest.fresh { color: var(--azure-ink); }
.chv-latest-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--azure); }
.chv-latest-enter-active, .chv-latest-leave-active { transition: opacity .16s ease, transform .16s ease; }
.chv-latest-enter-from, .chv-latest-leave-to { opacity: 0; transform: translate(-50%, 6px); }
.chv-empty { margin: 30vh 0 0; text-align: center; color: var(--ink-faint); }
.chv-resuming { display: flex; align-items: center; justify-content: center; gap: 8px; font-variant-numeric: tabular-nums; }
.chv-failed { display: flex; flex-direction: column; align-items: center; gap: 10px; margin-top: 30vh; color: var(--ink-2); }
.chv-failed p { margin: 0; }
.chv-only { margin: auto; display: flex; flex-direction: column; align-items: center; gap: 12px; color: var(--ink-2); }
.chv-only p { margin: 0; }
/* OpenCode 1.x：一句说明（按短语断行、末行不留孤字）+ 两个按钮并排，窄屏说明自然换行、按钮在下一行并排且各自不换行。 */
.chv-only.managed { padding: 0 16px; text-align: center; max-width: 420px; }
.chv-managed-t { text-wrap: balance; line-break: strict; overflow-wrap: anywhere; }
.chv-keep { white-space: nowrap; }
.chv-btns { display: flex; flex-wrap: wrap; justify-content: center; gap: 8px; }
.chv-btns .chv-btn { white-space: nowrap; min-height: 32px; }
.chv-btn-main { background: var(--azure-ink); border-color: var(--azure-ink); color: var(--on-accent); font-weight: 600; }
.chv-btn-main:hover { background: color-mix(in srgb, var(--azure-ink) 88%, var(--ink)); }
.chv-btn {
  padding: 6px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); font: inherit;
  color: var(--ink); cursor: pointer;
}
.chv-btn:hover { background: var(--paper-3); }
@media (prefers-reduced-motion: reduce) { .chv-pulse { animation: none; } .km-line-enter-from { transform: none; } .chv-latest-enter-active, .chv-latest-leave-active { transition: none; } }
</style>
