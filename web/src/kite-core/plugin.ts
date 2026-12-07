import type { Pinia } from 'pinia'
import type { NavigationGuardWithThis, RouteMeta, RouteRecordRaw, RouteRecordSingleView } from 'vue-router'
import type { AccountOptions, ActionFilesHook, AnalyticsHook, ContainerApprovalHook, DecisionsHook, KiteAppContext, KiteCap, MemoryGovernHook, MockHooks, OpsDeskHook, ProjectsHook, RealtimeHook, ReleasesHook, SecretsHook, ServerShareHook, ShareRosterHook, ShellsHook, StartFailureHook, TerminalObserver, TopNavHook, UsageGate } from './hooks'
import type { PluginHidden, SettingsTab, SurfaceRegistration, SurfaceSlot } from './surface'
import type { Locale } from '../i18n'

export type RouteKind = 'page' | 'redirect' | 'dialog'

export type RouteEntry =
  // 顶栏（components/Topbar.vue）里有这个入口。
  | { via: 'nav' }
  // 站内别处有跳转或链接指向它（测试在 src 里核对字面量）。
  | { via: 'link' }
  // 只会从站外 / 协议进入（回调、深链、邮件外链），写明是哪一种。
  | { via: 'external'; why: string }

export interface RouteRow {
  /** 路由 name；没有 name 的重定向路由用 path。 */
  key: string
  kind: RouteKind
  entry?: RouteEntry
  /** 补充说明（窄屏页、条件重定向等）。 */
  note?: string
}

export interface KitePlugin {
  id: string
  /** 版本自己的文案词条，建应用时并入总表。 */
  messages?: Record<Locale, Record<string, string>>
  /** 版本自己的页面，插在核心路由之后、兜底之前；地址与核心或别的插件重复、页面没有名字都当场抛错。 */
  routes?: RouteRecordRaw[]
  registry?: RouteRow[]
  /** 同 id 替换核心设置分页的内容。 */
  settingsTabs?: SettingsTab[]
  /** 对核心界面固定位置的改写（隐藏 / 换组件 / 换文案）。 */
  surfaces?: Partial<Record<SurfaceSlot, SurfaceRegistration>>
  /** 用量闸（到期锁操控、流量用尽、会员中心入口）；最多一个插件提供，没人提供时不锁。 */
  accountOptions?: AccountOptions
  usage?: (pinia?: Pinia) => UsageGate
  /** 在 App.vue 的 setup 里按插件顺序调用一次：版本自己的启动同步（可在里面挂 watch / onMounted）。 */
  setup?: (ctx: KiteAppContext) => void
  /** 终端阶段观察者；最多一个插件提供，没人提供时不记。 */
  terminalObserver?: TerminalObserver
  /** 不出现的页面、设置分页、顶栏入口、头像菜单项，以及机器菜单只留的几项。 */
  hidden?: PluginHidden
  /** 同名核心路由换成这个页面；名字不在核心路由表里当场抛错。 */
  routeComponents?: Record<string, RouteRecordSingleView['component']>
  /** 同名核心路由补上这些路由信息（外壳、公开）；名字不在核心路由表里当场抛错。 */
  routeMeta?: Record<string, RouteMeta>
  /** 装在「设置意图落地」之后、登录守卫之前，按插件顺序。 */
  guards?: NavigationGuardWithThis<undefined>[]
  /** 实时连接上版本自己的帧与连上时要做的事；多个插件按帧类型合并，同一帧类型重复当场抛错。 */
  realtime?: RealtimeHook
  /** 以下各挂点最多一个插件提供。 */
  topNav?: TopNavHook
  shareRoster?: ShareRosterHook
  memoryGovern?: MemoryGovernHook
  startFailure?: StartFailureHook
  mock?: MockHooks
  containerApproval?: ContainerApprovalHook
  decisions?: DecisionsHook
  actionFiles?: ActionFilesHook
  shells?: ShellsHook
  analytics?: AnalyticsHook
  projects?: ProjectsHook
  opsDesk?: OpsDeskHook
  secrets?: SecretsHook
  releases?: ReleasesHook
  serverShare?: ServerShareHook
  caps?: Partial<Record<KiteCap, true>>
}
