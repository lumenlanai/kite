import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { DirListResponse } from '../wire/events'
import { DIR_LIST_MAX_SERVE_MS } from '../wire/events'

// DIR_LIST_TIMEOUT_MS —— 目录请求诚实降级窗口：新 daemon 侧有响应硬顶
// （DIR_LIST_MAX_SERVE_MS）必回包，本值兜的是旧 daemon 响应黑洞 / 链路丢帧——把永久转圈转成可操作错误态。
//
// 🔴 它必须**大于** DIR_LIST_MAX_SERVE_MS：daemon 超窗时回的是一份带 truncated
// 的部分结果。前端截止时间早于服务端时，会丢掉已扫描结果并显示超时。
// 余量大得看不出这条约束；多盘扫描让它随根数上浮，余量第一次变小了。
//
// 所以这里不再另写一个 8000，而是**从公共锚推出来**：不变量因此写在代码里，而不是只写在
// 一条断言里等人去跑。DIR_LIST_LINK_SLACK_MS 是留给 daemon→relay→web 那两跳往返与排队的余量。
const DIR_LIST_LINK_SLACK_MS = 2000
const DIR_LIST_TIMEOUT_MS = DIR_LIST_MAX_SERVE_MS + DIR_LIST_LINK_SLACK_MS

// 工作区目录浏览器状态：持最近一次目录列表响应 + 加载/错误态。
// DirPicker 发请求时生成 reqId、置 loading；收到匹配 reqId 的响应即落地（旧 reqId 的迟到响应忽略）。
export const useDirStore = defineStore('dir', () => {
  const current = ref<DirListResponse | null>(null)
  const loading = ref(false)
  const error = ref('')
  // 与 error 配对的稳定码：界面按它查文案，旧 daemon 不带码时为空。
  const errorCode = ref('')
  // 超时诚实降级：8s 无响应转错误态（DirPicker 呈现重试/切浏览/授权指引）。
  // awaiting 保留——迟到的真响应仍按 reqId 接收并自动恢复列表（超时态是提示，不是终局）。
  const timedOut = ref(false)
  // 期望中的 reqId：只接受它的响应，防迟到/乱序响应覆盖当前视图。
  const awaiting = ref<string | null>(null)
  let timer: ReturnType<typeof setTimeout> | null = null

  function clearTimer() {
    if (timer) {
      clearTimeout(timer)
      timer = null
    }
  }

  function begin(reqId: string) {
    awaiting.value = reqId
    loading.value = true
    error.value = ''
    errorCode.value = ''
    timedOut.value = false
    clearTimer()
    timer = setTimeout(() => {
      if (awaiting.value === reqId) {
        loading.value = false
        timedOut.value = true
      }
    }, DIR_LIST_TIMEOUT_MS)
  }

  function applyResponse(resp: DirListResponse) {
    if (!resp || resp.reqId !== awaiting.value) return // 非当前请求的响应，忽略
    clearTimer()
    loading.value = false
    timedOut.value = false
    awaiting.value = null
    // 只带码不带原句的响应同样是错误（relay 拒绝回包只保证有码）。
    if (resp.error || resp.errorCode) {
      error.value = resp.error || resp.errorCode || ''
      errorCode.value = resp.errorCode ?? ''
      return
    }
    current.value = resp
  }

  function reset() {
    clearTimer()
    current.value = null
    loading.value = false
    error.value = ''
    errorCode.value = ''
    timedOut.value = false
    awaiting.value = null
  }

  return { current, loading, error, errorCode, timedOut, awaiting, begin, applyResponse, reset }
})

// 每机最近用过的工作区历史（localStorage，「记住常用目录」）。
const RECENT_KEY = 'kite.recentWorkspaces'
const RECENT_MAX = 8

export function recentWorkspaces(machineId: string): string[] {
  try {
    const all = JSON.parse(localStorage.getItem(RECENT_KEY) || '{}') as Record<string, string[]>
    return all[machineId] ?? []
  } catch {
    return []
  }
}

export function rememberWorkspace(machineId: string, ws: string) {
  const w = ws.trim()
  if (!machineId || !w) return
  try {
    const all = JSON.parse(localStorage.getItem(RECENT_KEY) || '{}') as Record<string, string[]>
    const list = [w, ...(all[machineId] ?? []).filter((x) => x !== w)].slice(0, RECENT_MAX)
    all[machineId] = list
    localStorage.setItem(RECENT_KEY, JSON.stringify(all))
  } catch {
    // localStorage 不可用（隐私模式等）时静默降级，不阻断起会话。
  }
}
