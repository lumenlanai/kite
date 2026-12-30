// 统一设置弹框的开合与 tab 定位。
// 收编前设置项散落四处：顶栏齿轮开「终端外观」（占了设置的位）、通知抽屉齿轮整页跳 /notify-settings、
// 头像菜单整页跳 /security、隐私与权利桌面根本无入口。收编后统一由本 store 驱动一个弹框。
//
// 为什么用 store 而非各调用点自持 ref：入口有五处（顶栏齿轮 / 通知抽屉齿轮 / 头像菜单 /
// 老路由深链），且都要能「开弹框并定位到某个 tab」。各自持 ref 就得逐个透传 tab，且通知抽屉那处还要跨组件。
import { defineStore } from 'pinia'
import { ref, shallowRef } from 'vue'
import { anchorOf, type DialogOrigin } from '../lib/dialogMotion'
import { pluginSettingsTab, settingsTabVisible } from '@lumenlanai/kite-web/surface'

// tab 键。顺序即左导航呈现顺序。
export type SettingsTab =
  | 'appearance'
  // 派活分档、守则：已搬到行动应用，只在下游插件带了内容时出现。
  | 'dispatchPolicy'
  | 'rules'
  | 'approval'
  | 'sayHi'
  | 'notify'
  | 'agents'
  // 应用：带界面的插件（顶栏、首页、设置入口与 /apps 共用一份管理视图）。
  | 'apps'
  // 插件：智能体能用的能力与说明（插件包、自建服务、自建说明），原「智能体接入」里的 MCP 服务、Skills 两个页签并到这里。
  | 'plugins'
  // 保险箱：存好的密钥与授权（云鸢自己保管时才有）。
  | 'vault'
  | 'connections'
  | 'memory'
  | 'security'
  | 'privacy'
  | 'about'

const TABS: SettingsTab[] = [
  'appearance',
  'dispatchPolicy',
  'rules',
  'approval',
  'sayHi',
  'notify',
  'apps',
  'plugins',
  'vault',
  'agents',
  'connections',
  'memory',
  'security',
  'privacy',
  'about',
]

export function isSettingsTab(v: unknown): v is SettingsTab {
  return typeof v === 'string' && (TABS as string[]).includes(v)
}

// compat: T-46 核心不再自带这两页；下游插件注册了就照旧显示，两个下游都不再注册后删除，退役版本见过渡台账。
export const DOWNSTREAM_TABS = ['dispatchPolicy', 'rules'] as const

/** 这一页有没有内容可显示。 */
export function settingsTabProvided(tab: SettingsTab): boolean {
  return !(DOWNSTREAM_TABS as readonly string[]).includes(tab) || !!pluginSettingsTab(tab)
}
const canOpen = (tab: SettingsTab) => settingsTabVisible(tab) && settingsTabProvided(tab)

export const useSettingsUiStore = defineStore('settingsUi', () => {
  // open = 用户想要它开着；present = 它还挂在页面上。关的时候 open 先翻 false，收回动画播完 present 才翻 false，
  // 两者之差就是「离场中」。App 用 present 决定挂不挂，弹框用 open 决定播进场还是离场。
  const open = ref(false)
  const present = ref(false)
  const activeTab = ref<SettingsTab>('appearance')
  // App.vue 正在承接带 settings 的一次性深链（可能要异步确认旧插件深链是不是应用）：期间页签里的深链读取先让路。
  let intentDepth = 0
  const intentPending = ref(false)
  function beginSettingsIntent() { intentDepth++; intentPending.value = true }
  function endSettingsIntent() { intentDepth = Math.max(0, intentDepth - 1); intentPending.value = intentDepth > 0 }
  // 弹框从哪长出来、关掉后焦点回到哪：由触发它的按钮决定；没有按钮的入口（深链等）为空 = 屏幕中央。
  const origin = ref<DialogOrigin | null>(null)
  const trigger = shallowRef<HTMLElement | null>(null)

  // 开弹框；带 tab 则定位过去，不带则沿用上次停留的 tab（连续开合不跳回第一个，符合「回到我刚才在看的」直觉）。
  // from = 触发它的元素或点击事件（必须在事件处理同步段里传，见 anchorOf）。
  function openAt(tab?: SettingsTab, from?: Element | Event | null) {
    // 这个版本没有的分页（如团队版的「通知外发」）：任何入口都定位不过去，沿用当前分页。
    if (tab && canOpen(tab)) activeTab.value = tab
    // 已经开着时再被深链 / 别处唤起：只换 tab，不重算锚点，免得面板上的缩放原点跟着跳。
    if (!open.value) {
      const a = anchorOf(from)
      origin.value = a.origin
      trigger.value = a.el
    }
    open.value = true
    present.value = true
  }
  function close() {
    open.value = false
  }
  // 收回动画播完（弹框 emit closed）后摘掉。期间若又被打开，open 已是 true，什么都不做。
  function settle() {
    if (!open.value) present.value = false
  }
  function switchTab(tab: SettingsTab) {
    if (canOpen(tab)) activeTab.value = tab
  }

  return { open, present, activeTab, intentPending, beginSettingsIntent, endSettingsIntent, origin, trigger, openAt, close, settle, switchTab }
})
