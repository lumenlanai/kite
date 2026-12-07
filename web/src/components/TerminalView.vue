<script setup lang="ts">
// 真·交互 TUI 镜像：把远端 PTY 渲染好的终端字节镜像进网页 xterm，
// 上行按键 / 尺寸。原生斜杠命令、shift+Tab 模式切换、自动放行、effort —— 全由 claude 原生 TUI
// 提供，kite 一个都不重造。父组件（SessionStage / TerminalGrid）以 :key="sid" 渲染一个或多个实例。
//
// 多终端舰桥：本组件是栅格的「单格单元」，可多实例化（每格一个、按 sessionId 路由，
// relay 天然隔离互不串台）。`active` 控制是否自动接键焦点——**只有焦点格 active=true 才 term.focus()**，
// xterm 仅在 DOM 有焦点时 onData 上行，故非焦点格不会捕获按键；非焦点格的 term.output 订阅仍各自实时刷新。
// 用户点本格或在格内输入会 emit `focus`，父组件据此切焦点格。
import { TermWriteQueue } from '../util/termWriteQueue'
import { isDeviceReply, isMouseReport } from '../util/termReports'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { Unicode11Addon } from '@xterm/addon-unicode11'
import { WebglAddon } from '@xterm/addon-webgl'
import '@xterm/xterm/css/xterm.css'
import { useSessionStore } from '../stores/session'
import { useFleetStore } from '../stores/fleet'
import { terminalObserver, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useConnStore } from '../stores/conn'
import { useTermPrefsStore, FONT_SIZE_MIN, FONT_SIZE_MAX, effectiveTermBg, LIGHT_DEFAULT_BG } from '../stores/termPrefs'
import { useThemeStore } from '../stores/theme'
import { useLinkGateStore } from '../stores/linkGate'
import { useViewport } from '../composables/useViewport'
import { useTermTouchGestures } from '../composables/useTermTouchGestures'
import { kite } from '../api/ws'
import { getLastTerminalSize, setLastTerminalSize } from '../api/termSize'
import { attachSessionFile, MAX_ATTACHMENT_BYTES } from '../api/attachments'
import { readMachineRef } from '../util/machineRef'
import { attachFileRef } from '../api/files'
import { hasNonTextClipboard, readClipboardImageFile } from '../util/clipboard'
import { TermWriteCoalescer } from '../util/termWriteCoalescer'
import { TermReattach, type ReattachAction } from '../util/termReattach'
import { config } from '../api/config'
import TermTipsPopover from './TermTipsPopover.vue'
import { autoRepaintGate } from '../util/autoRepaintGate'
import { prepareBracketedTerminalPaste } from '../util/termClipboard'
import { decideTermKey, shouldDisarmInterrupt, INTERRUPT_ARM_WINDOW_MS } from '../util/termKeymap'
import { t } from '../i18n'

// active 默认 true：单终端场景（会话舞台回落单格）即焦点格，行为与改造前一致（挂载自动接键）。
// passive：被动镜像格（PiP 缩略直播）——**不 fit 容器、不上报 resize、不上行按键**。
// 远端 PTY 尺寸由主视图/出生尺寸做主；xterm 按 getLastTerminalSize()（=镜像会话 PTY 出生尺寸）固定行列渲染，
// 缩放交给父容器 CSS transform。治「PiP 小盒子 fit 出极窄列数 → 把远端 TUI 重排挤乱 + 与主视图争抢 resize」。
// follow（[E 批 E2]）：输出恒跟随滚底（只读观察态防「交还时停在半截、不再跟随」）。
const props = withDefaults(defineProps<{ sessionId: string | null; active?: boolean; passive?: boolean; follow?: boolean }>(), {
  active: true,
  passive: false,
  follow: false,
})
// focus：用户点本格 / 在本格输入 → 通知父组件把本格切为焦点格（栅格焦点路由）。
const emit = defineEmits<{ focus: [] }>()
const session = useSessionStore()
const ent = useUsageGate()
// 到期只读锁仅作用于**自有机**：分享机（machine.owned===false）由 owner 承担计费、relay 不以
// grantee 自身订阅门控（guardSessionInput 对非严格 owner 早放行）；故 web 也不锁，否则 grantee 自身到期会误锁
// 其在分享机上的操作。owned 缺省（owner / 无主 → undefined|true）视作自有 → 锁。
const machineOwned = computed(() => {
  const s = fleet.sessions.find((x) => x.id === props.sessionId)
  const m = s ? fleet.machines.find((mm) => mm.id === s.machineId) : undefined
  return m?.owned !== false
})
const inputLocked = computed(() => ent.isLocked && machineOwned.value)
const linkGate = useLinkGateStore()
const fleet = useFleetStore() // 取本会话 kind（是否 shell）：Shift+Enter 软换行对 shell 回落原生回车
const conn = useConnStore() // 重连即强制重发尺寸：弥合断连期丢帧致 PTY cols 与 xterm 渲染列宽背离（残影·输入行重复）
const termPrefs = useTermPrefsStore() // 终端外观个性化（[#11]）：字体/字号/行高/背景色
// 窄屏闸：复用单一断点真相源 useViewport（innerWidth≤680）。
// 竖屏专属行为（窄屏默认字号播种 / visualViewport 重 fit / 双指 pinch 调字号）全以 isNarrow 为开关，
// 桌面（>680）一律 no-op，保零回归（AC-10）。
const { narrow: isNarrow } = useViewport()
const host = ref<HTMLElement | null>(null)
// xterm 挂载台：term.open 的真正容器。controller 态铺满 host（FitAddon
// 量它算行列）；follower 态钉成 PTY 网格的像素盒 + CSS transform 缩放适配容器（复用 passive PiP 的缩放思路）。
const stage = ref<HTMLElement | null>(null)

// ── 多端尺寸跟随──
// 残影第 11 轮根因链的触发器侧：每个非 passive 视图各自 fit 容器并上报 term.resize（last-writer-wins 打
// PTY）→ 桌面+移动交替观看 = SIGWINCH 乒乓 → 撞 claude 上游 resize 重绘漏擦 bug（#58906 家族，CJK 放大），
// 残影被画进权威字节流（快照忠实携带、切会话不消失）。修法：**最后交互者胜**——挂载默认 follower（不
// fit-上报，行列钉 PTY 权威行列 + 缩放适配），真实交互（打字/粘贴/移动端草稿发送）才认领 controller；
// 收到他端 term.size（relay 已排除本连接回声）即让位。SIGWINCH 只在控制权真实交接时发生一次。
// 兼容回落：PTY 行列未知（旧 daemon 快照无行列且无 term.size）→ 维持现行为（fit+上报），诚实不装懂。
// 「重绘」只对活会话有意义（ended/挂起会话没有活 PTY 可重绘）。
const sessionAlive = computed(() => !!props.sessionId && session.isRunning(props.sessionId))
// 会话真结束（不是挂起）时，CLI 被杀 / 崩溃来不及复位的鼠标跟踪要在本地复位：
// 否则冻结的这一格里指针一动 xterm 仍当鼠标上报（我们已不上行），滚轮也回不到本地回看。
const MOUSE_MODE_RESET = '\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l'
function releaseMouseModeIfEnded() {
  if (!props.sessionId || sessionAlive.value || session.isSuspended(props.sessionId)) return
  if (!term || term.modes.mouseTrackingMode === 'none') return
  term.write(MOUSE_MODE_RESET)
}
// PTY 权威行列（单一派生源：isFollower / 角标行列共用，[评审修·S2]）。
const followSize = computed(() => (props.sessionId ? session.ptySizeOf(props.sessionId) : null))
const isFollower = computed(() => {
  const sid = props.sessionId
  if (!sid || props.passive) return false
  // 跟随语义只对**活 PTY** 成立（[评审修·B4]）：ended/挂起会话没有可跟随的远端——最终屏照旧按容器
  // fit 铺排（旧行为），不钉死行列缩成小盒子、不挂无意义的「接管」入口。
  if (!sessionAlive.value) return false
  if (session.ownsTermSize(sid)) return false
  return !!followSize.value
})
const followCols = computed(() => followSize.value?.cols ?? 0)
const followRows = computed(() => followSize.value?.rows ?? 0)

// claimSizeControl 认领尺寸控制权（keydown/粘贴/移动端发送/角标按钮）：置 store 归属，
// 下方 ownsTermSize watch 统一走「清缩放样式 + forceResize（fit 容器 + 强制上报）」。
function claimSizeControl() {
  const sid = props.sessionId
  if (!sid || props.passive || inputLocked.value) return
  if (session.ownsTermSize(sid)) return
  session.claimTermSize(sid)
}

// claimOnArrival：人到场就认领尺寸控制权。挂载默认 follower 是为了不让「顺手看一眼」的第二
// 个观看端打 SIGWINCH 乒乓；但它把**唯一的观看端**也钉成了 PTY 出生时的行列——会话在没有终端的页面里起的
// （对话模式 / 本标签页还没挂过终端 → 80×24 兜底）或之后改过窗口，用户打开极客视图看到的就是一块只占左上角
// 的小网格，右侧与下方留白，直到打字 / 滚动才纠回。故两个「人到场」的时刻直接认领：本次挂载后第一份快照
// （见 onTermSnapshot 回调）与标签页重新可见。认领后 PTY 只在行列真变时才落一次 SIGWINCH（daemon 同尺寸短路），
// 此后每次窗口 / 版面变化照常 fit 上报。他端之后的 term.size 仍会让位，不会被本端反复抢回——这两个时刻
// 之外（resync 快照、重连、他端 resize 通告）一律不认领。
function claimOnArrival() {
  if (props.passive || props.follow || !sessionAlive.value) return // follow = 只读观察态（镜像只读期），只看不插手
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
  claimSizeControl()
}

// opencode 终端背景诚实告知：opencode（Bubbletea TUI）逐格填自身主题背景色（不透明）→
// xterm 把每格 bg 绘为不透明 → 盖住 kite 终端背景图；claude/codex 用默认 bg（透明）故能透出。
// kite 侧无法把 opencode**显式设**的 bg 一律视作透明（会误伤真想要黑底的内容，违红线 G1「不静默造假」）。
// 唯一干净解在 opencode 侧：改用透明/无背景主题（/theme 选 system，或主题 background:none，见 opencode
// issue），背景图即可透出。故对「opencode 会话 + 已设背景图」诚实告知 + 给可操作指引，
// 不静默留半盖黑屏假象。dismiss 后全局记住不再打扰。
const OPENCODE_BG_DISMISS_KEY = 'kite.opencodeBgNoticeDismissed'
function readOpencodeBgDismiss(): boolean {
  try {
    return localStorage.getItem(OPENCODE_BG_DISMISS_KEY) === '1'
  } catch {
    return false
  }
}
const bgNoticeDismissed = ref(readOpencodeBgDismiss())
const sessionVendor = computed(() => fleet.sessions.find((x) => x.id === props.sessionId)?.vendor ?? '')
const showOpencodeBgNotice = computed(
  () =>
    props.active &&
    !props.passive &&
    sessionVendor.value === 'opencode' &&
    !!termPrefs.prefs.bgImage &&
    !bgNoticeDismissed.value,
)
function dismissOpencodeBgNotice() {
  bgNoticeDismissed.value = true
  try {
    localStorage.setItem(OPENCODE_BG_DISMISS_KEY, '1')
  } catch {
    /* localStorage 不可用（隐私模式/测试）→ 仅本会话内 dismiss，不报错 */
  }
}

// 加载过渡遮罩：长 TUI 会话进入时一次性 term.write(snapshot) 是一大段全屏重绘
// ANSI——xterm 逐字节应用 + fit() 重排时肉眼可见「光标乱跳 / 逐行填充 / 文字重排」的混乱过渡（settle 后干净）。
// 用一层与终端同色的薄遮罩盖住这个过程，待快照写完 + fit 落定再淡入干净终端。初始 false（遮住）；
// teardownTerm 复位 false 让 term 重建时重新走加载态。空快照降级路 / 绝对超时兜底都必须揭开（否则旧 daemon
// 无 ring 时永远卡遮罩，违 G1 降级诚实可用）。
const terminalReady = ref(false)

// Ctrl+C 的两步：TUI 开着鼠标跟踪时普通拖拽形不成网页选区，
// 于是一次「想复制」的手势会直接把会话打断。没选中时第一次只提醒，1.5 秒内再按才真的打断；
// 期间按了别的键就当改了主意。打断能力一次不少，只是不再被顺手触发。
const interruptArmed = ref(false)
let interruptTimer: ReturnType<typeof setTimeout> | undefined

function armInterrupt() {
  interruptArmed.value = true
  clearTimeout(interruptTimer)
  interruptTimer = setTimeout(() => {
    interruptArmed.value = false
  }, INTERRUPT_ARM_WINDOW_MS)
}

function disarmInterrupt() {
  if (!interruptArmed.value) return
  interruptArmed.value = false
  clearTimeout(interruptTimer)
}
let revealTimer: ReturnType<typeof setTimeout> | null = null
let revealHardTimer: ReturnType<typeof setTimeout> | null = null
let revealRaf: ReturnType<typeof requestAnimationFrame> | null = null

let term: Terminal | null = null
let termTextarea: HTMLTextAreaElement | null = null // xterm 隐藏 helper textarea：capture 阶段截粘贴（修 #1）

// 移动端（≤680）helper textarea 一律 inputmode=none（[真机反馈⑩]，详见 initTerm 内调用处注释）；
// [真机反馈⑫] 再把 .focus() 本体 no-op：xterm 内部（mousedown/touch 路径）会直接调 textarea.focus()，
// 三处 term.focus() 守门拦不到它——移动端把方法换成 no-op、桌面/跨断点还原，任何 JS 路径都无法再聚焦它
// 唤系统键盘（原生 tap 聚焦由 kite.css 窄屏 pointer-events:none 断）。旋转/跨断点随 isNarrow 双向同步。
let termTextareaNativeFocus: (() => void) | null = null
function syncTermInputMode() {
  if (!termTextarea) return
  if (isNarrow.value) {
    termTextarea.setAttribute('inputmode', 'none')
    if (!termTextareaNativeFocus) {
      termTextareaNativeFocus = termTextarea.focus.bind(termTextarea)
      termTextarea.focus = () => {} // 移动端输入只走草稿层/键条，xterm textarea 不接焦点
    }
  } else {
    termTextarea.removeAttribute('inputmode')
    if (termTextareaNativeFocus) {
      termTextarea.focus = termTextareaNativeFocus
      termTextareaNativeFocus = null
    }
  }
}
watch(
  () => isNarrow.value,
  () => syncTermInputMode(),
)
let fit: FitAddon | null = null
// WebGL addon 引用：forceFullRepaint 需先清渲染器 model 缓存（见下），拿不到 addon 时
// （背景图模式不加载 / context-loss 已 dispose / WebGL 不可用）保持 null，重绘退化为纯 refresh。
let webglAddon: WebglAddon | null = null
let unsub: (() => void) | null = null
let unsubSnap: (() => void) | null = null
// 下行字节 rAF 写入合并：全屏 TUI 输出时削主线程逐帧 write 抖动、给按键回显留空档。
let writeQueue = new TermWriteQueue()
let writeCoalescer: TermWriteCoalescer | null = null
let ro: ResizeObserver | null = null
// 挂载后「布局落定」补 fit 的 rAF 句柄（真机修：切会话/切焦点格丢输入条）：onMounted 里 initTerm 的同步
// doFit() 可能跑在浏览器完成首帧布局 / 度量前（容器 clientHeight 偏小或被 0 尺寸护卫跳过），算出错误行数；
// 而后续同尺寸 refit 不会改变结果（只有真尺寸变化如切栅格模式才会重算）→ 行数一直错。用 rAF 等首帧落定后
// 再 fit 一次纠正。组件级句柄，卸载时取消，防泄漏 / 卸载后回调。
let mountFitRaf: ReturnType<typeof requestAnimationFrame> | null = null
let resizeTimer: ReturnType<typeof setTimeout> | null = null
let snapTimer: ReturnType<typeof setTimeout> | null = null
let lastCols = 0
let lastRows = 0
// seq 缺口自愈的组件侧状态：resync 单飞 + 节流 + 在途过期（纯时序职责，判定在状态机）。
let resyncTimer: ReturnType<typeof setTimeout> | null = null
let resyncExpireTimer: ReturnType<typeof setTimeout> | null = null
let resyncInFlight = false
let lastResyncAt = 0
// 最小间隔：持续过载（缺口连发）下限频快照请求；在途过期：回包丢失（闪断）不永久卡死后续轮次。
// 2000→800ms：端到端流控下缺口=弱链路在途封顶主动丢帧，快照即当下最有价值的字节
//（最新屏），800ms 让拥塞期画面/回显以亚秒级刷新收敛；daemon 渲一屏成本平凡（已证）。
const RESYNC_MIN_INTERVAL_MS = 800
const RESYNC_INFLIGHT_TIMEOUT_MS = 10000

// ── 竖屏键盘/旋转重 fit 信号源 + 双指 pinch 调字号──
// 句柄/状态提到 <script setup> 顶层：onMounted 注册、onBeforeUnmount 注销需跨闭包共享。仅 isNarrow（≤680）生效。
let vv: VisualViewport | null = null // 移动 visualViewport（键盘/旋转致可视区变化的信号源）；happy-dom 默认无 → null
let orientationTimer: ReturnType<typeof setTimeout> | null = null // 旋转后布局 settle 再补一发 fit 的延迟句柄
// visualViewport resize/scroll（键盘弹出 / 地址栏伸缩 / 旋转）→ 重 fit（仅窄屏）。doFit 自带 0 尺寸护卫，
// 真没尺寸就跳过、不会按 0 算坏列数。layout 收缩（--kb-vh）归；本监听只作更可靠的 fit 信号源
// （部分内核 visualViewport 变化不必然反映为 ResizeObserver）。
function onVisualViewport() {
  if (isNarrow.value) scheduleFit()
}

// 屏幕旋转 → 立即一发（旧尺寸→不更也无害）+ 250ms 后补一发（布局 settle 后按新尺寸真重排）。
function onOrientation() {
  scheduleFit()
  if (orientationTimer) clearTimeout(orientationTimer)
  orientationTimer = setTimeout(() => {
    orientationTimer = null
    scheduleFit()
  }, 250)
}

// 触摸手势状态机（抽进 useTermTouchGestures 以便单测）：单指滚动接管 + 双指 pinch 调字号。
// xterm6 的单指触摸滚动是死代码（Gesture.addTarget 从未被调），必须自己接管——路线实证与方向语义见
// 双指缩放结束时用 termPrefs.set 持久化字号，并校验范围。
// 深层监听负责重新布局和上报。字号未变而监听未触发时，由 scheduleFit 补做。
// pinchHud：pinch 时浮显当前字号（数字，无 i18n 依赖），松手 ~700ms 后清。仅窄屏生效、桌面 no-op。
const {
  onTouchStart: onTermTouchStart,
  onTouchMove: onTermTouchMove,
  onTouchEnd: onTermTouchEnd,
  onTouchCancel: onTermTouchCancel,
  pinchHud,
} = useTermTouchGestures({
  isNarrow: () => isNarrow.value,
  term: () => term,
  fontMin: FONT_SIZE_MIN,
  fontMax: FONT_SIZE_MAX,
  fallbackFontSize: () => termPrefs.prefs.fontSize,
  commitFontSize: (px) => {
    termPrefs.set('fontSize', px)
    scheduleFit()
  },
})

// 重连补屏拼接：快照/pending/baseSeq/晚到快照/
// 尺寸锚定的全部决策抽进纯状态机 TermReattach（@/util/termReattach，可 vitest 直测全时序）——本组件
// 只负责把事件（output/snapshot/空兜底/fit 落定）喂进去、把返回的动作序列执行到 xterm 上。
// 修复面（真实 cell 残影根因）：① 晚到快照 rebase + coalescer 保序 + 尾帧精确重放；
// ② 快照按 daemon 原生行列锚定写入（零 reflow），首快照应用前抑制 PTY resize 上报（掐错误初 fit 抖动）。
let reattach: TermReattach | null = null

// 内联和 blob 大小上限集中定义在 @/util/termLimits：
// inline base64 帧须稳过 relay `maxMessageSize`=4MB（gorilla SetReadLimit 超限会**关整条 WS 连接**，不止丢帧）。
// 会话附件现在统一走 api/attachments.ts → api/files.ts（申请槽 → PUT OSS → commit，上限 50MB），
// 不再经 relay 的 /v1/blobs（relay 上已固定回 410）。上传失败诚实提示、不静默丢（G1）。

// 上传瞬态状态条：把上传状态**移出终端字节流**——在活 TUI 镜像里 term.write 状态行会与
// agent 自身的全屏重绘交错（抢光标 / 残影并存）。改为浮在终端一角的 DOM 状态条：uploading（转圈）→
// done（已上传，自动消失 ~1.5s）→ failed/超限（红点，可手动关）。复用 i18n files.* 文案。可多条并存
// （一次拖入多文件各一条）。失败不自动消失（用户需看到）；成功 1.5s 自消失（不堆积）。
interface UploadNotice {
  id: number
  name: string
  state: 'uploading' | 'done' | 'failed'
  // failed 细分：tooBig（超限，带 limit MB 数）/ error（带 err 文本）/ pasteNoFile（剪贴板取图失败，
  // 微信/QQ 私有格式）。供模板按当前 locale 实时取文案。
  failKind?: 'tooBig' | 'tooMany' | 'error' | 'pasteNoFile'
  limit?: string
  err?: string
  current?: number
  total?: number
}
const uploadNotices = ref<UploadNotice[]>([])
let uploadNoticeSeq = 0
const UPLOAD_DONE_DISMISS_MS = 1500
const uploadDismissTimers = new Map<number, ReturnType<typeof setTimeout>>()

// 新建一条「上传中」notice，返回其 id（done/failed 据此就地更新）。
function startUploadNotice(name: string, current?: number, total?: number): number {
  const id = ++uploadNoticeSeq
  uploadNotices.value = [...uploadNotices.value, { id, name, state: 'uploading', current, total }]
  return id
}
function patchUploadNotice(id: number, patch: Partial<UploadNotice>) {
  const i = uploadNotices.value.findIndex((n) => n.id === id)
  if (i < 0) return
  const next = uploadNotices.value.slice()
  next[i] = { ...next[i], ...patch }
  uploadNotices.value = next
}
function finishUploadNotice(id: number) {
  patchUploadNotice(id, { state: 'done' })
  scheduleUploadDismiss(id) // done 短暂可见后自动消失
}
function failUploadNotice(id: number, patch: Partial<UploadNotice>) {
  patchUploadNotice(id, { state: 'failed', ...patch }) // failed 不自动消失，留给用户手动关
}
// 直接新建一条 failed notice（无「上传中」前态的场景：超限 / 剪贴板取图失败）。
function failNewNotice(name: string, patch: Partial<UploadNotice>) {
  const id = ++uploadNoticeSeq
  uploadNotices.value = [...uploadNotices.value, { id, name, state: 'failed', ...patch }]
}
function scheduleUploadDismiss(id: number) {
  clearUploadDismiss(id)
  uploadDismissTimers.set(
    id,
    setTimeout(() => {
      uploadDismissTimers.delete(id)
      dismissUploadNotice(id)
    }, UPLOAD_DONE_DISMISS_MS),
  )
}
function clearUploadDismiss(id: number) {
  const tm = uploadDismissTimers.get(id)
  if (tm) {
    clearTimeout(tm)
    uploadDismissTimers.delete(id)
  }
}
function dismissUploadNotice(id: number) {
  clearUploadDismiss(id)
  uploadNotices.value = uploadNotices.value.filter((n) => n.id !== id)
}
function clearAllUploadNotices() {
  for (const tm of uploadDismissTimers.values()) clearTimeout(tm)
  uploadDismissTimers.clear()
  uploadNotices.value = []
}
// 状态条文案（在模板里调 → 读 locale 实时切换；失败细分 tooBig/error）。
function uploadNoticeText(n: UploadNotice): string {
  if (n.total && n.total > 1) {
    if (n.state === 'uploading') {
      return t('files.batchUploading', {
        current: n.current ?? 1, total: n.total, limit: MAX_BATCH_UPLOAD_FILES, name: n.name,
      })
    }
    if (n.state === 'done') return t('files.batchUploaded', { total: n.total })
  }
  if (n.state === 'uploading') return t('files.uploading', { name: n.name })
  if (n.state === 'done') return t('files.uploaded', { name: n.name })
  if (n.failKind === 'tooBig') return t('files.uploadTooBig', { name: n.name, limit: n.limit ?? '' })
  if (n.failKind === 'tooMany') return t('files.batchTooMany', { limit: n.limit ?? '' })
  if (n.failKind === 'pasteNoFile') return t('files.paste.noFile')
  return t('files.uploadFailed', { name: n.name, err: n.err ?? '' })
}

// execActions 把 TermReattach 返回的动作序列执行到 xterm。
//
// 顺序契约（防拼接乱序，状态机注释详述）：
//   - flushLive / resize / write 经同一队列串行；上一次异步解析完成后才能同步 resize。
//     后续 live 字节排在整个快照/尾帧事务之后，不能插入其中。
//   - 最后一个 write **之后**的动作（scrollBottom / reveal / syncResize）挂其解析完成回调——
//     尤其 syncResize 会把 xterm 收敛回容器行列，若在快照字节尚未解析完就 resize，锚定即被
//     提前 reflow 打穿（term.write 异步解析、term.resize 同步生效）。
function execActions(acts: ReattachAction[]) {
  const run = (a: ReattachAction) => {
    switch (a.kind) {
      case 'fit':
        doFitNow()
        break
      case 'resize':
        // 锚定到快照原生行列（同行列 no-op）；term 半拆/异常时忽略（后续 fit 收敛兜底）。
        try {
          if (term && (term.cols !== a.cols || term.rows !== a.rows)) term.resize(a.cols, a.rows)
        } catch {
          /* 渲染器内部异常 → 忽略，回落 fit 路径 */
        }
        break
      case 'write':
        term?.write(a.data)
        break
      case 'writeLive':
        writeCoalescer?.push(a.data)
        break
      case 'flushLive':
        writeCoalescer?.flush()
        break
      case 'scrollBottom':
        // 快照重放后回到 live 屏 = 显式「回到最新」语义：一并重开贴底意向（此前用户上滚看历史的
        // 意向已随那一屏作废——屏都换成权威最新屏了，停在旧位置只会看到不连续的中段）。
        stickBottom = true
        term?.scrollToBottom?.()
        releaseMouseModeIfEnded() // 已结束会话的最终屏重放里可能带着鼠标跟踪开关，重放完复位
        break
      case 'reveal':
        scheduleReveal()
        break
      case 'syncResize':
        // 清 dedup 基线强制上报一次（快照应用后与容器/daemon PTY 收敛；同尺寸由 daemon 侧短路）。
        lastCols = 0
        lastRows = 0
        doFitNow()
        break
      case 'resync':
        // 状态机检出 seq 缺口（链路丢帧、差分流已分叉）→ 重拉快照 rebase 抹平。
        requestResync()
        break
    }
  }
  // Flush old live bytes into the same queue before anchoring snapshot geometry.
  // Subsequent live frames enqueue behind the entire snapshot/replay transaction.
  for (const a of acts) {
    if (a.kind === 'flushLive' || a.kind === 'writeLive' || a.kind === 'resync') {
      run(a)
    } else {
      const target = term
      writeQueue.push((done) => {
        if (!target || term !== target) { done(); return }
        if (a.kind === 'write') target.write(a.data, done)
        else { run(a); done() }
      })
    }
  }
}

// scheduleReveal 揭开加载遮罩：快照写入后先 doFit 让 xterm 按容器尺寸重排，
// 再等一帧 requestAnimationFrame（让浏览器把重绘+fit 落定到屏）+ 短防抖 150ms 兜混乱过渡，最后置
// terminalReady=true 触发 CSS 淡出。幂等：已揭开 / 已排程则不重复（含空快照路与硬超时兜底可能并发触达）。
function scheduleReveal() {
  if (terminalReady.value || revealTimer || revealRaf) return
  doFit() // 快照写完先按容器尺寸 fit（重排集中在遮罩之下发生，揭开后即干净）
  const finish = () => {
    revealTimer = null
    terminalReady.value = true
    if (revealHardTimer) {
      clearTimeout(revealHardTimer)
      revealHardTimer = null
    }
  }
  // 遮罩延到「输出静默」才揭开，而非固定 150ms：激活一个正在灌的会话（Working
  // codex / 刷 token 的 claude）时，若 150ms 就揭开，遮罩盖不住随后的快照重放 + 首轮重绘（用户报「加载
  // 中掩盖渲染过程的机制没了」）。改为：输出仍活跃（距上次 flush < REPAINT_SETTLE_MS）则每 REPAINT_SETTLE_MS
  // 复检、等静默；静默后再走原 150ms 防抖揭开。持续输出永不静默的会话由 forceReveal（1.2s 硬超时，
  // initTerm 设）绕过本循环强制揭开——盖住激活初期的双刷即达目的，之后让用户看实时进度。
  const armReveal = () => {
    if (Date.now() - lastOutputAt < REPAINT_SETTLE_MS) {
      revealTimer = setTimeout(armReveal, REPAINT_SETTLE_MS) // 还在灌 → 继续等静默（硬超时 forceReveal 封顶）
    } else {
      revealTimer = setTimeout(finish, 150) // 已静默 → 原 150ms 防抖后揭开
    }
  }
  const tick = () => {
    revealRaf = null
    armReveal()
  }
  // happy-dom / 测试环境可能无 requestAnimationFrame → 回落直接走防抖 tick（不卡遮罩）。
  if (typeof requestAnimationFrame === 'function') revealRaf = requestAnimationFrame(tick)
  else tick()
}

// forceReveal 绕过「等静默」立即揭开——1.2s 硬超时的唯一出口。
//
// 为什么不能复用 scheduleReveal：它开头 `revealTimer 已排程则 return`，而 armReveal 在输出持续时
// 每 REPAINT_SETTLE_MS 自我续期——codex 内联渲染连 idle 都无静默（实测台真值：4.3fps、帧间隔
// p50=32ms/max=64ms，30s 内零次 ≥180ms 静默），于是「等静默」永远等不到、硬超时调 scheduleReveal
// 也只会被已排程的循环短路 → 遮罩永转（用户报「加载会话…很久都加载不上来」）。claude 不中招纯属
// 走运：alt-screen 屏未变不发（WS-C）给了它静默窗。硬超时必须无条件收口，不与静默判据商量。
function forceReveal() {
  if (terminalReady.value) return
  if (revealTimer) {
    clearTimeout(revealTimer)
    revealTimer = null
  }
  if (revealRaf != null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(revealRaf)
  revealRaf = null
  doFit() // 与 scheduleReveal 同款：揭开前按容器尺寸 fit，重排落在遮罩之下
  terminalReady.value = true
}

// xterm 主题：非默认纯黑、精调暗色 + 柔和前景与 ANSI 调色板。
const THEME = {
  background: '#1a1b26',
  foreground: '#c0caf5',
  cursor: '#c0caf5',
  cursorAccent: '#1a1b26',
  selectionBackground: '#33467c',
  black: '#15161e',
  red: '#f7768e',
  green: '#9ece6a',
  yellow: '#e0af68',
  blue: '#7aa2f7',
  magenta: '#bb9af7',
  cyan: '#7dcfff',
  white: '#a9b1d6',
  brightBlack: '#414868',
  brightRed: '#f7768e',
  brightGreen: '#9ece6a',
  brightYellow: '#e0af68',
  brightBlue: '#7aa2f7',
  brightMagenta: '#bb9af7',
  brightCyan: '#7dcfff',
  brightWhite: '#c0caf5',
}
// 浅色终端调色板（Tokyo Night Day 取向）：白底深字，ANSI 色压暗一档保证白底可读。
const LIGHT_THEME = {
  background: LIGHT_DEFAULT_BG,
  foreground: '#343b58',
  cursor: '#343b58',
  cursorAccent: LIGHT_DEFAULT_BG,
  selectionBackground: '#c4d3ef',
  black: '#0f0f14',
  red: '#c64343',
  green: '#3d7a2f',
  yellow: '#8f5e15',
  blue: '#2e5fb3',
  magenta: '#7847bd',
  cyan: '#166775',
  white: '#6a6f87',
  brightBlack: '#8990b3',
  brightRed: '#c64343',
  brightGreen: '#3d7a2f',
  brightYellow: '#8f5e15',
  brightBlue: '#2e5fb3',
  brightMagenta: '#7847bd',
  brightCyan: '#166775',
  brightWhite: '#343b58',
}
const themeStore = useThemeStore()
function termTheme(bgColor: string, transparent: boolean) {
  const bg = effectiveTermBg(bgColor, themeStore.isDark)
  const base = bg === LIGHT_DEFAULT_BG ? LIGHT_THEME : THEME
  return { ...base, background: transparent ? 'rgba(0,0,0,0)' : bg }
}

// 上报尺寸（去重，只在真变化时发）。调用契约：仅由 doFit 的**非 follower 分支**到达
//（follower 不上报的唯一守门在 doFit 入口，此处不重复判定，[评审修·S1]）。
function pushResize() {
  if (!term || !props.sessionId) return
  const { cols, rows } = term
  if (cols === lastCols && rows === lastRows) return
  lastCols = cols
  lastRows = rows
  kite.sendTermResize(props.sessionId, cols, rows)
  // 上报即控制（last-writer-wins 的本端镜像）：谁最后把尺寸打给 PTY 谁就是 controller——含兼容回落态
  // （PTY 行列未知时的首个 fit 上报），否则本端上报完 notePtySize 会把自己错降成 follower。
  session.claimTermSize(props.sessionId)
  // 上报的行列即本端已知的 PTY 权威行列：汇入 store（角标显示 + ptySize watch 触发 settle-resync 对账）。
  session.notePtySize(props.sessionId, cols, rows)
}

// ── follower 态的行列钉定与缩放──
// applyFollowSize：xterm 行列钉到 PTY 权威行列（不 fit 容器），网格像素盒经 CSS transform 缩放适配。
function applyFollowSize() {
  const sz = props.sessionId ? session.ptySizeOf(props.sessionId) : null
  if (!term || !sz) return
  try {
    if (term.cols !== sz.cols || term.rows !== sz.rows) term.resize(sz.cols, sz.rows)
  } catch {
    /* 渲染器内部异常 → 忽略，后续 fit/缩放收敛 */
  }
  syncFollowScale()
}
// syncFollowScale：量 .xterm-screen 真实网格像素盒，缩到容器内（只缩小不放大——放大糊字；小于容器时
// 原生尺寸靠左上，与 PiP 同族的诚实缩放）。字体热更/xterm 异步重排后尺寸才落定 → 立即量一次 + rAF 补量。
function syncFollowScale() {
  const measure = (): boolean => {
    const el = host.value
    const st = stage.value
    if (!el || !st) return true
    if (!isFollower.value) {
      clearFollowStyles()
      return true
    }
    const screen = st.querySelector<HTMLElement>('.xterm-screen')
    const w = screen?.offsetWidth ?? 0
    const h = screen?.offsetHeight ?? 0
    const cs = getComputedStyle(el)
    const availW = el.clientWidth - (parseFloat(cs.paddingLeft) || 0) - (parseFloat(cs.paddingRight) || 0)
    const availH = el.clientHeight - (parseFloat(cs.paddingTop) || 0) - (parseFloat(cs.paddingBottom) || 0)
    if (w <= 0 || h <= 0 || availW <= 0 || availH <= 0) return false
    const s = Math.min(1, availW / w, availH / h)
    st.style.width = `${w}px`
    st.style.height = `${h}px`
    st.style.transformOrigin = 'top left'
    st.style.transform = s < 1 ? `scale(${s})` : 'none'
    return true
  }
  // [评审修·E1] 立即量一次；只有量不到（xterm 异步重排未落定 / 字体热更瞬间）才排一帧 rAF 补量，
  // 不再无条件双跑（getComputedStyle+offset 读都是强制布局，高频 fit 下省一半回流）。
  if (!measure() && typeof requestAnimationFrame === 'function') requestAnimationFrame(measure)
}
// clearFollowStyles：回 controller / 组件复位时清缩放样式，stage 回归铺满 host（FitAddon 量它）。
function clearFollowStyles() {
  const st = stage.value
  if (!st) return
  st.style.width = ''
  st.style.height = ''
  st.style.transform = ''
  st.style.transformOrigin = ''
}

function doFit() {
  writeCoalescer?.flush()
  const target = term
  writeQueue.push((done) => {
    try { if (target && term === target) doFitNow() } finally { done() }
  })
}

function doFitNow() {
  // 被动镜像（[E1]）：不 fit、不上报 resize——行列在 initTerm 按出生尺寸钉死，缩放由父容器 CSS 负责。
  if (props.passive) return
  // 多端尺寸跟随：follower 不 fit 容器、不上报——钉 PTY 权威行列 + 缩放适配；
  // fitDone 照喂状态机（其内部幂等，旧 daemon 缓存补放语义不破）。
  if (isFollower.value) {
    applyFollowSize()
    // [评审修·B1] follower 不 fit，但「出生即对宽度」缓存必须继续跟踪**本容器**的真实可容行列
    //（proposeDimensions 只算不改）——否则本设备整个生命周期没认领过控制权（典型：手机跟随桌面）时
    // 缓存停更，之后新起会话回落 80×24 → 初始宽度跳变回归（正是该缓存要根治的产端残影源）。
    try {
      const d = fit?.proposeDimensions()
      if (d && d.cols > 0 && d.rows > 0) setLastTerminalSize(d.cols, d.rows)
    } catch {
      /* 容器未布局等异常 → 跳过，下次 fit 信号再算 */
    }
    if (reattach) execActions(reattach.fitDone())
    stickToBottom() // 钉行列后视口可能被 reflow 留在中段：贴底意向没关就拉回底部
    return
  }
  clearFollowStyles()
  if (!fit) return
  // 容器有效尺寸护卫：切 session/焦点格、切浏览器标签页回来的瞬间，
  // 容器可能短暂 display:none / 0×0（visibilitychange、栅格 single 模式格切换）。此时 FitAddon.fit()
  // 会按 0 尺寸算出 cols/rows≈0、上报错误列数 → daemon PTY 按错列重排 → live 字节流渲染时表格边框与
  // 文字串位错乱。0 尺寸直接跳过 fit（不算、不上报），等 ResizeObserver/重新可见后 scheduleFit 再 fit。
  // 这是正常防御（容器真没尺寸就不该 fit），非掩盖错误——真正的 fit 异常仍由下方 try/catch 诚实吞掉并 return。
  const el = host.value
  if (!el || el.clientWidth <= 0 || el.clientHeight <= 0) return
  try {
    fit.fit() // host 尺寸为 0（未布局）时可能抛，忽略 → ResizeObserver 布局后会再 fit
  } catch {
    return
  }
  if (term) setLastTerminalSize(term.cols, term.rows) // [残影修·出生即对宽度] 缓存真实尺寸供下次起会话 PTY 出生即对宽
  // 首快照应用前抑制 PTY resize 上报：mount 早期 doFit 可在首帧布局前算错行列，照报会
  // 打出「错误尺寸 → 纠正尺寸」双 SIGWINCH 抖动（reflow 分叉源）。应用后由状态机 syncResize 强制上报一次。
  if (reattach?.resizeReportAllowed) pushResize()
  // fit 落定回喂状态机（旧 daemon 无行列快照的缓存补放由其驱动）。
  if (reattach) execActions(reattach.fitDone())
  // fit 改行列 = xterm reflow，视口可能被留在缓冲区中段（栅格小窗切换时最明显）：贴底意向没关就拉回底部。
  stickToBottom()
}

// ── 视口贴底跟随（[真机反馈 2026-07-26]）────────────────────────────────────────
// 两个真机症状同一根因：① 栅格小窗里 codex「显示内容不全、停在半截又不自动滚」；
// ② 点重绘后先正常、随即被上一屏内容盖住且拖不到底。
// 根因：xterm 只在「视口已经贴着底」时才随新输出滚下去；而 reflow（fit / 快照锚定 resize / 远端
// SIGWINCH 重排）会把视口留在缓冲区中段——此后新输出全落在视口下方，屏幕就此定格在旧内容上。
// 修法：记一个**贴底意向**位。只有用户自己的滚动手势能关掉它（滚回底部即重新打开）；程序性滚动 /
// reflow 造成的位移一律不改意向，随后把视口拉回底部。用户主动上滚看历史的场景零影响（意向已关）。
const USER_SCROLL_WINDOW_MS = 400
let stickBottom = true
let lastUserScrollAt = 0
// 用户滚动手势（滚轮 / 触摸 / 拖滚动条 / Shift+PageUp）落点：仅此窗口内的滚动事件才被视作用户意图。
function noteUserScroll() {
  lastUserScrollAt = Date.now()
}
// 滚动 / 触摸 / 按下 = 操作意图，与打字同一语义：follower 态下**直接认领尺寸控制权**
// （用户反馈根因）。
//
// 在此之前只有 keydown 会认领，滚轮只记贴底意向——于是 follower 态里终端被钉成 PTY 网格再整体缩放，
// 滚轮落在缩放层上滚不动历史，用户得先在角落找到「接管」按钮才能滚。上一轮为此把那枚按钮不断加重
// （描边 + 双层阴影 + 饱和实心块），那是在给一个不该存在的问题打补丁：**让滚动直接生效**才是解法，
// 入口醒目与否就此退回次要位置。
//
// claimSizeControl 自带 passive（PiP 只读镜像）/ inputLocked / 已持有 三重短路，故非 follower 态与
// 只读镜像下这里都是 no-op。
//
// 🔴 两条规则在这里合流（改任一条前先读完）：
//   · 观察态不上行——xterm 在缩放后的网格上算坐标，必错位（见 onData 里的 isFollower 门）；
//   · 按下 / 滚轮即认领——认领发生在 capture 阶段，早于 xterm 产出这一下的上报。
// onData 收到触发接管的输入时，isFollower 可能已变为 false，随后便会发送
// 一条坐标错的上报（缩放时被乘了 s，实测瞄 10;5 报 4;2）送进 PTY；不缩放时「按下」落在旧版面、
// 随后本端尺寸上报让 TUI 换版面，「松开」落在新版面。故认领之前先记下「接管手势」，onData 对这个手势里
// 的鼠标上报一律不送达：整个手势（按下 → 拖动 → 松开，或那一格滚轮）只接管、不送达，接管后新开始的手势照常。
type TakeoverGesture = 'mouse' | 'wheel'
let takeoverGesture: TakeoverGesture | null = null
let takeoverClearTimer: ReturnType<typeof setTimeout> | null = null
function clearTakeoverGesture() {
  takeoverGesture = null
  if (takeoverClearTimer) {
    clearTimeout(takeoverClearTimer)
    takeoverClearTimer = null
  }
}
// 等本次事件派发完再清：xterm 的上报（wheel 的滚轮、mouseup 的松开）在同一次派发里同步产出。
function clearTakeoverGestureAfterDispatch() {
  if (takeoverClearTimer) clearTimeout(takeoverClearTimer)
  takeoverClearTimer = setTimeout(clearTakeoverGesture, 0)
}
function onUserScrollGesture(e: Event) {
  if (e.type === 'mousedown') {
    // 只有观察态下的按下才开启「接管手势」；已持有尺寸时的按下是接管后的新手势，照常上行。
    if (isFollower.value) takeoverGesture = 'mouse'
  } else if (e.type === 'wheel' && isFollower.value && takeoverGesture !== 'mouse') {
    takeoverGesture = 'wheel'
    clearTakeoverGestureAfterDispatch()
  }
  noteUserScroll()
  claimSizeControl()
}
// 按下开启的手势到松开才结束（xterm 的松开上报由 document 上的 mouseup 产出，故在 capture 阶段先于它挂上清除）。
function onTakeoverMouseUp() {
  if (takeoverGesture === 'mouse') clearTakeoverGestureAfterDispatch()
}
function viewportAtBottom(): boolean {
  const b = term?.buffer?.active
  if (!b) return true
  return b.viewportY >= b.baseY
}
function onTermScroll() {
  if (Date.now() - lastUserScrollAt > USER_SCROLL_WINDOW_MS) return // reflow / 程序滚动：不动意向
  stickBottom = viewportAtBottom()
}
// 贴底（意向开着才动）。follow（PiP 只读镜像）恒贴底，语义不变。
//
// 「已在底部就直接返回」不是可有可无的优化，是**必须**：xterm 的 Terminal.scrollLines 无条件跟一发
// `refresh(0, rows-1)`（见 lib/xterm.js），滚 0 行也照刷——本函数挂在每帧 flush 上，不挡住就等于把
// 「全屏标脏」按输出帧率常态化（200×50 = 每帧 1 万格重新过 diff）。而本修复只在「视口落在中段」时
// 才需要动手，正好与该短路重合：常态零成本，出问题时才滚。
function stickToBottom() {
  if (!props.follow && !stickBottom) return
  if (viewportAtBottom()) return
  try {
    term?.scrollToBottom?.()
  } catch {
    /* term 半拆 / 渲染器异常 → 忽略，下一次输出或 fit 再拉 */
  }
}

// 防抖 fit：ResizeObserver 高频触发，只发最后一次「最新覆盖」。
// 遮罩那行字。放 computed 而不是模板里直接 t：模板里那一句会在
// 每次渲染时进 t()，把 locale 的依赖挂到这个渲染 effect 上，而这个组件的渲染 effect
// 与 fit 的时序是纠缠的（TerminalView.test 的 6 条 fit 用例会因此在整文件跑时翻车）。
const loadingText = computed(() => t('term.loadingSession'))

function scheduleFit() {
  if (resizeTimer) clearTimeout(resizeTimer)
  resizeTimer = setTimeout(doFit, 100)
}

// 整屏强制重绘。
// 关键（根因反转）：WebGL 渲染器画面真相源是 CPU 侧顶点数组（GlyphRenderer.render 每帧全量上传），
// 而顶点只在 model diff 判定「有变化」时重写（WebglRenderer._updateModel 对同值 cell 直接 skip）——一旦
// model 与顶点脱同步（GPU 丢命令/atlas 合并竞态等渐进漏绘），**纯 term.refresh 全部被 diff 短路成空操作**，
// 残影每帧照画、永不收敛（settle 重绘没修住的根因；拖选即消 = 选区改写那格 fg/bg 才逼出重建）。
// 故先调 WebglRenderer.clear()（经 addon 私有 _renderer，清 model 缓存 + 顶点数组），再 refresh 触发同帧
// 全量重建（model 清零后全屏必 diff 不中 → 逐格 updateCell + updateBackgrounds 从行缓冲重建，收敛一切脱同步；
// clear 与 refresh 同步执行、重建发生在下一 rAF 的 draw 之前，无「已清未建」中间帧）。不清 textureAtlas
// （零字形重栅格化成本）。_renderer 是上游私有字段（锁 ^0.19），?. + try 守护：结构变更/addon 不在（背景图
// 模式、context-loss 已回落 DOM 渲染器）时退化为纯 refresh——DOM 渲染器无 model diff 短路，refresh 本就有效。
// lastForcedRepaintAt —— 上次 forceFullRepaint 的时刻（持续输出周期兜底的节流基准）。
let lastForcedRepaintAt = 0
// lastOutputAt —— 上次下行输出 flush 的时刻（遮罩判「还在灌 vs 已静默」的基准）。
let lastOutputAt = 0
function forceFullRepaint() {
  lastForcedRepaintAt = Date.now()
  // clear 独立 try（评审修）：万一上游 clear() 半途抛错（model 已清、顶点未建），绝不能连累下面的
  // refresh——refresh 是清空后重建的唯一触发者，跳过它会让渲染器持续画空白直到下一轮输出。
  try {
    ;(webglAddon as unknown as { _renderer?: { clear?: () => void } } | null)?._renderer?.clear?.()
  } catch {
    /* 渲染器半拆/内部异常 → 忽略，仍走下方 refresh */
  }
  try {
    term?.refresh(0, Math.max(0, (term?.rows ?? 1) - 1))
  } catch {
    /* refresh 不可用 / term 已 dispose → 忽略（回落渲染器下一帧自会重画） */
  }
}

// 输出 settle 兜底重绘：#461 的 forceFullRepaint 只挂在离散事件
// （WebGL 上下文丢失 / 切回 tab / 重新成焦点格），但 WebGL 渲染器有**脏区渐进性漏绘**——某些 cell 内容已在
// 行缓冲更新、渲染器没重画对应像素，**不触发任何 webglcontextlost 事件**，那三个补重绘时机全没命中，长会话里
// 越积越多（真机「拖选即消失」坐实是渲染层残影、非真 cell）。修法：下行输出停 ~180ms 后补一发 forceFullRepaint，
// 把这一轮写入漏绘的 cell 从行缓冲刷回。流式期间帧间 gap<180ms→计时器一直被重置、不触发（不干扰、无闪烁）；
// 输出停下才刷一次（正是残影最碍眼的时机）。refresh 重画同内容、幂等、不上行，与 #461 同样安全。
const REPAINT_SETTLE_MS = 180
let repaintSettleTimer: ReturnType<typeof setTimeout> | null = null
// CONTINUOUS_REPAINT_MS —— 持续输出时最长每这么久强制清一次残影。
//
// settle 兜底只在输出静默后触发；但**持续输出的会话永不静默**（claude 一直刷 token 计数 / codex 一直
// Working 转圈）→ 每帧 flush 都把 settle 计时器重置、forceFullRepaint 永不触发 → 漏绘残影（claude 输入行
// 旧字符）越积越多，只能等 claude 下一次重绘「带出来」才被用户看到（现网实测：claude 特有、停留会话内、
// 被输出带出）。补一条**不被静默重置**的节流强制重绘：距上次强制重绘超过本间隔就立即清一次、不等静默。
// forceFullRepaint 是本地 clear+refresh（不上行、亚毫秒~低毫秒），1s 一次对性能无感。
const CONTINUOUS_REPAINT_MS = 1000
function scheduleSettleRepaint() {
  if (repaintSettleTimer) clearTimeout(repaintSettleTimer)
  repaintSettleTimer = setTimeout(() => {
    repaintSettleTimer = null
    forceFullRepaint()
  }, REPAINT_SETTLE_MS)
  // 持续输出兜底：不等静默，距上次强制重绘超 CONTINUOUS_REPAINT_MS 就立即清一次。
  // 首帧（基准未初始化）只记基准、**不重绘**——避免流式一开始就多刷一发（既有 settle 语义零回归）；
  // 之后 forceFullRepaint 内部更新 lastForcedRepaintAt，静默触发那次也刷新节流基准、不重复清。
  if (lastForcedRepaintAt === 0) {
    lastForcedRepaintAt = Date.now()
  } else if (Date.now() - lastForcedRepaintAt >= CONTINUOUS_REPAINT_MS) {
    forceFullRepaint()
  }
}

// 空闲期低频兜底重绘：settle 兜底只随下行输出触发，覆盖不了「输出停止
// 之后」空闲期渲染帧（cursor-blink/选区等）才发生的脱同步——上游漏绘成因无法本机锚定，防御性收敛。
// tab 可见时每 45s 补一发 forceFullRepaint（clear+refresh 全量重建，亚毫秒~低毫秒、重画同内容无闪烁），
// 把任何来源残影的存活窗压到 ≤45s。hidden 不跑（省电；切回 tab 由 visibilitychange 路即刻补）。
// 注： 曾拒绝常驻 interval——当时 refresh 是被 diff 短路的空操作、加了也无用；现 clear+refresh
// 真有效，收益成立，频度与 hidden 守门把成本压到可忽略。
const IDLE_REPAINT_MS = 45_000
let idleRepaintTimer: ReturnType<typeof setInterval> | null = null
function startIdleRepaint() {
  if (idleRepaintTimer) clearInterval(idleRepaintTimer)
  idleRepaintTimer = setInterval(() => {
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
    forceFullRepaint()
  }, IDLE_REPAINT_MS)
}

// 强制重发尺寸（[修桌面 CJK 输入行重复·根因=PTY cols 与 xterm 渲染列宽持续背离]）：pushResize 只在相对
// lastCols/lastRows 变化时上报，且 lastCols 一经设定即认「已同步」——但 kite.sendTermResize 在 socket 非
// OPEN 时静默丢帧（断连期用户改窗），dedup 又保证同尺寸不再重发。清 dedup 基线后重新 fit + 上报，触发
// daemon SIGWINCH 全屏干净重绘、把 xterm 真实 cols 重新钉给 PTY。doFit 自带 0 尺寸护卫，无尺寸则跳过。
function forceResize() {
  lastCols = 0
  lastRows = 0
  scheduleFit()
}

// seq 缺口自愈的组件侧执行：状态机发 resync 动作 → 这里重拉快照。单飞（在途不重发）
// + 最小间隔节流（持续过载防快照风暴）+ 在途过期（回包丢失不卡死后续轮次——过期同时解除状态机在途态，
// 让下一个缺口能重新触发）。

// clearResyncTimers 收拢两只计时器的清理（评审修②：凡复位 resyncInFlight 的路径必须连带清节流计时器，
// 否则句柄被后续 requestResync 覆盖后孤儿 fire 可跨 teardown/重建误触新实例的状态机）。
function clearResyncTimers() {
  if (resyncTimer) {
    clearTimeout(resyncTimer)
    resyncTimer = null
  }
  if (resyncExpireTimer) {
    clearTimeout(resyncExpireTimer)
    resyncExpireTimer = null
  }
}
function requestResync() {
  const sid = props.sessionId
  if (!sid || resyncInFlight) return
  resyncInFlight = true
  if (resyncTimer) {
    clearTimeout(resyncTimer) // 防御：不覆盖未清句柄（评审修②）
    resyncTimer = null
  }
  const fire = () => {
    resyncTimer = null
    lastResyncAt = Date.now()
    kite.requestTermSnapshot(sid)
    if (resyncExpireTimer) clearTimeout(resyncExpireTimer)
    resyncExpireTimer = setTimeout(() => {
      resyncExpireTimer = null
      resyncInFlight = false
      reattach?.cancelResync()
    }, RESYNC_INFLIGHT_TIMEOUT_MS)
  }
  const wait = Math.max(0, lastResyncAt + RESYNC_MIN_INTERVAL_MS - Date.now())
  if (wait === 0) fire()
  else resyncTimer = setTimeout(fire, wait)
}

// ── PTY 尺寸变化 → settle 后 resync 对账──
// 把「尺寸真实变化」视同 seq 缺口：charmbracelet/x/vt 的 Resize 不做软换行 reflow 而 xterm.js 会——
// 有软换行时，宽度变化可能造成两个网格分叉，却不会留下 seq 缺口。
// 等 SIGWINCH 引发的重绘稳定后重新拉取快照。复用 requestResync 的单飞与至少 2 秒的
// 节流 + 在途过期；trailing 防抖——连续变化（拖拽调窗/控制权交接抖动）只对账最后一次。
const SIZE_RESYNC_SETTLE_MS = 1000
let sizeResyncTimer: ReturnType<typeof setTimeout> | null = null
function scheduleSizeResync() {
  if (sizeResyncTimer) clearTimeout(sizeResyncTimer)
  sizeResyncTimer = setTimeout(() => {
    sizeResyncTimer = null
    if (!reattach?.applied) return // 首快照未落地：attach 流程自会装权威屏，无需对账
    execActions(reattach.forceResync()) // 在途/未应用时状态机自回 []（单飞语义在状态机 + 组件双层）
  }, SIZE_RESYNC_SETTLE_MS)
}

// ── 手动「重绘」──
// rows−1→rows 的 resize jiggle 强制远端 TUI 全量重绘，当场擦掉已画进权威字节流的产端残影（把用户实测
// 有效的「切栅格模式残影消失」通路产品化：claude 上游 resize 重绘漏擦是残影产端，唯一擦除通路就是它自己
// 的全量重绘）。选 **rows** 抖动不触碰软换行——cols 变化会引发 vt(不 reflow)/xterm(reflow) 语义分叉 +
// 行尾截断。settle-resync 由 ptySize watch 自动跟上对账。
//
// 原为「只手动 + 节流，不自动 jiggle（SIGWINCH 本身就是有 bug 版本的残影触发器，
// 自动化=左手治右手）」。
// **该否决维持，但触发面新增「切会话挂载后一次」**——两者不矛盾，理由三条：
//   ① 频率量级不同：原否决防的是「容器/尺寸一变就抖」的**高频**自动化（resize 乒乓期每秒可达数次）；
//      切会话是**用户显式发起的低频动作**，量级与用户手点「重绘」按钮完全一致。若切会话 jiggle 会致残影，
//      则现有「重绘」按钮同样会致残影——而它已是本产品对残影的正式答案。
//   ② 自愈净收益为正：即便 jiggle 在个别 claude 版本上偶发触发新残影，它**必定擦除既有残影**；不 jiggle
//      则残影 100% 经权威快照带入（快照忠实携带，见本文件 :77）。最坏情况等价于现状。
//   ③ 复用既有节流：REPAINT_MIN_INTERVAL_MS + inputLocked 原样生效，快速连切不会连抖。
// 若真机反馈证明自动 jiggle 确会诱发新残影，按原结论回退——由用户真机反馈裁定。
const REPAINT_MIN_INTERVAL_MS = 3000
let lastRepaintAt = 0
let repaintTimer: ReturnType<typeof setTimeout> | null = null
// didMountRepaint —— 本次挂载是否已做过自动重绘。teardownTerm 复位，
// 故「切走再切回」= 新一轮挂载 = 会再抖一次；而同一挂载内的多次 resync 快照不会重复抖。
let didMountRepaint = false
// didMountClaim —— 本次挂载是否已做过「到场认领」：只认领挂载后第一份快照，后续 resync 快照
// 是机器触发的，不是人到场。teardownTerm 复位，切走再切回 = 新一轮到场。
let didMountClaim = false

// 激活重绘改「洪流平息后触发」。
//
// 首帧快照后等连续输出平息再重绘，避免重绘刚完成就被后续字节覆盖。
// 激活时启动计时器。每次下行输出都会重置计时器，
// 直到输出连续静默，
// 达到 REPAINT_SETTLE_MS 后再触发重绘。
let activationRepaintTimer: ReturnType<typeof setTimeout> | null = null
let activationRepaintArmed = false

// armActivationRepaint 激活（首帧快照落地）后武装一次「静默后重绘」；随后下行输出会不断重置计时器。
function armActivationRepaint() {
  activationRepaintArmed = true
  scheduleActivationRepaint()
}

// scheduleActivationRepaint 起/重置激活重绘 settle 计时器（仅在已 arm 时有效）：静默满窗即 jiggle 一次。
// 输出洪流中帧间 gap<REPAINT_SETTLE_MS→计时器一直被重置、不触发；洪流停下才抖一次（正是残影最碍眼时机）。
function scheduleActivationRepaint() {
  if (!activationRepaintArmed) return
  if (activationRepaintTimer) clearTimeout(activationRepaintTimer)
  activationRepaintTimer = setTimeout(() => {
    activationRepaintTimer = null
    activationRepaintArmed = false
    maybeAutoRepaintOnMount()
  }, REPAINT_SETTLE_MS)
}

// maybeAutoRepaintOnMount 在切会话挂载的首帧快照后自动重绘一次。
//
// 守门（除 repaintRemote 自带的 inputLocked / 行列兜底外，额外三道）：
//   - passive：被动镜像格（PiP 缩略直播）**绝不驱动远端 PTY**——它连 resize 都不上报（见 props 注释）；
//   - !sessionAlive：ended / 挂起会话没有活 PTY 可重绘；
//   - **跨实例节流**（autoRepaintGate，模块级）：见下方。
//
// 刻意**不**顺带 claimSizeControl()：claimSizeControl → forceResize 会真实上报尺寸、夺取 controller 身份，
// 而评审④ 记载自动认领曾因「attach briefing 自动注入 + 快照前 xterm 自动应答两条路
// **误认领被动端**」而被拆除。本 plan 只借 transient jiggle 擦残影——relay 对 transient 帧不抄送 term.size
// （app.go:1829 + TestTermResizeTransientNotBroadcast），故不夺身份、不误降级其他 follower。
// 「自动接管」是否另做，留待真机反馈裁定，不在本 plan 默认打开。
function maybeAutoRepaintOnMount() {
  if (props.passive || !sessionAlive.value) return
  const sid = props.sessionId
  if (!sid || !term || repaintTimer) return
  if (inputLocked.value) return
  // 内联渲染 vendor（codex ≥0.14x 非 alt-screen）**不发 rows∓1 SIGWINCH jiggle**：
  // 对内联内容 SIGWINCH 是把 scrollback 重新折行（打乱长会话），且擦不掉已落 scrollback 的残影
  // （checklist #7 坐实）。这类会话的激活残影靠 WS-A 遮罩 + WS-B 周期 forceFullRepaint（本地
  // clear+refresh，不折 scrollback）清；jiggle 只对 alt-screen（claude）安全（整屏干净重画）。
  if (isInlineRenderNow()) return
  if (!autoRepaintGate.allow(sid)) return
  const { cols, rows } = term
  if (rows < 2 || cols < 1) return
  emitRepaintJiggle(sid, cols, rows)
}

// isInlineRenderNow 判**此刻**这个会话是不是内联渲染（内容落在普通缓冲区 / scrollback，而非 alt-screen）。
//
// 为什么改成运行时判据（[真机反馈 2026-07-26：copilot 很容易出现渲染残影]）：原先只按 vendor 名单认
// codex 一家，于是 copilot 每次激活都照吃 rows∓1 的 SIGWINCH——它同样内联渲染，两发 SIGWINCH 让它把整段
// 转录重新折行 + 重画一遍输入框，旧帧就这样被夹进 scrollback 中段（用户截图里「输入框那行插在正文里」
// 正是此形）。而 xterm 自己就知道答案：`buffer.active.type` 是 'alternate' 还是 'normal'——这是终端协议
// 层的事实，比维护一张 vendor 名单准确，且 copilot / opencode / 以后新接的 CLI 全都自动吃到，不必逐个补名单。
// 拿不到 buffer（term 半拆 / 测试桩）时回落到 vendor 名单，保守不误伤。
function isInlineRenderNow(): boolean {
  const kind = term?.buffer?.active?.type
  if (kind === 'alternate') return false // alt-screen（claude 主界面）：jiggle 是它的正解，整屏干净重画
  if (kind === 'normal') return true // 内联：抖行数只会折坏 scrollback，绝不发
  return isInlineRenderVendor(sessionVendor.value)
}

// isInlineRenderVendor —— 上面运行时判据取不到 buffer 时的回落名单。
// codex ≥0.14x 内联渲染；copilot CLI 同样内联（[真机反馈 2026-07-26]）；
// claude 主界面 alt-screen（jiggle 安全）；其余保守当非内联（沿旧行为）。
function isInlineRenderVendor(vendor: string): boolean {
  return vendor === 'codex' || vendor === 'copilot'
}

// emitRepaintJiggle 发一对 rows−1 → rows 的 transient 抖动帧（手动 / 自动两路共用）。
// transient=瞬态抖动帧（[评审修]）：relay 不抄送 term.size——否则一端点重绘，其他 follower 全跟着
// 钉到 rows−1 抖一轮、controller 被误降级；若复原帧丢失更会把全体钉死在错行数。
function emitRepaintJiggle(sid: string, cols: number, rows: number) {
  kite.sendTermResize(sid, cols, rows - 1, true)
  repaintTimer = setTimeout(() => {
    repaintTimer = null
    kite.sendTermResize(sid, cols, rows, true)
  }, 150)
}

function repaintRemote() {
  const sid = props.sessionId
  if (!sid || !term || repaintTimer) return
  // 到期只读锁下不许打 SIGWINCH（[评审修·A4]：与按键路同门——只读用户不该有任何驱动远端 PTY 的通路）。
  if (inputLocked.value) return
  const now = Date.now()
  if (now - lastRepaintAt < REPAINT_MIN_INTERVAL_MS) return
  lastRepaintAt = now
  // 内联渲染会话（codex / copilot 等非 alt-screen）走**本地重绘 + 重拉权威屏**，不发 rows∓1 的 SIGWINCH：
  // 对内联内容抖行数 = 让 TUI 把整段 scrollback 重新折行，真机实测「点重绘先正常、随即被上一屏内容盖住
  // 且拖不回底部」（[真机反馈 2026-07-26]）。自动激活重绘早已按同一理由绕开 jiggle
  //（见 maybeAutoRepaintOnMount 的 isInlineRenderNow 守门），手动按钮此前漏了这道门——补齐口径。
  // 用户视角不变：画面重绘一次、残影清掉、回到最新一屏。
  if (isInlineRenderNow()) {
    forceFullRepaint() // 本地 clear+refresh：清渲染层漏绘，不折 scrollback
    stickBottom = true
    stickToBottom() // 点重绘就是想看当下这屏 → 回到 live
    // 再向 daemon 拉一次权威屏 rebase：渲染层刷新救不了「已写进缓冲区的真 cell 分叉」，只有权威快照能。
    if (reattach?.applied) execActions(reattach.forceResync())
    return
  }
  // jiggle 路才需要行列（rows−1 必须 ≥1）；内联路上面已返回，不受此守门牵连。
  const { cols, rows } = term
  if (rows < 2 || cols < 1) return
  emitRepaintJiggle(sid, cols, rows)
}

// PTY 权威行列变化（他端 term.size / 快照锚定 / 本端上报汇入）→ follower 即时跟随；真实变化（非首次
// 得知）settle 后 resync 对账（controller 自己的 resize 同样经 notePtySize 汇入走到这里，两路同门）。
watch(
  () => (props.sessionId ? session.ptySizeOf(props.sessionId) : null),
  (sz, was) => {
    if (!sz || props.passive) return
    if (isFollower.value) applyFollowSize()
    if (was && (was.cols !== sz.cols || was.rows !== sz.rows)) scheduleSizeResync()
  },
)
// 尺寸控制权变化：认领（本端交互）→ 清缩放样式 + fit 容器并强制上报；被夺（他端 term.size 到达，
// store 置 owned=false）→ 转跟随（scheduleFit 入口分支走 follower 路钉行列+缩放）。
watch(
  () => (props.sessionId ? session.ownsTermSize(props.sessionId) : false),
  (owned) => {
    if (props.passive) return
    if (owned) {
      clearFollowStyles()
      forceResize()
    } else {
      scheduleFit()
    }
  },
)

// 重连即强制重发尺寸（[修桌面 CJK 输入行重复]）：TerminalView 以 :key=sid 渲染、**不随 ws 重连重建**
// （sid 未变 → 不重跑 initTerm / 不重请求快照 / 不重 pushResize），故断连期丢掉的 resize 不会自动纠回。
// 监听连接面 false→true，重连落定即 forceResize，把 xterm 真实 cols 重新同步给 daemon PTY。
// （daemon 自更新那条轴——relay 不断、socket 不翻——由 daemon 侧 ResizeTerm 回写持久尺寸兜住，见 proc_term.go。）
watch(
  () => conn.connected,
  (now, was) => {
    if (now && !was) {
      // follower 不重发尺寸（重发=以本容器打 PTY，正是要根治的乒乓）；
      // 断连期的权威行列漂移由下方重连 resync 的快照锚定行列纠回；断连期本容器若变了（旋转/改窗），
      // 补一次本地重钉+重量缩放（[评审修·B5]，不上行）。
      if (!isFollower.value) forceResize()
      else scheduleFit()
      // 重连主动 resync：闪断期被丢的帧不会「补发」，若 TUI 此后静默，没有新帧来暴露
      // seq 缺口，屏会无限期陈旧（如 agent 恰在闪断中收尾）。重连落定即重拉一次快照刷新到权威态。
      // 在途单飞 + 两只计时器一并解除（断连期的回包已注定丢失；评审修②防孤儿句柄）。
      resyncInFlight = false
      clearResyncTimers()
      if (reattach?.applied) {
        reattach.cancelResync()
        execActions(reattach.forceResync())
      } else if (props.sessionId) {
        // 评审修③：断连期挂载的组件，其首拉快照请求已被 send() 静默丢弃（socket 非 OPEN）——若重连
        // 早于 800ms 空兜底，applied=false 走不到 forceResync，此后 TUI 静默即长期空屏。补发首拉。
        kite.requestTermSnapshot(props.sessionId)
      }
    }
  },
)

// 切回只读观察（交还 / 断开接手）那一刻立即贴底（[E2]）：用户接手期可能滚上去看历史，交还后视口
// 必须回到 live 输入行（此后每次写入由 follow 分支持续贴底）。
watch(
  () => props.follow,
  (now, was) => {
    if (now && !was) {
      stickBottom = true // 交还观察态 = 回到 live：贴底意向一并重开
      term?.scrollToBottom?.()
    }
  },
)

// initTerm 建 + 接终端（[#11b]：抽成函数，背景图开关时可 teardown 后重建——allowTransparency 只能构造时设）。
function initTerm() {
  const sid = props.sessionId
  if (!sid || !host.value || !stage.value) return
  termPrefs.ensureMobileDefaults(isNarrow.value) // 竖屏首次播种窄屏默认（仅无持久键时；不覆盖用户）
  const tp = termPrefs.prefs // 个性化外观（[#11]）：默认值与原硬编码一致
  const hasBg = !!tp.bgImage // 背景图启用 → 透明让图透出 + 禁 WebGL（WebGL 透明致细字/背景透不出，xtermjs #4212）
  // 被动镜像（[E1]）：行列钉死为镜像会话 PTY 的出生尺寸（getLastTerminalSize，openShell/startSession 起会话
  // 就带的同一缓存值）——与远端网格一致，快照/live 字节的绝对定位序列落进正确行列，不折行不错乱。
  // 从未 fit 过（缓存空）回落 80×24（与 daemon 侧回落一致）。
  const passiveSize = props.passive ? (getLastTerminalSize() ?? { cols: 80, rows: 24 }) : null
  writeQueue = new TermWriteQueue()
  term = new Terminal({
    allowProposedApi: true, // unicode11 addon 需要
    cursorBlink: true,
    fontFamily: tp.fontFamily,
    fontSize: tp.fontSize,
    lineHeight: tp.lineHeight,
    scrollback: 5000,
    allowTransparency: hasBg, // 仅背景图时透明；否则 false 保 WebGL 不细字
    theme: termTheme(tp.bgColor, hasBg),
    ...(passiveSize ? { cols: passiveSize.cols, rows: passiveSize.rows } : {}),
    // 终端里的超链接（智能体用 OSC 8 写出的那种）：xterm 默认点了弹浏览器原生 confirm，
    // 这里交给云鸢自己的确认框；只认 http / https，别的协议不开。
    linkHandler: { activate: (e, uri) => linkGate.open(uri, e), allowNonHttpProtocols: false },
  })
  fit = new FitAddon()
  term.loadAddon(fit)
  term.loadAddon(new Unicode11Addon())
  term.unicode.activeVersion = '11' // CJK 全角占 2 列，防中文错位
  // OSC 52 剪贴板写入（真机复修：claude/codex TUI 鼠标模式下选中文本→发 OSC 52 写系统剪贴板，
  // 但 xterm 默认不处理 → 网页里「选中复制」哑了。这里 honor 写入：解 base64 → navigator.clipboard。
  // 这是 TUI 的**原生复制路**（普通拖拽即可，agent 自管选区），比靠 xterm 自身选区 + Ctrl+C 更贴合用户操作。
  // 安全：只处理写入；读取查询（payload='?'）一律不响应，绝不把系统剪贴板回传给远端 agent（防外泄）。
  term.parser.registerOscHandler(52, (data) => {
    const semi = data.indexOf(';')
    const payload = semi >= 0 ? data.slice(semi + 1) : data
    if (!payload || payload === '?') return true // 查询不响应（防读剪贴板外泄）
    try {
      const bin = atob(payload)
      const text = new TextDecoder().decode(Uint8Array.from(bin, (c) => c.charCodeAt(0)))
      if (text && navigator.clipboard?.writeText) void navigator.clipboard.writeText(text).catch(() => {})
    } catch {
      return false // base64 坏 → 不吞，留给后续处理
    }
    return true
  })
  // 挂到 stage：controller 态 stage 铺满 host；follower 态 stage 钉 PTY 网格像素盒 +
  // CSS 缩放（syncFollowScale）。overlay（遮罩/状态条/角标）仍挂 host、不随缩放。
  term.open(stage.value)
  terminalObserver().ready(props.sessionId)
  // WebGL 渲染：失败 / context lost 自动回落 canvas，不阻断（红线 G1：降级诚实可用）。
  // 背景图（透明）下不加载——WebGL 透明会细字且背景透不出（xtermjs #4212），回落 canvas/DOM 渲染。
  if (!hasBg) {
    try {
      const webgl = new WebglAddon()
      // WebGL 上下文丢失：浏览器对每页 WebGL 上下文有上限（~16），
      // 终端开得多会驱逐较旧的上下文触发 context loss，挂得久也更易撞（正是真机「开多/挂久概率更高」）。
      // dispose 让 xterm 回落 canvas/DOM 渲染，但被驱逐那一刻 WebGL 画布残留**最后一帧像素**、回落渲染器
      // 未必立即整屏重绘 → 旧输入行「幽灵文本」冻结残留，直到用户选中/滚动强制重绘才被擦（即真机「选中变黑」
      // 表象：selection 层重画那几格才露出残影本不存在）。故 dispose 后主动整屏 refresh，从行缓冲（真相源）
      // 重画所有行，清掉冻结旧帧。term 可能已在 teardown 置空 → ?. + try 守。
      webgl.onContextLoss(() => {
        webgl.dispose()
        if (webglAddon === webgl) webglAddon = null // 锚定本实例再置空：防迟到回调误清重建后的新引用
        forceFullRepaint()
      })
      term.loadAddon(webgl)
      webglAddon = webgl // 持引用供 forceFullRepaint 清渲染器 model 缓存
    } catch {
      // 无 GPU / WebGL 不可用 → 用 xterm 默认 canvas 渲染
    }
  }
  // 重挂拼接状态机：每次 term 重建配一个全新实例（被动镜像行列出生钉死、不 fit
  // 不上报，由 passive 旗标内化——原 realFitDone 语义并入状态机）。须先于下方 doFit（其内回喂 fitDone）。
  reattach = new TermReattach({ passive: props.passive })
  // E2E 取证口（仅 mock 模式）：暴露活 xterm 实例，Chrome E2E 断言 buffer 真实 cell
  // 终态（重挂拼接无残影）。prod 死常量 config.mock=false → 分支被摇树，零运行时面。
  if (config.mock && props.sessionId) {
    const w = window as unknown as { __KITE_MOCK_TERMS__?: Record<string, unknown> }
    ;(w.__KITE_MOCK_TERMS__ ??= {})[props.sessionId] = term
  }
  // 视口滚动 → 更新贴底意向（仅用户滚动手势窗口内生效，见 onTermScroll）。
  term.onScroll?.(onTermScroll)
  startIdleRepaint() // 空闲期低频兜底重绘（teardownTerm 清）
  doFit()
  // web 字体就绪后补一次 fit（真机修：切会话/切焦点格丢输入条）：终端字体（JetBrains Mono 等）若以 web font
  // 异步加载、open() 时尚未就绪，xterm 会按回退字体的字宽字高量 cell 尺寸 → 行列算错。字体 ready 后补 scheduleFit
  // 重算（dedup 守门：行数没变则不重复上报 daemon）。当前默认字体走系统安装/回退、ready 近乎立即 resolve，
  // 此处为防御（含日后引入真 web font），happy-dom 无 document.fonts 时 ?. 短路、不报错。
  if (typeof document !== 'undefined' && document.fonts && document.fonts.ready) {
    void document.fonts.ready.then(() => scheduleFit()).catch(() => {})
  }
  // 只有焦点格（active）挂载即抢键盘焦点；非焦点格不抢（否则栅格里后挂载的格会夺走焦点、乱串）。
  // 移动端不抢（[真机反馈⑩]）：焦点该留在草稿层/键条，xterm textarea 拿焦点只会招来系统键盘与 reveal 滚动。
  if (props.active && !isNarrow.value) term.focus()
  // 软换行（修 #2 / 真机复修）：xterm 默认对 Enter 与 Shift+Enter 都产出 \r(0x0d)，裸透传给 TUI 都被当回车提交。
  // 拦下 Shift+Enter 改发 \n(LF, 0x0a)：claude TUI 把 \r 当「提交」、\n 当「插入换行」（等价 Ctrl+J，
  // 也是 /terminal-setup 给 Shift+Enter 配的字节）；codex/opencode 同遵 Unix 约定（\n 换行 / \r 提交）。
  // 曾发 ESC+CR(\x1b\r) 想冒充 Meta+Enter，但 PTY 把 ESC 与 CR 拆开 → claude 只认 \r 仍提交（误提交，
  // 已废弃）。CSI-u 序列 \x1b[13;2u 当前 claude 版本解析有 bug（anthropics/claude-code#11192），不用。
  // 关键（真机复修）：光 return false **不够**——xterm 的 customKeyEventHandler 返回 false 只是让 xterm 不处理，
  // **不阻浏览器默认**；Enter 的浏览器默认会往 xterm 隐藏 textarea 插一个换行 → 触发 xterm 的 input 事件补发 \r →
  // 与我们发的 \n 叠加成 \n\r、净效果仍是提交（真机抓帧实证：一次 Shift+Enter 发了 \n 和 \r 两帧）。故必须显式
  // e.preventDefault() 掐掉这个默认。守 props.active：本 handler 是 term 实例级、不像 onData 受 DOM 焦点隔离，
  // 多终端栅格里非焦点格也会被调到，须按焦点格守门防串台；跳过 IME 组合态（中文确认候选的 Enter）；
  // shell 会话维持原生 \r 提交（裸 shell 里 Shift+Enter 即回车，\n 在 readline 多为 no-op）。
  term.attachCustomKeyEventHandler((e) => {
    // 真实键盘输入即认领尺寸控制权（follower→controller，最后交互者胜）：keydown 早于
    // xterm 产出 onData，认领同步生效——本次按键的 onData 不会被下方 follower 观察态守门拦掉。IME 组合
    // 键（229）也是真实交互、一并认领。粘贴路在 onPaste 认领；claimSizeControl 自带幂等 + 锁/passive 守门。
    // 认领口径与 onData 送出门**必须一致**（[评审修·A1]）：onData 放行「非 active 但 textarea 经键盘途径
    // 持焦」的格，认领若只认 active，该格键入会被 follower 门静默吞掉（认领不了→永远 follower→丢键）。
    if (e.type === 'keydown' && (props.active || document.activeElement === term?.textarea)) {
      claimSizeControl()
      if (e.isTrusted && !props.passive && !inputLocked.value && (e.key.length === 1 || e.key === 'Enter' || e.key === 'Backspace')) terminalObserver().humanInput(props.sessionId)
    }
    // 键盘翻页（终端惯例 Shift+PageUp/Down 滚 scrollback）也是用户滚动意图：记一笔，让随后的 onScroll
    // 据视口真实位置更新贴底意向（否则键盘滚上去看历史会被下一帧输出拉回底部）。
    if (e.type === 'keydown' && (e.key === 'PageUp' || e.key === 'PageDown' || e.key === 'Home' || e.key === 'End')) {
      noteUserScroll()
    }
    // ── 快捷键一张表──
    // 判断收进 util/termKeymap.ts：默认行为统一；Codex 自管选区时交回原生复制/中断，
    // 逐条由单测钉住。这里只负责把决策变成动作。
    if (e.type !== 'keydown' || !props.active) return true
    const keyInput = {
      key: e.key,
      ctrlKey: e.ctrlKey,
      shiftKey: e.shiftKey,
      altKey: e.altKey,
      metaKey: e.metaKey,
      // 只有 Ctrl+C 系列才需要问选区：打字时每一帧都去问一次既没必要，也会踩到还没初始化好的实例。
      hasSelection: e.ctrlKey && (e.key === 'c' || e.key === 'C') ? !!term?.getSelection?.() : false,
      nativeSelection: sessionVendor.value === 'codex' && term?.buffer.active.type === 'alternate' &&
        term.modes.mouseTrackingMode !== 'none',
      interruptArmed: interruptArmed.value,
      // 云服务器的命令行（ssh）按键行为与本机 shell 终端一致。
      sessionKind: props.sessionId
        ? (() => { const k = fleet.sessions.find((s) => s.id === props.sessionId)?.kind; return k === 'ssh' ? 'shell' : k })()
        : undefined,
      composing: e.isComposing,
    }
    if (shouldDisarmInterrupt(keyInput)) disarmInterrupt()
    switch (decideTermKey(keyInput)) {
      case 'softNewline':
        // claude TUI 把 \r 当「提交」、\n 当「插入换行」；裸 shell 维持原生提交（表里的唯一差异）。
        // 光 return false 不够：Enter 的浏览器默认会往隐藏 textarea 插换行 → xterm 补发 \r → 净提交。
        if (!props.sessionId) return true
        emit('focus')
        kite.sendTermInput(props.sessionId, '\n')
        e.preventDefault()
        return false
      case 'nativeCopyOrInterrupt':
        // Codex owned-screen 持有选区：它自己区分复制与中断，网页不可按空 xterm 选区拦截。
        disarmInterrupt()
        e.preventDefault()
        return true
      case 'copy':
        // canvas 渲染下 xterm 没有 DOM 选区，浏览器默认 Ctrl+C 会复制空串盖掉我们写的剪贴板，须掐掉。
        if (navigator.clipboard?.writeText) void navigator.clipboard.writeText(term?.getSelection?.() ?? '').catch(() => {})
        e.preventDefault()
        return false
      case 'copyNoop':
        // Ctrl+Shift+C 没选中时什么也不做——**绝不**顺手变成打断。
        e.preventDefault()
        return false
      case 'armInterrupt':
        // 没选中时的第一次 Ctrl+C：先说一句，不送字节（用户决定的取舍——打断能力一次不少，
        // 但不该被一次复制的手势顺手触发）。
        armInterrupt()
        e.preventDefault()
        return false
      case 'interrupt':
        disarmInterrupt()
        return true // 放行，由 xterm 产出打断字节
      case 'paste':
        return false // 阻断 \x16 进 PTY；粘贴交给 DOM paste 事件（onPaste 接管）
      default:
        return true
    }
  })
  // 粘贴图片（修 #1）：xterm 在它的 helper textarea 上注册了 paste 监听、handlePasteEvent 第一行就 stopPropagation()，
  // 事件冒泡不到绑了 @paste 的 .term-host（onPaste 永不触发）。改在 textarea 上 capture 阶段直接监听，抢在 xterm 的
  // 冒泡监听之前拿到事件——图片项拦下上传、文本项取出透传 PTY（见 onPaste），均阻断 xterm 自身 paste 防双发。
  termTextarea =
    term.textarea ?? host.value?.querySelector<HTMLTextAreaElement>('textarea.xterm-helper-textarea') ?? null
  termTextarea?.addEventListener('paste', onPaste, { capture: true })
  // 移动端禁 helper textarea 唤系统键盘（[真机反馈⑩]）：xterm 自身在终端元素 mousedown 时会 focus 这个隐藏
  // textarea（tap 合成 mousedown 同样命中，我们只 capture 拦了 click），iOS 会给它弹键盘并**滚动 document
  // 去露出它**——该滚动不触发 visualViewport 事件，键盘避让/钉回全部旁路，fixed 输入组件整体漂没。移动端
  // 输入本就只走草稿层/键条（sendTermInput， 红线「不让系统键盘直灌 PTY」），inputmode=none 让它
  // 即便被 focus 也不唤键盘。桌面（>680）不动——IME/直敲仍靠它。
  termTextareaNativeFocus = null // 重建后是新 textarea：旧 bound focus 作废，让 sync 重新打补丁
  syncTermInputMode()
  // 上行按键：xterm 已把方向键 / Ctrl / 粘贴 / IME 组合结束的整串中文归一为终端字节串，原生透传。
  // 一旦本格收到输入即 emit focus，保证「正在打字的格」与父组件焦点态一致（先点别处再打字的边角场景）。
  // 非焦点格守门（[修 栅格悬浮即激活]）：**键盘**输入确需本 term 的 textarea 有 DOM 焦点（只有焦点格
  // term.focus()），但**鼠标协议上报不需要**——claude 等 TUI 开鼠标跟踪(1002/1003)后，指针滑过/滚过
  // 非焦点格 xterm 照走 onData 上报 → 旧代码无条件 emit('focus') → 悬浮即抢焦点 + 右栏文件面板跟随
  // 乱切（用户须小心翼翼绕开栅格才能操作文件）。故 !active 且 textarea 无真实 DOM 焦点（= 只能是鼠标
  // 上报）→ 一律丢弃，焦点切换只走显式单击（格 @mousedown / term-host @click）。保留 activeElement
  // 例外：万一 textarea 经键盘途径（如 Tab）拿到焦点，打字仍上行并经 emit('focus') 对齐栅格焦点态。
  term.onData((d) => {
    if (!props.sessionId) return
    // 被动镜像（[E1]）绝不上行（PiP 缩略无输入语义；接手打字走大小屏互换后的主视图）。
    if (props.passive) return
    // 到期只读锁：expired 时按键不下发（relay 侧亦会丢弃，此处本地即拦免黑洞）。
    // 不弹升级弹窗（按键反复触发=强制打扰）——底部只读锁条（term-lock-bar）常驻就在眼前，
    // 带「立即续费」CTA。会话仍可只读查看/滚动（xterm 滚动是客户端本地）。
    if (inputLocked.value) return
    if (!props.active && document.activeElement !== term?.textarea) return
    // 会话不在运行：一个字节都不上行。结束了——终端早已显示「已结束（只读）」，不是故障，不提示；
    // 挂起了（这台电脑暂时连不上）——键盘输入不会送到，告诉用户一次；鼠标与终端自己的应答不是用户的输入，静默。
    // 不自动补发：PTY 输入重放有副作用，恢复后旧按键可能打进新的上下文。
    if (!sessionAlive.value) {
      if (session.isSuspended(props.sessionId) && !isDeviceReply(d) && !isMouseReport(d)) {
        kite.noteTermInputBlocked(props.sessionId, 'machine_offline')
      }
      return
    }
    // follower 观察态不上行：此时 onData 只可能是鼠标协议上报 / 终端自动应答（DSR 等）
    // ——坐标基于缩放后的网格必错位，且多端同看时重复应答会搅乱远端 readline。键盘/粘贴等真实交互在
    // keydown/onPaste 已先认领转 controller，不会走到这里被拦。
    if (isFollower.value) return
    // 接管手势里的鼠标上报不送达（合流点说明见 onUserScrollGesture）：此刻 isFollower 已因认领翻成 false。
    if (takeoverGesture && isMouseReport(d)) return
    // Device reports are generated by parsing output, not by the user's keyboard.
    // They must never select a terminal or move focus.
    if (!isDeviceReply(d)) emit('focus')
    kite.sendTermInput(props.sessionId, d)
  })
  // rAF 写入合并器：把一帧内到达的多段下行字节拼接成一次 term.write（无损，仅削主线程
  // 逐帧 write 抖动）。输出跟随（[E2]）在每帧 flush 后统一贴底。
  writeCoalescer = new TermWriteCoalescer(
    (data) => {
      const target = term
      writeQueue.push((done) => {
        if (!target || term !== target) { done(); return }
        target.write(data, () => {
          if (term === target) {
            if (data.length) terminalObserver().frame(sid)
            afterLiveWrite()
          }
          done()
        })
      })
    },
  )
  function afterLiveWrite() {
      if (!sessionAlive.value) releaseMouseModeIfEnded() // 结束前最后几帧里的鼠标跟踪开关，写完再复位
      lastOutputAt = Date.now() // 输出活跃基准：遮罩据此判「还在灌 vs 已静默」
      // 贴底跟随：意向开着就随输出滚到底（xterm 自身只在「已贴底」时才跟随，reflow 把视口留在中段
      // 之后就再也不跟了——正是栅格小窗里 codex「不到底、也不自动滚」的成因）。用户上滚看历史时意向
      // 已关，这里不动它。follow（PiP 只读镜像）恒贴底，语义不变。
      stickToBottom()
      // 每帧 flush 重置 settle 计时器：输出停下后补一发兜底重绘，清 WebGL 渐进漏绘的输入框残影。
      scheduleSettleRepaint()
      // 激活重绘也随每帧输出重置——洪流（codex base64 巨块 / 大 build 日志）灌完
      // 静默后才 jiggle，覆盖「激活时还在灌、单发 jiggle 被冲糊」的 case（scheduleSettleRepaint 治渲染层
      // 漏绘，这条治产端 seq 缺口残影，两者正交并存）。
      scheduleActivationRepaint()
      // 字节已真正写入 xterm → 回 term.ack（内部 100ms 节流），relay 据此
      // 推进在途账本。后台标签页 rAF 暂停 → 不 flush 不 ack → relay 自动暂停该会话推流（省流量）。
      if (sid) kite.ackTermConsumed(sid)
  }
  // 下行 PTY 字节（带 seq）→ 状态机（snapshot 未到前入 pending；稳态 seq>baseSeq 经 coalescer 合批写；
  // 晚到快照窗口内兼作尾帧留存）。
  unsub = session.onTermOutput(sid, (bytes, seq) => {
    if (reattach) execActions(reattach.output(bytes, seq))
  })
  // 重连补屏：快照回包 → 状态机（首个=锚定重放+flush pending；
  // 晚到=保序+尾帧重放+rebase；ended 最终屏晚到覆盖一次的语义由状态机内 lateUsed 承接）。
  unsubSnap = session.onTermSnapshot(sid, (bytes, lastSeq, cols, rows) => {
    // 真快照到达即取消空兜底计时器（旧实现靠幂等挡后续空帧，这里显式取消防漂移）。
    if (snapTimer) {
      clearTimeout(snapTimer)
      snapTimer = null
    }
    // 回包落地即解除 resync 单飞与两只计时器（评审修②：不清节流计时器会让句柄被后续
    // requestResync 覆盖成孤儿）；状态机若在 snapshot() 内又检出尾链缺口，会再发 resync 动作按节流重拉。
    resyncInFlight = false
    clearResyncTimers()
    if (reattach) execActions(reattach.snapshot(bytes, lastSeq, cols, rows))
    // 快照直写不经 coalescer（无 flush 回调）：此刻已消费到最新（快照覆盖 +
    // 尾帧重放），显式回一发 ack 推进 relay 在途账本——拥塞期「丢帧→resync→快照」循环里账本随每轮清账。
    kite.ackTermConsumed(sid)
    // 到场认领：挂载后第一份快照 = 人刚打开这个终端（resync 快照走同一回调但不是人到场，
    // 靠 didMountClaim 只放第一份）。放在自动重绘之前，jiggle 的行列取的是认领后的容器尺寸。
    if (!didMountClaim) {
      didMountClaim = true
      claimOnArrival()
    }
    // 切会话自动重绘：首帧快照落地后自动 jiggle 一次，擦掉快照忠实带来的产端残影。
    //
    // 挂在**快照回调内**而非 onMounted：残影在 daemon 权威字节流里，切会话拉的快照原样携带它（:77），
    // 故必须等快照真落地、屏上确有内容再抖——早于快照会与首帧重放竞态（抖的是空屏，等于白抖一次节流额度）。
    // 只在**挂载后第一次**快照触发：后续 resync（seq 缺口 / 重连 / 尺寸 settle）都会走同一回调，
    // 那些是高频且非用户显式发起的时刻，正是否决自动化所针对的场景，不可搭车。
    if (!didMountRepaint) {
      didMountRepaint = true
      // 不再首帧快照即单发 jiggle（洪流未平息时会被冲糊），改 arm 静默后重绘。
      armActivationRepaint()
    }
  })
  kite.requestTermSnapshot(sid)
  // 失败兜底：snapshot 800ms 未回（旧 daemon 无此能力 / 网络慢）→ 空兜底放行 pending，不卡白屏（G1 降级
  // 可用）；状态机同时开启尾帧留存，真快照晚到时精确拼接（晚到竞态修复）。
  snapTimer = setTimeout(() => {
    snapTimer = null
    if (reattach) execActions(reattach.emptyFallback())
  }, 800)
  // 加载遮罩最多显示 1.2 秒，超时无条件 forceReveal。
  // 不能调 scheduleReveal——它会被已排程的 armReveal 等静默循环短路，而 codex 内联渲染连 idle 都
  // 无 180ms 静默（实测 max 间隔 64ms）→ 遮罩永转。绝不把用户永久卡在加载遮罩后（红线 G1 降级诚实可用）。
  revealHardTimer = setTimeout(() => {
    revealHardTimer = null
    forceReveal()
  }, 1200)
}

// teardownTerm 拆终端 + 复位补屏去重态（[#11b]：重建前清干净，让新 term 重新请求并应用 snapshot）。
function teardownTerm() {
  // 复位贴底意向：重建的 term 从「跟随最新」起步（切会话/换背景图不继承上一实例的上滚状态）。
  stickBottom = true
  lastUserScrollAt = 0
  // 复位自动重绘去重旗：切走再切回 = 新一轮挂载 = 应再擦一次残影
  //（`:key=sid` 令切会话必走 teardown→initTerm，见 SessionStage.vue 的终端渲染）。
  didMountRepaint = false
  didMountClaim = false
  // 清激活重绘 settle 态（防在已拆 term 上触发 jiggle）。
  activationRepaintArmed = false
  if (activationRepaintTimer) {
    clearTimeout(activationRepaintTimer)
    activationRepaintTimer = null
  }
  if (snapTimer) {
    clearTimeout(snapTimer)
    snapTimer = null
  }
  // 清 resync 单飞/节流/过期态：防在已拆 term 上补拉快照或过期回调误触状态机。
  if (resyncTimer) {
    clearTimeout(resyncTimer)
    resyncTimer = null
  }
  if (resyncExpireTimer) {
    clearTimeout(resyncExpireTimer)
    resyncExpireTimer = null
  }
  resyncInFlight = false
  lastResyncAt = 0
  // 清尺寸对账/重绘计时器 + 缩放样式：防在已拆/重建的 term 上误触。
  if (sizeResyncTimer) {
    clearTimeout(sizeResyncTimer)
    sizeResyncTimer = null
  }
  if (repaintTimer) {
    clearTimeout(repaintTimer)
    repaintTimer = null
  }
  clearFollowStyles()
  // 复位加载遮罩态：清揭开排程 + 回到加载态，让重建的 term 重新走「遮罩→快照→淡入」。
  if (revealTimer) {
    clearTimeout(revealTimer)
    revealTimer = null
  }
  if (revealHardTimer) {
    clearTimeout(revealHardTimer)
    revealHardTimer = null
  }
  if (revealRaf != null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(revealRaf)
  revealRaf = null
  terminalReady.value = false
  termTextarea?.removeEventListener('paste', onPaste, { capture: true })
  termTextarea = null
  unsub?.()
  unsub = null
  unsubSnap?.()
  unsubSnap = null
  // 丢弃未 flush 的积压 + 取消挂起帧（不写进正被拆的 term）。
  writeQueue.dispose()
  writeCoalescer?.dispose()
  writeCoalescer = null
  // 清 settle 兜底重绘计时器：防在已拆/重建的 term 上误触 refresh。
  if (repaintSettleTimer) {
    clearTimeout(repaintSettleTimer)
    repaintSettleTimer = null
  }
  // 清空闲期兜底 interval：防对已拆 term 空转。
  if (idleRepaintTimer) {
    clearInterval(idleRepaintTimer)
    idleRepaintTimer = null
  }
  term?.dispose()
  term = null
  fit = null
  webglAddon = null // 随 term.dispose 一并失效，清引用防在已拆实例上清 model
  // 丢弃拼接状态机：重建的 term 由 initTerm 配全新实例、重新走「请求快照 → 锚定重放」。
  reattach = null
  // 清 E2E 取证口（仅 mock；prod 死常量摇树）。
  if (config.mock && props.sessionId) {
    const w = window as unknown as { __KITE_MOCK_TERMS__?: Record<string, unknown> }
    if (w.__KITE_MOCK_TERMS__) delete w.__KITE_MOCK_TERMS__[props.sessionId]
  }
}

// 浏览器标签页重新可见时强制 fit 一次：切到别的浏览器 tab 再切回来，
// 容器从 0 尺寸恢复，但 ResizeObserver 不一定在 hidden 期间记录到尺寸变化、回来后可能不触发 → 列数可能
// 仍停在隐藏期被算坏的值。这里在 visibilitychange→visible 时主动 scheduleFit（doFit 自带 0 尺寸护卫，
// 真没尺寸就跳过、不会算坏），重新对齐 web 与 daemon 列数。
function onVisibilityChange() {
  if (document.visibilityState === 'visible') {
    claimOnArrival() // 回到本标签页 = 人到场：被他端让位过的也认领回来（认领自带幂等，已持有则 no-op）
    scheduleFit()
    forceFullRepaint() // 回到本 tab 时整屏重画，清隐藏期 WebGL 冻结帧残影
  }
}

onMounted(() => {
  if (!props.sessionId || !host.value) return
  initTerm()
  // 布局落定后补一次 fit（真机修：切会话/切焦点格丢输入条 + 无法上滚）：initTerm 内的同步 doFit() 可能在
  // 浏览器完成首帧布局前就跑（切焦点格 / 切会话时新容器尺寸尚未稳定、或被 0 尺寸护卫跳过），算出错误行数，
  // 且因「容器尺寸此后不变」后续同尺寸 refit 不会改变结果 → 输入条被挤出视口、scrollback 行数错乱（只有真
  // 尺寸变化如切栅格模式才纠回）。双 rAF 等首帧布局真正落定后再 scheduleFit 一次，按真实尺寸重算并 pushResize
  // 同步给 daemon PTY（dedup 守门：行数没变则不重复上报，无多余 resize 抖动）。测试环境无 rAF → 回落直接 scheduleFit。
  if (typeof requestAnimationFrame === 'function') {
    mountFitRaf = requestAnimationFrame(() => {
      mountFitRaf = requestAnimationFrame(() => {
        mountFitRaf = null
        scheduleFit()
      })
    })
  } else {
    scheduleFit()
  }
  // 容器尺寸变化 → 防抖 fit + 上报（首帧布局后也会触发一次，纠正初始 fit）。ro 跟随组件生命周期、不随 term 重建。
  ro = new ResizeObserver(() => scheduleFit())
  ro.observe(host.value)
  document.addEventListener('visibilitychange', onVisibilityChange)
  // 竖屏键盘/旋转重 fit 信号源：本处只管 fit/refit。onVisualViewport 内自带 isNarrow 闸。
  vv = typeof window !== 'undefined' ? window.visualViewport : null
  vv?.addEventListener('resize', onVisualViewport)
  vv?.addEventListener('scroll', onVisualViewport)
  if (typeof window !== 'undefined') window.addEventListener('orientationchange', onOrientation)
  // 触摸手势（单指滚动接管 + 双指 pinch）：挂在 host（.term-host，跨 xterm 重建
  // 持久），{passive:false} 以便 preventDefault 接管（滚动态 touchmove / pinch 双指）。xterm6 不处理 touch
  //（Gesture 死代码），单指必须由 useTermTouchGestures 接管，见该文件头注释。host.value 此时必非空（上面已 return 守门）。
  const h = host.value
  h.addEventListener('touchstart', onTermTouchStart, { passive: false })
  h.addEventListener('touchmove', onTermTouchMove, { passive: false })
  h.addEventListener('touchend', onTermTouchEnd)
  h.addEventListener('touchcancel', onTermTouchCancel)
  // 用户滚动手势探针（贴底意向的唯一开关来源）：滚轮 / 触摸 / 按下（含拖滚动条）。capture 保证
  // xterm 内部处理前先记一笔；passive 不干预默认行为，纯观察，不影响既有手势/滚动逻辑。
  h.addEventListener('wheel', onUserScrollGesture, { passive: true, capture: true })
  h.addEventListener('touchstart', onUserScrollGesture, { passive: true, capture: true })
  h.addEventListener('mousedown', onUserScrollGesture, { passive: true, capture: true })
  // 接管手势的收尾与兜底：松开清标记；窗口失焦 / 标签页隐藏时松开事件可能永远收不到，标记不能悬挂着吞掉之后的手势。
  document.addEventListener('mouseup', onTakeoverMouseUp, true)
  window.addEventListener('blur', clearTakeoverGesture)
  document.addEventListener('visibilitychange', clearTakeoverGesture)
})

// 会话运行态翻转：恢复运行 → 清掉「输入没送到」的已提示记录（之后再失败重新提示）；
// 真结束（非挂起）→ 本地复位鼠标跟踪，滚轮回到本地回看。
watch(sessionAlive, (alive) => {
  if (alive) {
    if (props.sessionId) kite.resetInputNotices(props.sessionId)
    return
  }
  releaseMouseModeIfEnded()
})

// 背景图开关切换（[#11b]）：allowTransparency 只能构造时设、且与 WebGL 冲突 → 拆掉旧 term 重建。
// 仅监听「是否启用背景图」的布尔翻转（背景图 URL/不透明度变化由 CSS 变量热更新、无需重建）。
watch(
  () => !!termPrefs.prefs.bgImage,
  () => {
    if (!host.value) return
    teardownTerm()
    initTerm()
  },
)

// 切焦点格：本格由非焦点变焦点 → 抢键盘焦点（接键）。
// 从焦点变非焦点不主动失焦——让新焦点格 term.focus() 自然把焦点夺走即可（xterm 同时只有一个 DOM 焦点）。
// 重新成为焦点格 = 从隐藏（栅格 single 模式非焦点格不渲染 / 容器曾 0 尺寸）转可见的时机：主动 scheduleFit
// 一次，重新算 cols/rows 并经 pushResize 把正确列数同步给 daemon PTY，避免 web 与 daemon 列数不一致致错乱。
watch(
  () => props.active,
  (on) => {
    if (on) {
      if (!isNarrow.value) term?.focus() // 移动端不抢焦点（[真机反馈⑩]），fit 照做
      scheduleFit()
      forceFullRepaint() // 重新成焦点格（栅格 single 模式非焦点格曾隐藏）时整屏重画，清冻结帧残影
    }
  },
)

// 终端外观热更新（[#11]）：改字体/字号/行高/背景色即时应用到 xterm。字号/行高变会改 cols/rows，
// 必须 doFit() 重新 fit + 上报 resize，否则远端 PTY 行列与网页不一致致换行错乱。
watch(
  termPrefs.prefs,
  () => {
    if (!term) return
    const p = termPrefs.prefs
    term.options.fontFamily = p.fontFamily
    term.options.fontSize = p.fontSize
    term.options.lineHeight = p.lineHeight
    // 背景图开启时 xterm 须维持透明（rgba(0,0,0,0)），否则不透明纯色会盖死工作区背景图——
    // 这里曾无条件用 p.bgColor 覆盖，导致背景图被全黑实色盖住、调可见度也无效（#bg 修复）。
    term.options.theme = termTheme(p.bgColor, !!p.bgImage)
    doFit()
  },
  { deep: true },
)
watch(() => themeStore.isDark, () => {
  if (term) term.options.theme = termTheme(termPrefs.prefs.bgColor, !!termPrefs.prefs.bgImage)
})

// 粘贴图片 / 拖入文件 → 上传该机注入路径；文本粘贴 → 取 text/plain 透传 PTY（见下）。
// 修微信/QQ 截图粘贴静默 BUG：标准 image file item 抓不到时走异步兜底 + 诚实提示，绝不静默。
function onPaste(e: ClipboardEvent) {
  const dt = e.clipboardData
  if (!dt) return
  const imgs: File[] = []
  for (const it of Array.from(dt.items)) {
    if (it.kind === 'file' && it.type.startsWith('image/')) {
      const f = it.getAsFile()
      if (f) imgs.push(f)
    }
  }
  if (imgs.length) {
    // 图片：拦下交给上传，并 stopImmediatePropagation 阻断注册在同一 textarea 上的 xterm paste 监听。
    e.preventDefault()
    e.stopImmediatePropagation()
    claimSizeControl() // 真实交互
    void uploadFiles(imgs)
    return
  }
  // 文本粘贴（修：ctrl+v 粘贴）：原依赖「文本冒泡给 xterm 自己粘」在本封装(capture 监听抢先 + xterm6 paste
  // 路径)下不生效，致 ctrl+v 无反应。改为显式从 clipboardData 同步取 text/plain（paste 事件内可直接读、不需
  // navigator.clipboard 权限）透传 PTY，并阻断 xterm 自身 paste 防双粘。
  const text = dt.getData('text/plain')
  if (text && props.sessionId) {
    e.preventDefault()
    e.stopImmediatePropagation()
    claimSizeControl() // 真实交互
    emit('focus')
    // 先按 xterm 内置 paste 合同把 CRLF/LF 统一为一个 CR，再包 bracketed paste：本 capture 路径为同时
    // 接管图片与文本而绕过了 xterm 自身的 prepareTextForTerminal；若把 CRLF 原样送给 Codex，它会把 CR、LF
    // 分别解释为一次换行，表现为每行之间多一行。共享规范化不按 vendor 分支，并保留连续换行代表的真实空行。
    if (e.isTrusted) terminalObserver().humanInput(props.sessionId)
    kite.sendTermInput(props.sessionId, prepareBracketedTerminalPaste(text))
    return
  }
  // 既无标准 image file、又无纯文本：可能是微信/QQ 截图（私有剪贴板格式 / text/html 带 <img>）。
  // 含非文本内容 → 拦下走异步兜底解析；取不到图片就诚实提示（不静默，红线 G1）。
  if (hasNonTextClipboard(dt.types)) {
    e.preventDefault()
    e.stopImmediatePropagation()
    const html = dt.getData('text/html')
    void tryClipboardImageFallback(html)
  }
}

// tryClipboardImageFallback 兜底取剪贴板图片（取图逻辑抽进共享 util）：
//   a) 先解析 text/html 内的 <img src="data:image/..."> （微信富文本粘贴常见）；
//   b) 再试 navigator.clipboard.read() 异步读 ClipboardItem 的 image blob；
//   c) 都取不到 → 终端诚实提示，引导改用拖拽 / 文件抽屉（绝不静默，红线 G1）。
async function tryClipboardImageFallback(html: string) {
  const f = await readClipboardImageFile(html)
  if (f) {
    void uploadFiles([f])
    return
  }
  // 取不到图片：诚实提示（红线 G1），改走 DOM 状态条而非 term.write（不污染 TUI 重绘）。
  failNewNotice('', { failKind: 'pasteNoFile' })
}
function onDrop(e: DragEvent) {
  // 拖机群节点进会话区曾经是「跳过 agent 直接建一条委派任务」的重路径。
  // 它已随委派页一起退役：委派是行动的前身，那些能力现在由行动承接，
  // 真实用法是在智能体里 @ 另一台机器让它自己去调用——那条路不经过这里，不受影响。
  // 这里保留识别与吞掉事件：拖进来什么也不发生，好过跳去一个已经不存在的页面。
  if (readMachineRef(e.dataTransfer)) {
    e.preventDefault()
    return
  }
  // 拖 workspace 已存在文件/目录进终端 = 注入文件引用：
  // FileDrawer 拖源写了 application/x-kite-fileref，优先处理它（不是上传字节，是注入已有路径引用）。
  const refRaw = e.dataTransfer?.getData('application/x-kite-fileref')
  if (refRaw) {
    e.preventDefault()
    attachFileRefFromDrag(refRaw)
    return
  }
  const files = e.dataTransfer?.files
  if (!files || !files.length) return
  e.preventDefault()
  void uploadFiles(Array.from(files))
}

// 把拖入的 fileref 解析后发 term.attach-path（daemon 沙箱解析 + ttySpec.formatFileRef 注入）。
// 拖到无活动会话 / 解析失败 → 终端里诚实提示（红线 G1）。引用格式由 daemon 决定，web 不自拼 @path。
function attachFileRefFromDrag(raw: string) {
  if (!props.sessionId) {
    term?.write(`\r\n\x1b[33m[kite] ${t('term.dropNeedsSession')}\x1b[0m\r\n`)
    return
  }
  let ref: { root?: string; relPath?: string }
  try {
    ref = JSON.parse(raw)
  } catch {
    return
  }
  if (!ref.root || !ref.relPath) return
  attachFileRef(props.sessionId, ref.root, ref.relPath)
}

// 上传一个文件：
//   - 一律经 attachSessionFile：协商成功的 ≤1MiB 附件直接经 relay，其他经 OSS 中转（上限 50MB）。
//   - >50MB：诚实拒（不发）。
// 任一步失败诚实提示、不静默丢（红线 G1）。
// 上传状态全程走 DOM 瞬态状态条，**不再 term.write 进终端字节流**（防污染 TUI 重绘）。
const MAX_BATCH_UPLOAD_FILES = 12

interface UploadBatchProgress {
  noticeId: number
  current: number
  total: number
}

// 一批先整体校验、再顺序上传。并发把 N 个大图同时打向 blob 端点会瞬间耗尽突发桶，表现为
// 前几张成功、后几张 429；顺序队列既保留防频，也不会在一批中间自相残杀。
async function uploadFiles(files: File[]) {
  if (!props.sessionId || files.length === 0) return
  if (files.length > MAX_BATCH_UPLOAD_FILES) {
    failNewNotice('', { failKind: 'tooMany', limit: String(MAX_BATCH_UPLOAD_FILES) })
    return
  }
  const tooBig = files.find((file) => file.size > MAX_ATTACHMENT_BYTES)
  if (tooBig) {
    failNewNotice(tooBig.name || 'upload', {
      failKind: 'tooBig', limit: (MAX_ATTACHMENT_BYTES / 1024 / 1024).toFixed(0),
    })
    return
  }
  if (files.length === 1) {
    await uploadFile(files[0])
    return
  }
  const noticeId = startUploadNotice(files[0].name || 'upload', 1, files.length)
  for (let index = 0; index < files.length; index += 1) {
    const file = files[index]
    patchUploadNotice(noticeId, {
      name: file.name || 'upload', current: index + 1, total: files.length, state: 'uploading',
    })
    const uploaded = await uploadFile(file, { noticeId, current: index + 1, total: files.length })
    if (!uploaded) return
  }
  finishUploadNotice(noticeId)
}

async function uploadFile(file: File, batch?: UploadBatchProgress): Promise<boolean> {
  const sid = props.sessionId
  if (!sid) return false
  const name = file.name || 'upload'
  if (file.size > MAX_ATTACHMENT_BYTES) {
    failNewNotice(name, { failKind: 'tooBig', limit: '50' })
    return false
  }
  const noticeId = batch?.noticeId ?? startUploadNotice(name)
  try {
    await attachSessionFile(sid, file)
    if (!batch) finishUploadNotice(noticeId)
    return true
  } catch (err) {
    failUploadNotice(noticeId, { failKind: 'error', err: err instanceof Error ? err.message : String(err) })
    return false
  }
}

// 暴露强制重 fit 入口给父组件：栅格列数 / 格数 / 单格↔栅格切换后，TerminalView 各格的
// 容器高度被 grid-auto-rows:1fr 改了但 ResizeObserver 不一定及时重排 → 父组件（TerminalGrid）布局变更后
// nextTick 调本入口强制按新容器尺寸重 fit。复用 scheduleFit（100ms 防抖 + doFit 的容器 0 尺寸护卫），
// 与 visibilitychange / 焦点切入强制 fit 同一路径：真没尺寸就跳过、回到可见再 fit，不会按 0 算坏列数。
// 换成对话模式没成功时，把键盘焦点还给终端（移动端按既有约定不抢焦点）。
function focusTerminal() {
  if (term && !isNarrow.value) term.focus()
}
defineExpose({ refit: scheduleFit, focus: focusTerminal })

onBeforeUnmount(() => {
  if (resizeTimer) clearTimeout(resizeTimer)
  if (mountFitRaf != null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(mountFitRaf)
  mountFitRaf = null
  ro?.disconnect()
  document.removeEventListener('visibilitychange', onVisibilityChange)
  // 注销竖屏 fit 信号源 + 手势监听，防泄漏 / 卸载后回调。
  vv?.removeEventListener('resize', onVisualViewport)
  vv?.removeEventListener('scroll', onVisualViewport)
  vv = null
  if (typeof window !== 'undefined') window.removeEventListener('orientationchange', onOrientation)
  if (orientationTimer) {
    clearTimeout(orientationTimer)
    orientationTimer = null
  }
  // pinch HUD 定时器由 useTermTouchGestures 自己的 onBeforeUnmount 清理（手势逻辑已抽出）。
  const h = host.value
  if (h) {
    h.removeEventListener('touchstart', onTermTouchStart)
    h.removeEventListener('touchmove', onTermTouchMove)
    h.removeEventListener('touchend', onTermTouchEnd)
    h.removeEventListener('touchcancel', onTermTouchCancel)
    h.removeEventListener('wheel', onUserScrollGesture, { capture: true })
    h.removeEventListener('touchstart', onUserScrollGesture, { capture: true })
    h.removeEventListener('mousedown', onUserScrollGesture, { capture: true })
  }
  document.removeEventListener('mouseup', onTakeoverMouseUp, true)
  window.removeEventListener('blur', clearTakeoverGesture)
  document.removeEventListener('visibilitychange', clearTakeoverGesture)
  clearTakeoverGesture()
  clearAllUploadNotices() // 清上传状态条的自动消失定时器，防回调在销毁后乱跑
  teardownTerm() // [#11b] 复用拆终端逻辑（含 snapTimer / paste 监听 / 订阅 / dispose）
})
</script>

<template>
  <div
    ref="host"
    class="term-host"
    @click="
      () => {
        emit('focus')
        if (!isNarrow) term?.focus() // 移动端点终端不聚焦 xterm（[真机反馈⑩]，防系统键盘直灌 PTY）
      }
    "
    @drop="onDrop"
    @dragover.prevent
  >
    <!-- xterm 挂载台：controller 铺满；follower 钉 PTY 网格像素盒 + CSS 缩放（内联样式由
         syncFollowScale 维护）。必须先于各 overlay（overlay 均 absolute 浮其上）。 -->
    <div ref="stage" class="term-stage"></div>

    <!-- 「再按一次才打断」：一句话说清这次按键做了什么、想复制该按什么。
         不用弹窗——弹窗会抢走终端焦点，下一次按键就落不回来了。 -->
    <div v-if="interruptArmed" class="term-interrupt-hint" role="status" data-testid="term-interrupt-hint">
      {{ t('term.interrupt.confirm') }}
    </div>

    <!-- 尺寸跟随角标 + 重绘：follower 态如实标注「跟随远端行列」并给显式接管入口
        （打字/粘贴也会自动接管）；「重绘」对活会话常备——远端 TUI 全量重绘，清历史残影。低调角标、
         不遮终端内容（pointer-events 仅按钮生效）。 -->
    <div
      v-if="!passive && terminalReady && (isFollower || sessionAlive)"
      class="term-size-ctl"
      data-testid="term-size-ctl"
    >
      <template v-if="isFollower">
        <span class="tsc-text" data-testid="term-follow-hint">{{
          t('term.follow.hint', { cols: followCols, rows: followRows })
        }}</span>
        <button
          type="button"
          class="tsc-btn primary"
          data-testid="term-follow-claim"
          @click.stop="claimSizeControl"
        >
          {{ t('term.follow.claim') }}
        </button>
      </template>
      <button
        v-if="sessionAlive && !inputLocked"
        type="button"
        class="tsc-btn"
        data-testid="term-repaint"
        :title="t('term.repaint.title')"
        @click.stop="repaintRemote"
      >
        {{ t('term.repaint') }}
      </button>
      <!-- 使用小技巧入口（默认收起、绝不自动弹）：残影→重绘 / 跨机器调用 / 文件 @ 引用 / 栅格同屏。 -->
      <TermTipsPopover />
    </div>

    <!-- 加载过渡遮罩：进入会话时盖住快照重绘的混乱过渡，settle 后淡入干净终端。
         与终端同色（--term-cell-bg / --term-bg）的薄遮罩 + 低调细旋转 + 文案；揭开前 pointer-events 拦交互。
         terminalReady 置 true 后 CSS opacity 过渡淡出（~180ms）。xterm 自身已 term.open(host) 挂在本 div 内、
         遮罩 absolute inset:0 浮在其上。 -->
    <transition name="term-reveal">
      <div v-if="!terminalReady" class="term-loading" aria-hidden="true">
        <span class="term-loading-spinner"></span>
        <span class="term-loading-text">{{ loadingText }}</span>
      </div>
    </transition>

    <!-- 上传瞬态状态条：浮在终端一角，**不写进终端字节流**（防与 agent 全屏重绘交错）。
         uploading 转圈 / done 自动消失 / failed 红点可手动关。pointer-events:none 不挡终端交互，
         仅失败条的关闭按钮可点。aria-live 让读屏播报上传结果。 -->
    <div v-if="uploadNotices.length" class="term-uploads" aria-live="polite">
      <div v-for="n in uploadNotices" :key="n.id" class="term-upload" :class="n.state">
        <span v-if="n.state === 'uploading'" class="tu-spin" aria-hidden="true"></span>
        <span v-else class="tu-dot" :class="n.state" aria-hidden="true"></span>
        <span class="tu-text" :title="uploadNoticeText(n)">{{ uploadNoticeText(n) }}</span>
        <button
          v-if="n.state === 'failed'"
          type="button"
          class="tu-close"
          :title="t('common.close')"
          :aria-label="t('common.close')"
          @click="dismissUploadNotice(n.id)"
        >×</button>
      </div>
    </div>

    <!-- opencode 背景图不透出诚实告知：opencode TUI 逐格填自身主题背景 → 盖住背景图。
         浮在终端顶部一角、可关闭；给 opencode 侧透明主题指引。不静默留半盖黑屏假象（红线 G1）。 -->
    <div v-if="showOpencodeBgNotice" class="term-bg-notice" role="note" data-testid="opencode-bg-notice">
      <span class="tbn-text">{{ t('term.opencodeBg.notice') }}</span>
      <button
        type="button"
        class="tbn-close"
        :title="t('common.close')"
        :aria-label="t('common.close')"
        @click="dismissOpencodeBgNotice"
      >×</button>
    </div>

    <!-- 双指 pinch 调字号浮显：仅 pinch 过程中显示当前字号，松手 ~700ms 后清。
         浮终端中央、pointer-events:none 不挡手势；只显数字、不依赖 i18n。 -->
    <div v-if="pinchHud != null" class="term-pinch-hud" aria-hidden="true">{{ pinchHud }}px</div>

    <!-- 到期只读锁条：expired 时终端转只读——底部细条如实告知「只读·续费恢复操控」+ 续费入口。
         不铺满盖屏（保「只读可看」：滚动/查看仍可用），只此条 pointer-events 生效。onData 已本地拦下按键。 -->
    <div v-if="inputLocked" class="term-lock-bar" data-testid="term-lock-bar">
      <span class="tl-text">{{ ent.lockHint?.('input') }}</span>
      <button type="button" class="tl-cta" @click="ent.resolveBlock?.()">{{ ent.nextStep?.() }}</button>
    </div>
  </div>
</template>

<style scoped>
.term-host {
  position: relative; /* 加载遮罩 absolute inset:0 以本格为定位上下文 */
  flex: 1;
  min-height: 0;
  width: 100%;
  /* [#11/#11b/#bg] 终端格背景：无背景图=个性化纯色；有背景图=透明（--term-cell-bg），
     让背景图改由「整个正文工作区」(SessionStage .term-workspace) 一张铺满、透过来，
     不再每格各画一张（旧版割裂观感）。termPrefs 写 CSS 变量。 */
  background-color: var(--term-cell-bg, var(--term-bg, #1a1b26));
  border-radius: 10px;
  padding: 8px 10px;
  overflow: hidden;
}
/* 暗壳接缝——本 plan 唯一对终端的改动。
   浅壳时终端靠明暗反差自然分离（碧落白 vs Tokyo Night 暗底，边界不言自明）；暗壳下这个反差**没了**：
   夜霄 #121A26 与终端默认底 #1a1b26 几乎同色，终端会整个糊进壳里、失去轮廓。故暗色下显式描一道边。

   两个刻意的选择：
   ① 用 box-shadow 不用 border——border 会改内容盒尺寸，而 FitAddon 正是量这个盒算行列的：
  增加边框会改变终端可用宽度，引起列数变化和重新布局。
      box-shadow 只画不占位，几何零影响。
   ② 用 --line 中性描边，不接管 --term-bg——终端背景色是用户亲手调的（红线，见 stores/theme.ts）。
      用户把终端调成浅色时，这道中性描边同样成立。 */
:root[data-theme='dark'] .term-host {
  box-shadow: 0 0 0 1px var(--line);
}
/* xterm 挂载台：默认铺满 host（FitAddon 量它算行列）；follower 态由 syncFollowScale
   内联钉像素盒 + transform 缩放（内联覆盖这里的 100%）。 */
.term-stage {
  width: 100%;
  height: 100%;
}
/* 尺寸跟随角标 + 重绘：右下低调角标，mono 小字、半透明，hover 提亮；
   不挡终端交互（自身可点，位置避开输入行左侧主区）。 */
/* 「再按一次才打断」提示：贴着终端底部居中，一行说完就走。 */
.term-interrupt-hint {
  position: absolute;
  left: 50%;
  bottom: 12px;
  z-index: 4;
  max-width: min(92%, 520px);
  transform: translateX(-50%);
  padding: 6px 12px;
  border-radius: 999px;
  background: rgba(21, 22, 30, 0.88);
  color: #e7ecf5;
  font-size: 12px;
  line-height: 1.5;
  text-align: center;
  pointer-events: none;
}

.term-size-ctl {
  position: absolute;
  right: 10px;
  /* 起会话失败横幅出现时按它的实测高度上移（--term-bottom-inset 由 SessionStage 下发，
     此前两者压在同一个角上，横幅自己的关闭键点不着。 */
  bottom: calc(8px + var(--term-bottom-inset, 0px));
  z-index: 3;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 3px 6px;
  border-radius: 6px;
  background: rgba(21, 22, 30, 0.72);
  color: #a9b1d6;
  font-family: var(--mono, monospace);
  font-size: 11px;
  opacity: 0.55;
  transition: opacity 0.14s;
}
.term-size-ctl:hover {
  opacity: 1;
}
.tsc-text {
  opacity: 0.8;
  letter-spacing: 0.02em;
}
.tsc-btn {
  border: 1px solid rgba(169, 177, 214, 0.35);
  background: transparent;
  color: inherit;
  border-radius: 4px;
  padding: 1px 7px;
  font: inherit;
  cursor: pointer;
}
.tsc-btn:hover {
  border-color: #7aa2f7;
  color: #c0caf5;
}
/* 「接管」比同排的「重绘」显眼一档就够：滚动已经会自动接管，这枚按钮只是**另一条**
   显式入口，不必再靠描边 + 双层阴影 + 饱和实心块去抢注意力——那套强化本是在补「滚动无效」的坑。
   只提颜色、不加体量：常态仍是透明底，靠亮蓝描边 + 亮蓝文字从同排的灰蓝里拎出来，hover 才填实。
   ⚠ 这里**刻意不用纸面主题 token**：整条角标是浮在终端上的深色覆盖层、底色恒定不跟主题走，
   套 --azure-soft 会在暗色主题下被调暗成 rgb(62,110,155)，深底上直接糊掉（实测）。 */
.tsc-btn.primary {
  border-color: #7aa2f7;
  color: #7aa2f7;
  font-weight: 600;
  white-space: nowrap;
}
.tsc-btn.primary:hover {
  border-color: #7aa2f7;
  background: #3d6fb6;
  color: #fff;
}
.tsc-btn:focus-visible {
  outline: 2px solid #c0caf5;
  outline-offset: 2px;
}

/* 加载过渡遮罩：与终端同色薄遮罩盖住快照重绘的混乱过渡。
   低调——同背景纯色 + 细旋转 + 弱化文案，不做居中大渐变那种 AI 味；揭开前拦交互。 */
.term-loading {
  position: absolute;
  inset: 0;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  background-color: var(--term-cell-bg, var(--term-bg, #1a1b26));
  /* 终端语境前景：用 xterm THEME.foreground 同色（TerminalGrid 格头同款），别用 app 的 --ink(暗墨在亮纸)——
     那会在深色终端背景上几乎看不见。 */
  color: #c0caf5;
  border-radius: 10px;
}
.term-loading-spinner {
  width: 13px;
  height: 13px;
  border-radius: 50%;
  border: 1.5px solid currentColor;
  border-top-color: transparent;
  opacity: 0.55;
  animation: term-loading-spin 0.7s linear infinite;
}
.term-loading-text {
  font-size: 12px;
  letter-spacing: 0.02em;
  opacity: 0.55;
}
@keyframes term-loading-spin {
  to {
    transform: rotate(360deg);
  }
}
/* 揭开：~180ms 淡出（leave）。进入态瞬时（无 enter 过渡），避免重建时遮罩反向闪入。 */
.term-reveal-leave-active {
  transition: opacity 0.18s ease;
}
.term-reveal-leave-to {
  opacity: 0;
}
@media (prefers-reduced-motion: reduce) {
  .term-loading-spinner {
    animation: none;
  }
  .term-reveal-leave-active {
    transition: none;
  }
}
/* xterm 视口铺满容器（含内边距内区域）。 */
.term-host :deep(.xterm) {
  height: 100%;
}
.term-host :deep(.xterm-viewport) {
  background-color: transparent !important;
}
/* 上传瞬态状态条：浮终端右下角，终端语境深色卡片；多条竖排。
   容器 pointer-events:none 不挡终端交互（点终端区仍聚焦/输入）；失败条单独放开（要能点关闭）。 */
.term-uploads {
  position: absolute;
  right: 12px;
  bottom: 12px;
  z-index: 3;
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 6px;
  max-width: calc(100% - 24px);
  pointer-events: none;
}
.term-upload {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  max-width: 100%;
  padding: 5px 10px;
  border-radius: 8px;
  font-size: 12px;
  line-height: 1.4;
  color: #c0caf5;
  background: rgba(26, 27, 38, 0.92);
  border: 1px solid #2a2e44;
  box-shadow: 0 4px 14px rgba(0, 0, 0, 0.28);
}
.term-upload.failed {
  pointer-events: auto; /* 失败条要可点关闭，单独放开交互 */
  border-color: #5a3b44;
}
.tu-spin {
  width: 11px;
  height: 11px;
  flex: none;
  border-radius: 50%;
  border: 1.5px solid #7aa2f7;
  border-top-color: transparent;
  animation: tu-spin 0.7s linear infinite;
}
.tu-dot {
  width: 8px;
  height: 8px;
  flex: none;
  border-radius: 50%;
}
.tu-dot.done {
  background: #9ece6a;
}
.tu-dot.failed {
  background: #f7768e;
}
.tu-text {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.tu-close {
  flex: none;
  width: 16px;
  height: 16px;
  margin-left: 2px;
  padding: 0;
  border: none;
  background: transparent;
  color: #8a96b8;
  font-size: 14px;
  line-height: 1;
  border-radius: 4px;
  cursor: pointer;
}
.tu-close:hover {
  color: #f7768e;
  background: #ffffff14;
}
/* opencode 背景图诚实告知条：浮终端顶部一角，沿用终端 chrome 调色板（Tokyo Night），
   与上传条同款质感；可点关闭故 pointer-events 生效。 */
.term-bg-notice {
  position: absolute;
  top: 12px;
  left: 12px;
  right: 12px;
  z-index: 3;
  display: inline-flex;
  align-items: center;
  gap: 8px;
  max-width: calc(100% - 24px);
  padding: 6px 10px;
  border-radius: 8px;
  font-size: 12px;
  line-height: 1.45;
  color: #c0caf5;
  background: rgba(26, 27, 38, 0.92);
  border: 1px solid #2a2e44;
  box-shadow: 0 4px 14px rgba(0, 0, 0, 0.28);
}
.tbn-text {
  flex: 1;
  min-width: 0;
}
.tbn-close {
  flex: none;
  width: 16px;
  height: 16px;
  padding: 0;
  border: none;
  background: transparent;
  color: #8a96b8;
  font-size: 14px;
  line-height: 1;
  border-radius: 4px;
  cursor: pointer;
}
.tbn-close:hover {
  color: #c0caf5;
  background: #ffffff14;
}
@keyframes tu-spin {
  to {
    transform: rotate(360deg);
  }
}
@media (prefers-reduced-motion: reduce) {
  .tu-spin {
    animation: none;
  }
}
/* 双指 pinch 调字号浮显：复用上传状态条同款终端语境深色卡风格，浮终端中央。 */
.term-pinch-hud {
  position: absolute;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  z-index: 4;
  pointer-events: none;
  padding: 6px 12px;
  border-radius: 10px;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  color: #c0caf5;
  background: rgba(26, 27, 38, 0.92);
  border: 1px solid #2a2e44;
}
/* 到期只读锁条：底部居中细条，仅本条 pointer-events 生效——终端其余区域仍可只读查看 / 滚动。
   配色沿用终端浮层子系统调色板（#c0caf5/#2a2e44，与 term-upload/pinch-hud 一致，overlay 于暗色终端上可读）。 */
.term-lock-bar {
  position: absolute;
  left: 50%;
  bottom: 10px;
  transform: translateX(-50%);
  z-index: 5;
  display: inline-flex;
  align-items: center;
  gap: 10px;
  max-width: calc(100% - 24px);
  padding: 6px 8px 6px 14px;
  border-radius: 10px;
  font-size: 12.5px;
  line-height: 1.4;
  color: #c0caf5;
  background: rgba(26, 27, 38, 0.94);
  border: 1px solid #5a4a2a; /* 暖调边（锁定/需关注），区别于普通浮层的冷调边 */
  box-shadow: 0 4px 14px rgba(0, 0, 0, 0.3);
  pointer-events: auto;
}
.tl-text {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.tl-cta {
  flex: none;
  padding: 4px 12px;
  border-radius: 7px;
  font: inherit;
  font-size: 12px;
  color: #1a1b26;
  background: #e0af68; /* 终端调色板暖金：续费主行动 */
  border: none;
  cursor: pointer;
}
.tl-cta:hover {
  background: #edc07a;
}
/* ── 竖屏移动适配（≤680 与 useViewport / kite.css 断点一致）── */
@media (max-width: 680px) {
  /* WS-1 多榨几列：桌面 .term-host padding:8px 10px → 窄屏收窄。 */
  .term-host {
    padding: 4px 6px;
    /* WS-3 防误触：只读终端区禁原生选区 + 禁 iOS 长按 callout 菜单。复制走 OSC52（JS 写剪贴板，
       非原生选区，TerminalView initTerm registerOscHandler(52)），不受影响。 */
    user-select: none;
    -webkit-user-select: none;
    -webkit-touch-callout: none;
    /* 终端区触摸全由我们接管（单指滚动 useTermTouchGestures + 双指 pinch），浏览器手势一律
       屏蔽——旧注释「不设 touch-action:none 以保单指原生滚 scrollback」的前提已翻转：xterm6 根本不处理
       单指触摸（Gesture 死代码），「原生滚动」从未存在，留给浏览器只会变成整页平移。tap → click 合成
       不受 touch-action 影响，点终端聚焦/升草稿层照常。 */
    touch-action: none;
  }
  /* 已删旧「.xterm-viewport overflow-x:auto 横向滚动兜底」：xterm6 里 .xterm-viewport 是
     空 div 假滚动条（Chrome 实证 children=[]、scrollWidth==clientWidth），不再包裹内容、不可能横向溢出，
     该兜底自 xterm 5.5+ 起是死 CSS。宽内容根治仍靠 fit 上报真 cols 让远端 TUI 自折行。 */
}
</style>
