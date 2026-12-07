import { defineStore } from 'pinia'
import { reactive } from 'vue'
import type { GitStatusResponse, GitExecResponse, GitExecOp } from '../wire/events'

// GIT_STATUS_TIMEOUT_MS —— git 状态请求诚实降级窗口：新 daemon 侧有
// 3s 子命令超时 + 5s 硬顶必回包，8s 兜的是旧 daemon 不认新帧的响应黑洞 / 链路丢帧——
// 卡片转「未能获取」可重试，不永久转圈（复用 dir store 同款手法与语义）。
const GIT_STATUS_TIMEOUT_MS = 8000

// GIT_IDLE_REFRESH_MS —— TUI 输出静默刷新窗口：真 TUI 主路没有 turn.done（headless 遗物），
// 「agent 输出归于安静」是可用的「一段工作告一段落」信号——正是分支态可能变化时。
// debounce 天然限频：连续输出中不断重置、不触发；静默才标 stale（由打开着卡片的视图消费）。
const GIT_IDLE_REFRESH_MS = 2500

// GIT_EXEC_TIMEOUT_MS —— 受控 git 写命令诚实降级窗口：略宽于 daemon 侧 30s 硬顶
// （网络 fetch/pull/push 撞真实远端），保 daemon 的诚实 refused=timeout 响应先于 web 放弃到达；
// 超窗 web 合成 refused=timeout 让视图回退注入路，不永久转圈。
export const GIT_EXEC_TIMEOUT_MS = 33000

export interface GitStatusEntry {
  data: GitStatusResponse | null
  loading: boolean
  timedOut: boolean
  /** 有过成功响应：静默刷新走后台（保留旧内容，不闪 loading 骨架）。 */
  fetched: boolean
}

// 受控 git 写命令的卡片 UI 态：驱动按钮 spinner + refused/error 提示。
export interface GitExecUiState {
  op: GitExecOp
  running: boolean
  /** 未执行原因（clean/whitelist/scope/timeout）；clean/scope/timeout 由视图回退注入后清除。 */
  refused?: string
  error?: string
}

// 会话工作区 git 状态：per-session 缓存 + 8s 超时诚实降级 + 输出静默 stale 标记。
// store 不直接发请求（防与 api/ws 循环依赖）——会话页消费 stale / 调 kite.requestGitStatus。
export const useGitStatusStore = defineStore('gitStatus', () => {
  const entries = reactive<Record<string, GitStatusEntry>>({})
  // stale[sid]=true：输出静默 / turn 结束，数据可能过时，该刷新了（视图 watch 消费）。
  const stale = reactive<Record<string, boolean>>({})
  // exec[sid]：当前在途 / 刚完成的受控 git 写命令 UI 态——卡片据此显 spinner + 提示。
  const exec = reactive<Record<string, GitExecUiState | undefined>>({})
  // 每会话在途 reqId：只接受它的响应（防迟到/乱序覆盖）；超时后保留——迟到真响应仍恢复。
  const awaiting = new Map<string, string>()
  const timers = new Map<string, ReturnType<typeof setTimeout>>()
  const idleTimers = new Map<string, ReturnType<typeof setTimeout>>()

  function entryOf(sid: string | null | undefined): GitStatusEntry | null {
    return (sid && entries[sid]) || null
  }

  function begin(sid: string, reqId: string) {
    const cur = entries[sid]
    entries[sid] = {
      data: cur?.data ?? null, // 后台刷新保留旧内容
      loading: true,
      timedOut: false,
      fetched: cur?.fetched ?? false,
    }
    awaiting.set(sid, reqId)
    stale[sid] = false
    const t = timers.get(sid)
    if (t) clearTimeout(t)
    timers.set(
      sid,
      setTimeout(() => {
        timers.delete(sid)
        const e = entries[sid]
        if (e && awaiting.get(sid) === reqId) {
          e.loading = false
          e.timedOut = true
        }
      }, GIT_STATUS_TIMEOUT_MS),
    )
  }

  function applyResponse(resp: GitStatusResponse) {
    const sid = resp?.sessionId
    if (!sid) return
    if (awaiting.get(sid) !== resp.reqId) return // 非当前请求的迟到/乱序响应，忽略
    awaiting.delete(sid)
    const t = timers.get(sid)
    if (t) {
      clearTimeout(t)
      timers.delete(sid)
    }
    entries[sid] = { data: resp, loading: false, timedOut: false, fetched: true }
  }

  // noteActivity —— term.output 唯一汇点调用（PTY 字节高频热路径）。**入口即 gate**：从未被查看
  // 过（!fetched）的会话直接返回——没人看的会话连定时器重置都不做（零 timer churn，不止零
  // reactivity），流量与主线程开销都为零。已查看的会话：连续输出不断重置 debounce，静默
  // GIT_IDLE_REFRESH_MS 满窗才标 stale。
  function noteActivity(sid: string) {
    if (!sid || !entries[sid]?.fetched) return
    const t = idleTimers.get(sid)
    if (t) clearTimeout(t)
    idleTimers.set(
      sid,
      setTimeout(() => {
        idleTimers.delete(sid)
        if (entries[sid]?.fetched) stale[sid] = true
      }, GIT_IDLE_REFRESH_MS),
    )
  }

  // markStale —— 明确的「一轮结束」信号（headless turn.done）：立即标 stale，无需 debounce。
  function markStale(sid: string) {
    if (sid && entries[sid]?.fetched) stale[sid] = true
  }

  function clearStale(sid: string) {
    if (sid) stale[sid] = false
  }

  // ── 受控 git 写命令 UI 态：ws 层 begin/end，卡片渲染 spinner + 提示 ──
  function execOf(sid: string | null | undefined): GitExecUiState | undefined {
    return (sid && exec[sid]) || undefined
  }
  function beginExec(sid: string, op: GitExecOp) {
    if (!sid) return
    exec[sid] = { op, running: true }
  }
  function endExec(sid: string, resp: GitExecResponse) {
    if (!sid) return
    exec[sid] = { op: resp.op ?? exec[sid]?.op ?? 'fetch', running: false, refused: resp.refused, error: resp.error }
  }
  function clearExec(sid: string) {
    if (sid) exec[sid] = undefined
  }

  return {
    entries,
    stale,
    exec,
    entryOf,
    begin,
    applyResponse,
    noteActivity,
    markStale,
    clearStale,
    execOf,
    beginExec,
    endExec,
    clearExec,
  }
})
