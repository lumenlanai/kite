// 「在当前页弹框」的开合（弹框规范，用户 2026-10-05 定）。
//
// 规范：没有导航入口、靠路由跳过去处理一件事的页面，一律改为在当前页弹框——用户正在看的那一页
// （布局、筛选、滚动位置）原样留在弹框后面，关掉弹框就回到原处。
//
// 两条入口，落到同一个 store：
//   ① 站内点击（侧栏入口 / 顶栏 / 通知抽屉）：直接调 open()，不发生任何导航，原页面一丝不动；
//   ② 旧地址 / 深链 / 外部通知（/waiting、/shares…）：路由把它改写成「当前页 + ?dialog=<名>」，
//      App.vue 承接后开弹框并抹掉 query（同 ?settings=<tab> 的既有范式，见 router/index.ts）。
import { defineStore } from 'pinia'
import { ref } from 'vue'

export type RouteDialog = 'waiting' | 'shares'

const DIALOGS: RouteDialog[] = ['waiting', 'shares']

export function isRouteDialog(v: unknown): v is RouteDialog {
  return typeof v === 'string' && (DIALOGS as string[]).includes(v)
}

/** 弹框打开时要定位到的那一项（「等你决定」里的某张待决卡 / 某个停下来等你的会话）。 */
export interface DialogFocus {
  decision?: string
  session?: string
  /** 想请你看一眼的页面（调试页请求）。 */
  view?: string
  /** 只列这条行动的（行动概览里「你的工位」等入口带着行动编号打开）；看全部时不带。 */
  task?: string
}

/** 深链里的定位串：decision:<id> / session:<id>。认不出的一律当没有，不报错。 */
export function parseDialogFocus(v: unknown): DialogFocus {
  if (typeof v !== 'string') return {}
  const i = v.indexOf(':')
  if (i <= 0) return {}
  const kind = v.slice(0, i)
  const id = v.slice(i + 1)
  if (!id) return {}
  if (kind === 'decision') return { decision: id }
  if (kind === 'session') return { session: id }
  if (kind === 'view') return { view: id }
  return {}
}

export const useRouteDialogsStore = defineStore('routeDialogs', () => {
  const active = ref<RouteDialog | null>(null)
  const focus = ref<DialogFocus>({})
  // 每次 open 都换一个号：同一个弹框再次以同一个目标打开，也要重新定位一次。
  const openSeq = ref(0)

  function open(name: RouteDialog, target: DialogFocus = {}) {
    active.value = name
    focus.value = { ...target }
    openSeq.value++
  }
  function close() {
    active.value = null
    focus.value = {}
  }

  return { active, focus, openSeq, open, close }
})
