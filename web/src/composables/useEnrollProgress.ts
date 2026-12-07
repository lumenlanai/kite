// 接入进度轮询：按服务端给的状态决定多久再查一次，失败时退避，同一时刻只有一个在途请求。
// 各种请求结果的处理见下面 poll；状态本身由服务端一处推导，这里只管查。
import { onBeforeUnmount, ref } from 'vue'
import type { EnrollProgress, EnrollProgressState } from '../api/onboard'

const CLAIMED: readonly EnrollProgressState[] = ['connecting', 'connected', 'offline']
const UNUSABLE: readonly EnrollProgressState[] = ['expired', 'replaced', 'revoked', 'exhausted']
/** 这张码已被一台电脑认领（连接中 / 已接入 / 离线）。 */
export const isClaimedState = (s: EnrollProgressState) => CLAIMED.includes(s)
/** 这张码不能再用（过期 / 被新码替换 / 被停用 / 尝试次数用尽）。 */
export const isUnusableState = (s: EnrollProgressState) => UNUSABLE.includes(s)

// 各状态之后多久再查（毫秒）；0 = 不再查。
const NEXT_MS: Record<EnrollProgressState, number> = {
  waiting: 3000,
  installing: 3000,
  stalled: 3000,
  connecting: 3000,
  offline: 10000,
  connected: 0,
  expired: 0,
  replaced: 0,
  revoked: 0,
  exhausted: 0,
}
const BACKOFF_MS = [3000, 6000, 12000, 30000]
const FAILS_BEFORE_NOTICE = 3
const RETRY_AFTER_DEFAULT_S = 10

interface FetchFailure {
  status?: number
  retryAfterSec?: number
}

export interface EnrollProgressHooks {
  /**
   * 这张码第一次被看到「已认领 / 不能再用」时调用。
   * firstReply 为真：这次开始查后的第一个回复就是这样（重开弹框时存着的码已经用过），调用方应签新码；
   * 为假：本次查询中看着它从可用变成已用，调用方清掉手里的码（命令框随之显示「已用过」）。
   */
  onUsed?: (firstReply: boolean) => void
}

export function useEnrollProgress(fetcher: (code: string) => Promise<EnrollProgress>, hooks: EnrollProgressHooks = {}) {
  const progress = ref<EnrollProgress | null>(null)
  /** 连续 3 次查不到之后为真，成功一次即回到假。 */
  const failing = ref(false)

  let current = ''
  let generation = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  let inflight: Promise<void> | null = null
  let recheck = false
  let failures = 0
  let first = true

  function schedule(g: number, ms: number) {
    if (g !== generation || ms <= 0) return
    timer = setTimeout(() => launch(g), ms)
  }

  async function poll(g: number) {
    let next = 0
    try {
      const got = await fetcher(current)
      if (g !== generation) return
      failures = 0
      failing.value = false
      const firstReply = first
      first = false
      const before = progress.value
      progress.value = got
      next = NEXT_MS[got.state]
      const used = isClaimedState(got.state) || isUnusableState(got.state)
      const wasUsed = before !== null && (isClaimedState(before.state) || isUnusableState(before.state))
      if (used && (firstReply || !wasUsed)) hooks.onUsed?.(firstReply)
    } catch (e) {
      if (g !== generation) return
      const { status, retryAfterSec } = e as FetchFailure
      if (status === 404 || status === 400) {
        const firstReply = first
        first = false
        progress.value = { state: 'expired' }
        hooks.onUsed?.(firstReply)
      } else if (status === 401 || status === 403) {
        // 登录失效交给页面现有的处理；单人版不可用时也不必再查。显示保持上一次。
      } else if (status === 429) {
        next = (retryAfterSec || RETRY_AFTER_DEFAULT_S) * 1000
      } else {
        failures++
        if (failures >= FAILS_BEFORE_NOTICE) failing.value = true
        next = BACKOFF_MS[Math.min(failures - 1, BACKOFF_MS.length - 1)]
      }
    }
    if (g !== generation) return
    if (recheck) {
      recheck = false
      launch(g)
      return
    }
    schedule(g, next)
  }

  function launch(g: number) {
    if (g !== generation || !current) return
    if (inflight) {
      // 已有请求在途：等它结束再查，不并发。
      inflight.then(() => launch(g))
      return
    }
    const run = poll(g).finally(() => {
      if (inflight === run) inflight = null
    })
    inflight = run
  }

  function stop() {
    generation++
    clearTimeout(timer)
    timer = undefined
    current = ''
    recheck = false
  }

  /** 换成另一张码，立刻查一次。 */
  function start(code: string) {
    stop()
    current = code
    progress.value = null
    failing.value = false
    failures = 0
    first = true
    launch(generation)
  }

  /** 立刻再查一次（浏览器端的有效期倒计时到 0 时用：是否过期以服务端为准）。 */
  function refresh() {
    if (!current) return
    clearTimeout(timer)
    timer = undefined
    if (inflight) recheck = true
    else launch(generation)
  }

  onBeforeUnmount(stop)
  return { progress, failing, start, stop, refresh }
}
