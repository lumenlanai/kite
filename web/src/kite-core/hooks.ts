import type { CenterNotification } from '../api/notifyCenter'
import type { Pinia } from 'pinia'
import type { AsyncComponentLoader, Component, Ref } from 'vue'
import type { PlanItem, ProjectAcceptance, ProjectMilestone, ProjectsState, ProjectSummary } from '../api/projectTypes'
import type { Cleanup, CleanupMode, StorageFile, StorageFilePage, StorageSelection } from '../api/storageTypes'
import type { ConvItem, ConvSupport, DecisionAccessEnrollCode, DecisionSecret, DecisionView } from '../wire/events'
import type { MessageKey } from '../i18n/messages'
import type { Machine, Session } from '../wire/view'
import type { KitePlugin } from './plugin'

// 插件给核心的行为挂点：用量闸、应用启动时要挂的同步、终端阶段观察、顶栏导航、分享对象、记忆整理、开会话失败的话与去处、开发预览数据、
// 决定卡与行动文件页里的存储、外壳、埋点、项目，实时连接上版本自己的帧、运营确认、密钥请求、流量面板、发布，以及几项按名字开关的行为差异。
// 没有插件提供时核心照常运行（不锁、不同步、不上报、导航与菜单原样；存储与项目读不到，与服务端不认这些接口时一样；
// 没有运营确认与密钥请求的卡，没有流量面板与发布）。

/** 一次操作受限时，插件可使用 relay 返回的原因与当前名额。 */
export interface OperationLimit {
  reason: string
  status?: string
  maxMachines?: number
  currentMachines?: number
  message?: string
}

/** 账号流程中由插件解释的拒绝原因、授权范围和上手引导步骤。 */
export interface AccountOptions {
  errorKeys?: Record<string, MessageKey>
  actionStartErrors?: Record<string, MessageKey>
  targetRejections?: Record<string, MessageKey>
  blockerScopes?: Record<string, MessageKey>
  scopes?: readonly string[]
  enrollUnavailable?: DecisionAccessEnrollCode
  onboardingStep?: { key: string; required: boolean; goto: string }
}

export interface UsageGate {
  readonly stateFrame?: string
  readonly isLocked: boolean
  readonly trafficBlocked: boolean
  refetch(): Promise<void>
  resolveBlock?(): void
  nextStep?(code?: string): string
  lockHint?(where: 'input' | 'start' | 'enroll'): string
  isPersistent?(code: string): boolean
  clearAfterRefresh?(code: string): boolean
  handleSessionError?(code: string, message: string): boolean
  explainLimit?(limit: OperationLimit): string
  presentLimit?(limit: OperationLimit): void
  readonly menuEntry?: { label: string; testId: string }
  openDialog?(name: string): boolean
}

// compat: T-48 下游改用云电脑应用后删除这组云电脑接口，退役版本见过渡台账。
/** 界面用插件提供的参数画确认卡，用户确认后继续原操作。 */
export interface ContainerConfirmation {
  props: Record<string, unknown>
  confirm(): Promise<void>
}
export interface ContainerApprovalHook {
  card: Component
  mockBeforeStart?(channel: string): { status: number; data: Record<string, unknown> } | undefined
  preview(channel: 'platform' | 'byok'): Promise<ContainerConfirmation | null>
  fromError(code: string, extra: Record<string, unknown>): ContainerConfirmation | null
  hint(): string
  messageKey(code: string): MessageKey | undefined
}

/** App.vue 交给插件 setup 的上下文。 */
export interface KiteAppContext {
  /** 当前账号的「使用方式」流程是否在跑（已登录或开发预览）。 */
  uiModeActive: Readonly<Ref<boolean>>
}

/** 终端阶段：开会话请求已发出、就绪、首帧输出、人工输入（只记产品事实，不含内容）。 */
export interface TerminalObserver {
  startAttempt(machineId: string, attemptId: string): void
  ready(sessionId: string): void
  frame(sessionId: string | null): void
  humanInput(sessionId: string | null): void
}

/** 顶栏导航的一格。 */
export interface TopNavItem {
  to: string
  label: string
  /** 这些路径前缀下都算「在这一格」（并入的旧页面仍高亮所属格）。 */
  match: string[]
  testid: string
  tour?: string
  badge?: { text: string; testid: string }
}

/** 顶栏导航的改写：在核心那一份上过滤、改名、追加；key 变了顶栏重新量宽（在 computed 里调用，可读响应式状态）。 */
export interface TopNavHook {
  items(base: TopNavItem[]): TopNavItem[]
  key(): string
  /** 顶栏挂上、且已登录时调一次（去问那几格出不出现）。 */
  mounted?(): void
}

/** 分享机器时可选的对象。 */
export interface ShareMember {
  memberId: string
  displayName: string
  avatarUrl: string
}

/** 分享机器改为在名单里选人、立即生效（不填手机号、不发邀请链接）。 */
export interface ShareRosterHook {
  /** 可选的人（不含自己）。 */
  load(): Promise<ShareMember[]>
  share(machineId: string, memberId: string, dirs: string[]): Promise<void>
  /** 分享失败时给用户看的那句话。 */
  errorText(error: unknown): string
}

/** 记忆整理固定在某台机器上、用固定的智能体跑（被挡住的原因由服务端按码给）。 */
export interface MemoryGovernHook {
  agent: string
  machine(machines: readonly Machine[]): Machine | null
  /** 被模型配置挡住时，本人能不能直接去改。 */
  canManageModels(): boolean
  /** 那台机器停着时先把它开起来（上线由核心等）。 */
  startMachine(machineId: string): Promise<void>
}

/** 去处按钮：按钮上的字与要去的站内地址。 */
export interface StartFailureGo {
  label: string
  to: string
}

/** 新建会话没开成、或开成了但档位回落时，版本自己的那句话与去处（管理员在同一条浮层上多一个按钮）。 */
export interface StartFailureHook {
  /** 这个码的话；不归版本管时返回空串（核心照旧按通用文案说）。 */
  text(code: string | undefined): string
  /** 本人能直接去处理时的去处；没有返回 null（只给文字）。 */
  action(code: string | undefined): StartFailureGo | null
  /** 档位回落：会话照常打开，说一句实际用了哪个模型，以及本人能去调整时的去处。 */
  tierFallback(model: string): { text: string; action: StartFailureGo | null }
}

/** 开发预览（mock）里版本自己的演示数据。 */
export interface MockData {
  /** 设备与会话整份换掉（running：顶栏「在跑」的数）。 */
  fleet?(): { machines: Machine[]; sessions: Session[]; running: number }
  chat?(sessionId: string): { items: ConvItem[]; patches: Record<string, { path: string; patch: string }>; support: ConvSupport } | null
  /** 版本自己的演示待决卡（并进「等你决定」的牌堆）。 */
  decisions?(): DecisionView[]
  /** 列收件箱时重取，保持演示卡的有效期及最新状态。 */
  inboxCards?(): DecisionView[]
  noticeExamples?: {
    history: Pick<CenterNotification, 'product' | 'category' | 'type' | 'title' | 'body' | 'deepLink'>
    target: { title: string; category: CenterNotification['category']; type: string; kind: string }
  }
}
export interface MockHooks {
  /** false：不喂个人版的演示行动、待决项与归档。 */
  personalFeed?: false
  /** 演示数据只在开发预览里按需加载，不进生产包。 */
  load?: () => Promise<MockData>
}

/** 智能体发起的文件清理卡背后的存储接口（确认、不同意、重读这张票），以及失败时给人看的话。 */
export interface StorageCleanupApi {
  confirm(id: string, req: { idempotencyKey: string; acknowledgeReferences: boolean; mode: CleanupMode }): Promise<Cleanup>
  reject(id: string): Promise<Cleanup>
  get(id: string): Promise<Cleanup>
  /** 失败的码；不是存储接口的失败按 network。 */
  errorCode(error: unknown): string
  errorText(code: string): string
}

/** 「等你决定」里只由版本自己发起的两种卡：卡面正文与清理卡的接口。没人提供时这两种卡不出现。 */
export interface DecisionsHook {
  bodies?: Partial<Record<'create_confirm' | 'storage_cleanup', Component>>
  extraCards?: Record<string, { matches(d: Partial<DecisionView>): boolean; component: Component }>
  storageCleanup?: StorageCleanupApi
  /**
   * 整理「等你决定」的牌堆：弹框打开时调用一次，返回的函数收到筛选后的卡、给出要放进牌堆的卡（可以几张收成一张，也可以换次序）。
   * 只影响牌堆和「第几张，共几张」，等你决定的件数不变。inScope 判断一张卡在不在当前筛选里。没人提供时原样显示。
   */
  useDeck?(): (cards: DecisionView[], inScope: (d: DecisionView) => boolean) => DecisionView[]
}

/** 行动文件页的删除流程（预览 → 确认 → 结果）：对话框与结果条读它的状态。 */
export interface CleanupFlow {
  readonly error: string
  readonly preview: unknown
  open(req: { items: StorageSelection[]; mode?: CleanupMode }): Promise<void>
  retry(): Promise<void>
  cancel(): void
}

/** 行动文件页里的存储：最近删除、恢复、删除流程与它的对话框、结果条。 */
export interface ActionFilesHook {
  listTrash(q: { actionId: string; after?: string }): Promise<StorageFilePage>
  restore(item: StorageFile, idempotencyKey: string): Promise<void>
  errorText(error: unknown): string
  isCancelled(error: unknown): boolean
  useCleanup(onDone: () => void): CleanupFlow
  Dialog: Component
  Result: Component
  /**
   * 「腾出空间」框（版本自己提供，没有就不出现入口）：按占用从大到小列出这个会话的档案文件，选完走清理预览与确认。
   * props：taskId、codename、usage（档案用量，可缺省）；关闭时 emit close，清理确认完成时 emit done。
   */
  FreeUp?: Component
}

/** 插件弹框接受的旧链接与通知。各入口都用同一个弹框名。 */
export interface DialogLink {
  name: string
  legacyPath: string
  matchesNotice(type: string, category?: string): boolean
}

/**
 * 带着明确目的的地址：name 是路由名，query 里每个参数都要出现且非空，值是要求的开头（空串 = 不限）。
 * 例：{ name: 'orders', query: { pay: 'od_' } } 保留 /orders?pay=od_1，不保留 /orders。
 * 参数处理后可以抹掉，同一路径上仍算这次访问；参数由页面自己处理。
 */
export interface MobileLink {
  name: string
  query: Readonly<Record<string, string>>
}

/** 版本自己的外壳：创作台（按需加载）、窄屏的手机应用下载页。没有手机应用页时窄屏照样是控制台。 */
export interface ShellsHook {
  dialogLinks?: readonly DialogLink[]
  /** 窄屏始终由云鸢渲染的页面（路由名）。 */
  mobileRoutes?: readonly string[]
  /** 窄屏只在带着这些查询参数打开时才由云鸢渲染的页面。 */
  mobileLinks?: readonly MobileLink[]
  creator?: AsyncComponentLoader
  zhaoye?: Component
}

/** 埋点：页面浏览与被付费拦下。没人提供时不上报。 */
export interface AnalyticsHook {
  shouldTrack(to: { path: string }, from: { path: string; matched: readonly unknown[] }): boolean
  pageView(page: string): void
  paywallHit(feature: string): void
}

/** 行动页要读的项目（项目管理应用进度、验收应用验收）与重新连接。 */
export interface ProjectsHook {
  list(): Promise<{ state: ProjectsState; projects: ProjectSummary[] }>
  milestones(id: string): Promise<{ state: ProjectsState; milestones: ProjectMilestone[] }>
  plan(id: string, milestoneId: string): Promise<{ state: ProjectsState; items: PlanItem[] }>
  acceptance(id: string, milestoneId: string): Promise<ProjectAcceptance>
  reconnect(appId: string): Promise<{ state: string }>
}

/**
 * 版本插件能接手的实时帧：核心不处理这几种（载荷没有会话号，交给会话流也是原样丢掉）。
 * 其余帧（会话正文、轮次、会话结束……）的分派权都在核心，插件登记名单外的帧当场抛错。
 */
const PLUGIN_FRAMES = ['server.state', 'secret.requests.changed', 'release.updated']

/** 实时连接上版本自己的帧，以及连上时要做的事。多个插件按帧类型合并，帧类型只能取 PLUGIN_FRAMES。 */
export interface RealtimeHook {
  frames?: Record<string, (payload: unknown, pinia: Pinia) => void>
  /** 每次（重）连上；reconnect：这不是这一页第一次连上。 */
  onOpen?(ctx: { reconnect: boolean; pinia: Pinia }): void
  /** 开发预览开局（没有真连接）。 */
  onMockOpen?(pinia: Pinia): void
}

/** 账号运营发来、要本人确认的事：头像菜单里的入口，「等你决定」里的卡。在 computed 里调用，可读响应式状态。 */
export interface OpsDeskHook {
  eligible(): boolean
  cards(): DecisionView[]
  /** 卡上的「去确认」。 */
  go(requestId: string): void
  /** 头像菜单的入口。 */
  openControl(): void
}

/** 智能体请你粘贴的密钥：牌堆里的卡与推送深链打开同一个粘贴框。 */
export interface SecretsHook {
  /** 粘贴框开着。 */
  answering(): boolean
  openRequest(target: { id: string; kind: DecisionSecret['kind']; name: string; usesSaved?: boolean }, opts?: { fromDeck?: boolean }): void
  /** 'handled'：这一项已经处理过或已不在。 */
  openRequestById(id: string): Promise<'opened' | 'handled'>
}

/** 服务器详情里的「共享」：团队版提供授权弹框（成员搜索 + 分页），核心只在管理者看团队 / 组织服务器时挂出入口。 */
export interface ServerShareHook {
  /** 弹框组件：收 server（SSHServerView），关闭时发 close。 */
  Dialog: Component
}

/** 接入发布的产品数（null = 还没问过）；授权页按它决定能不能授予发布的权限。 */
export interface ReleasesHook {
  available(): number | null
  probe(): Promise<void>
}

/** 按名字开关的行为差异；名字说的是行为本身。 */
export type KiteCap =
  // 窄屏照样是控制台，不转到手机应用下载页。
  | 'narrowKeepsConsole'
  // 知识页只有记忆一页（没有分页条与说明，页面贴边）。
  | 'knowledgeMemoryOnly'
  // 记忆设置里「由谁来整理」是固定说明，不按机器选。
  | 'memoryTeamCard'
  // 添加电脑直接给带一次性接入码的命令，不经账号授权页。
  | 'enrollByCode'

const openGate: UsageGate = {
  isLocked: false,
  trafficBlocked: false,
  async refetch() {},
}
const silentObserver: TerminalObserver = { startAttempt() {}, ready() {}, frame() {}, humanInput() {} }
// 没有项目：每次读都失败，读方按「读不到」显示（与服务端不认这些接口时一样）。
const unreadable = () => Promise.reject(new Error('projects unavailable'))
const noProjects: ProjectsHook = { list: unreadable, milestones: unreadable, plan: unreadable, acceptance: unreadable, reconnect: unreadable }

type SingleHooks = Pick<KitePlugin, 'serverShare' | 'accountOptions' | 'containerApproval' | 'usage' | 'terminalObserver' | 'topNav' | 'shareRoster' | 'memoryGovern' | 'startFailure' | 'mock' | 'decisions' | 'actionFiles' | 'shells' | 'analytics' | 'projects' | 'opsDesk' | 'secrets' | 'releases'>
const SINGLE = ['serverShare', 'accountOptions', 'containerApproval', 'usage', 'terminalObserver', 'topNav', 'shareRoster', 'memoryGovern', 'startFailure', 'mock', 'decisions', 'actionFiles', 'shells', 'analytics', 'projects', 'opsDesk', 'secrets', 'releases'] as const

let single: SingleHooks = {}
let setups: ((ctx: KiteAppContext) => void)[] = []
let realtime: RealtimeHook[] = []
let frames = new Map<string, (payload: unknown, pinia: Pinia) => void>()
let caps = new Set<KiteCap>()
let mockData: MockData = {}

/**
 * 装配插件的行为挂点。每次调用整表替换；除 setup、realtime 与 caps 外，每个挂点只能有一个插件提供，重复当场抛错（抛错时旧表不动）。
 * realtime 按插件顺序合并，帧类型不在 PLUGIN_FRAMES 里、或同一帧类型两个插件给，都当场抛错；caps 取各插件的并集。
 */
export function installPluginHooks(plugins: readonly KitePlugin[]): void {
  const nextSingle: SingleHooks = {}
  const nextSetups: typeof setups = []
  const nextRealtime: RealtimeHook[] = []
  const nextFrames: typeof frames = new Map()
  const nextCaps = new Set<KiteCap>()
  for (const plugin of plugins) {
    for (const name of SINGLE) {
      if (!plugin[name]) continue
      if (nextSingle[name]) throw new Error(`Duplicate Kite plugin hook: ${name}`)
      ;(nextSingle as Record<string, unknown>)[name] = plugin[name]
    }
    if (plugin.setup) nextSetups.push(plugin.setup)
    if (plugin.realtime) {
      nextRealtime.push(plugin.realtime)
      for (const [type, fn] of Object.entries(plugin.realtime.frames ?? {})) {
        if (!PLUGIN_FRAMES.includes(type)) throw new Error(`Kite realtime frame not open to plugins: ${type}`)
        if (nextFrames.has(type)) throw new Error(`Duplicate Kite realtime frame: ${type}`)
        nextFrames.set(type, fn)
      }
    }
    for (const [cap, on] of Object.entries(plugin.caps ?? {}) as [KiteCap, true | undefined][]) if (on) nextCaps.add(cap)
  }
  single = nextSingle
  setups = nextSetups
  realtime = nextRealtime
  frames = nextFrames
  caps = nextCaps
  mockData = {}
}

/** 当前的用量闸；pinia 不传时用活动的那一个。 */
export function useUsageGate(pinia?: Pinia): UsageGate {
  return single.usage ? single.usage(pinia) : openGate
}

/** 由 App.vue 在自己的 setup 里按插件顺序调用一次。 */
export function runPluginSetups(ctx: KiteAppContext): void {
  for (const fn of setups) fn(ctx)
}

export function terminalObserver(): TerminalObserver {
  return single.terminalObserver ?? silentObserver
}

export function kiteCap(name: KiteCap): boolean {
  return caps.has(name)
}

export function topNavHook(): TopNavHook | undefined {
  return single.topNav
}

export function shareRosterHook(): ShareRosterHook | undefined {
  return single.shareRoster
}

export function memoryGovernHook(): MemoryGovernHook | undefined {
  return single.memoryGovern
}

export function startFailureHook(): StartFailureHook | undefined {
  return single.startFailure
}

export function accountOptions(): AccountOptions {
  return single.accountOptions ?? {}
}

export function containerApprovalHook(): ContainerApprovalHook | undefined {
  return single.containerApproval
}

export function decisionsHook(): DecisionsHook {
  return single.decisions ?? {}
}

export function actionFilesHook(): ActionFilesHook | undefined {
  return single.actionFiles
}

export function shellsHook(): ShellsHook {
  return single.shells ?? {}
}

export function analyticsHook(): AnalyticsHook | undefined {
  return single.analytics
}

export function projectsHook(): ProjectsHook {
  return single.projects ?? noProjects
}

/** 版本自己处理的帧；核心只在自己不认这一帧类型时来问。 */
export function realtimeFrame(type: string): ((payload: unknown, pinia: Pinia) => void) | undefined {
  return frames.get(type)
}

export function realtimeOpen(ctx: { reconnect: boolean; pinia: Pinia }): void {
  for (const r of realtime) r.onOpen?.(ctx)
}

export function realtimeMockOpen(pinia: Pinia): void {
  for (const r of realtime) r.onMockOpen?.(pinia)
}

export function opsDeskHook(): OpsDeskHook | undefined {
  return single.opsDesk
}

export function serverShareHook(): ServerShareHook | undefined {
  return single.serverShare
}

export function secretsHook(): SecretsHook | undefined {
  return single.secrets
}


export function releasesHook(): ReleasesHook | undefined {
  return single.releases
}

/** 开发预览里要不要喂个人版的演示行动、待决项与归档。 */
export function mockPersonalFeed(): boolean {
  return single.mock?.personalFeed !== false
}

/** 开发预览开局时调一次：把版本的演示数据取回来，之后 pluginMockData() 同步可读。 */
export async function loadPluginMock(): Promise<void> {
  mockData = (await single.mock?.load?.()) ?? {}
}

export function pluginMockData(): MockData {
  return mockData
}
