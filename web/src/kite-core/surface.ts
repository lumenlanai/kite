import type { Component } from 'vue'
import { isSettingsTab } from '../stores/settingsUi'
import type { KitePlugin } from './plugin'

// 插件对核心界面上固定位置的改写。插槽名只在这里定义；组件用 SURFACE 里的常量，不裸写字符串。
export const SURFACE = {
  noMachine: 'composer.noMachine',
  entryFocus: 'settings.appearance.entryFocus',
  notifyCategory: 'notify.extraCategory',
  analytics: 'analytics',
  dsrCopy: 'dsr.copy',
  // 全站弹层：创作台与控制台共用的那一组里，版本自己的弹框（App.vue）。
  rootDialogs: 'app.rootDialogs',
  // 控制台外壳（layouts/ConsoleShell.vue）里的固定位置：顶栏下的提示带、引导之后。
  shellBanner: 'shell.banner',
  shellAfterOnboarding: 'shell.afterOnboarding',
  // 操作密码框之后（App.vue）：除登录门页外各外壳都有，手机上也有。
  shellAfterOpPassword: 'shell.afterOpPassword',
  // 应用根上的深链等待提示，仅供原生应用嵌入时使用。
  appNotice: 'app.notice',
  // 顶栏右侧的会员 / 授权入口。
  topbarBadge: 'topbar.badge',
  // 控制台底部的站点页脚。
  siteFooter: 'shell.siteFooter',
  // 首次登录的两道选择（默认模式、使用方式）。
  firstRunGates: 'shell.firstRunGates',
  // 头像菜单的「个人主页」：copy 的 '*' 项给文案键与站内去向（action 是路径）；没人注册就去账号服务的个人主页。
  profileEntry: 'userMenu.profile',
  // 知识页的记忆：换成这个组件；copy.title 给页面标题。
  memoryHub: 'knowledge.memoryHub',
  // 知识页的文档页签、设置里「已连接的应用」与「隐私」顶部的邮件图片：版本给组件，没人给就不出东西。
  knowledgeDocs: 'knowledge.docs',
  settingsConnections: 'settings.connections',
  mailImages: 'settings.mailImages',
  // 顶栏的「创作 | 开发」切换与流量面板、行动页底部的流量条、全站弹层里的密钥粘贴框、设置「关于」页末尾的运营开关：版本给组件，没人给就不出东西。
  modeSwitch: 'topbar.modeSwitch',
  topbarActivity: 'topbar.activity',
  trafficPanel: 'topbar.trafficPanel',
  trafficMeter: 'actions.trafficMeter',
  secretRequestDialog: 'routeDialogs.secret',
  // compat: T-47 云版把运营开关移到自己的管理页后删除这个插槽，退役版本见过渡台账。
  opsSwitch: 'settings.opsSwitch',
  notifyAuthority: 'notify.authority',
  platformAnnouncements: 'notify.platformAnnouncements',
  secretRequests: 'secrets.requests',
  attach: 'attach',
  agentKeySupport: 'agentKey.support',
  // DeepSeek 密钥的填写 / 更换（机器设置等处的弹框，与「等你决定」填写卡里的表单）：版本给组件就用它，没人给就用核心自带的输入框。
  agentKeyFill: 'agentKey.fill',
  // 设置 →「智能体接入」里的「生态应用接入」一节：开源部署接不上，个人版收起；没人注册就照常显示。
  agentAccessEco: 'settings.agents.eco',
} as const
export type SurfaceSlot = (typeof SURFACE)[keyof typeof SURFACE]

/** 同 id 替换核心设置分页的内容；id 必须是核心已有的分页。 */
export interface SettingsTab {
  id: string
  component: Component
}

export interface SurfaceRegistration {
  /** 这个位置不出现。 */
  category?: string
  hidden?: true
  /** 换成这个组件。 */
  component?: Component
  /** 按码换文案（dsr.copy、个人主页、记忆页标题）；action 为 null 表示不出对应的操作按钮。条目可以是函数：每次取用时现算（按当前身份给不同的按钮）。 */
  copy?: Record<string, SurfaceCopy | (() => SurfaceCopy)>
}

export interface SurfaceCopy {
  key: string
  action: null | string
  /** 文案里 {name} 占位的取值。 */
  vars?: Record<string, string>
  /** 点了这个 action 按钮要去的地址（只有插件自己知道去哪）；由调用方跳转。 */
  target?: () => Promise<string>
  /** 点了不跳页，而是打开插件自己的东西（例如弹框）；有它就不看 action。 */
  open?: () => void
}

/** 插件收起的入口（不出现，也不做成灰色）。 */
export interface PluginHidden {
  /** 不存在的页面（按地址第一段）。 */
  routes?: readonly string[]
  settingsTabs?: readonly string[]
  topbar?: readonly string[]
  userMenu?: readonly string[]
  /** 机器菜单只留这几项；不写就是原样。 */
  machineMenuKeep?: readonly string[]
}

type Surfaces = Partial<Record<SurfaceSlot, SurfaceRegistration>>

let surfaces: Surfaces = {}
let tabs = new Map<string, Component>()
let hidden: PluginHidden = {}

/**
 * 装配插件带来的插槽与设置分页。每次调用整表替换，不跨次累加；重复检查只在这一次传入的 plugins 之内。
 * 同一插槽两个插件注册、同 id 分页两个插件注册、分页 id 不是核心已有分页、两个插件都给了隐藏表，都当场抛错（校验通过才替换，抛错时旧表原样不动）。
 */
export function installPluginSurfaces(plugins: readonly KitePlugin[]): void {
  const nextSurfaces: Surfaces = {}
  const nextTabs = new Map<string, Component>()
  let nextHidden: PluginHidden | undefined
  for (const plugin of plugins) {
    if (plugin.hidden) {
      if (nextHidden) throw new Error('Duplicate Kite plugin hook: hidden')
      nextHidden = plugin.hidden
    }
    for (const [slot, reg] of Object.entries(plugin.surfaces ?? {}) as [SurfaceSlot, SurfaceRegistration][]) {
      if (nextSurfaces[slot]) throw new Error(`Duplicate Kite surface slot: ${slot}`)
      nextSurfaces[slot] = reg
    }
    for (const tab of plugin.settingsTabs ?? []) {
      if (!isSettingsTab(tab.id)) throw new Error(`Unknown Kite settings tab: ${tab.id}`)
      if (nextTabs.has(tab.id)) throw new Error(`Duplicate Kite settings tab: ${tab.id}`)
      nextTabs.set(tab.id, tab.component)
    }
  }
  surfaces = nextSurfaces
  tabs = nextTabs
  hidden = nextHidden ?? {}
}

/** 没有插件注册的位置照常出现。 */
export function surfaceVisible(slot: SurfaceSlot): boolean {
  return !surfaces[slot]?.hidden
}

/** 插件换上的组件；不给兜底时，没人注册就返回 undefined（调用方 v-if 不渲染）。 */
export function surfaceComponent(slot: SurfaceSlot): Component | undefined
export function surfaceComponent(slot: SurfaceSlot, fallback: Component): Component
export function surfaceComponent(slot: SurfaceSlot, fallback?: Component): Component | undefined {
  return surfaces[slot]?.component ?? fallback
}

/** 按码查插件给的文案覆盖；码不在表里时，调用方允许（fallback）才用 '*' 兜底项；没人注册返回 undefined（调用方照旧）。 */
export function surfaceCopy(slot: SurfaceSlot, code: string, fallback = false): SurfaceCopy | undefined {
  const copy = surfaces[slot]?.copy
  const hit = copy?.[code] ?? (fallback ? copy?.['*'] : undefined)
  return typeof hit === 'function' ? hit() : hit
}

export function extraNotifyCategory(): { id: string; hidden: boolean } | undefined {
  const item = surfaces[SURFACE.notifyCategory]
  return item?.category ? { id: item.category, hidden: !!item.hidden } : undefined
}

export function pluginSettingsTab(id: string): Component | undefined {
  return tabs.get(id)
}

function firstSegment(path: string): string {
  const clean = path.split(/[?#]/)[0] ?? ''
  return clean.replace(/^\/+/, '').split('/')[0] ?? ''
}

/** 这个地址在当前版本里有没有这一页（按第一段）。 */
export function routeVisible(path: string): boolean {
  return !hidden.routes?.includes(firstSegment(path))
}

export function settingsTabVisible(id: string): boolean {
  return !hidden.settingsTabs?.includes(id)
}

export function topbarEntryVisible(name: string): boolean {
  return !hidden.topbar?.includes(name)
}

export function userMenuVisible(name: string): boolean {
  return !hidden.userMenu?.includes(name)
}

/** 机器菜单是不是只留几项。 */
export function machineMenuRestricted(): boolean {
  return !!hidden.machineMenuKeep
}

export function machineMenuVisible(item: string): boolean {
  return !hidden.machineMenuKeep || hidden.machineMenuKeep.includes(item)
}
