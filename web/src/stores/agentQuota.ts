import { defineStore } from 'pinia'
import { reactive } from 'vue'
import type {
  AgentQuotaRequest,
  AgentQuotaResponse,
  AgentQuotaStatus,
} from '../wire/events'

// provider 额度的 web 缓存/轮询窗口与产品约定同为 5 分钟。页面反复切会话时，
// 同 machine+vendor 在此窗口内复用真值，不重复敲 provider CLI/API。
export const AGENT_QUOTA_CACHE_MS = 5 * 60_000
// 与 daemon 的成功真值 hard max 一致。失败可以短时保留上次真值，但不能在网页内存里
// 无限续命；not_logged_in 则无条件立刻跨账号边界清空。
const AGENT_QUOTA_STALE_MAX_MS = 30 * 60_000
// daemon provider 探针最多等 25s；web 多留 5s 给 relay/WS 往返，避免合法慢响应先被本地判超时。
const AGENT_QUOTA_TIMEOUT_MS = 30_000

export interface AgentQuotaEntry {
  machineId: string
  vendor: string
  /** 最近一份可呈现真值；失败空响应不覆盖它。 */
  data: AgentQuotaResponse | null
  loading: boolean
  stale: boolean
  cached: boolean
  status: AgentQuotaStatus | ''
  errorCode?: string
  message?: string
  fetchedAtMs?: number
  receivedAtMs: number
  lastAttemptAtMs: number
  currentReqId?: string
}

interface PendingQuotaRequest {
  key: string
  reqId: string
  sessionId: string
}

function normalizedVendor(vendor: string): string {
  return vendor.trim().toLowerCase()
}

function agentQuotaKey(machineId: string, vendor: string): string {
  return `${machineId.trim()}\u001f${normalizedVendor(vendor)}`
}

function freshStatus(status: AgentQuotaStatus): boolean {
  return status === 'ok' || status === 'unsupported'
}

function quotaTruthWithinStaleLifetime(entry: AgentQuotaEntry, now: number): boolean {
  // unsupported/no-window 状态不是可续命的额度真值；只有明确携带 buckets 或余额的历史响应
  // 才可在 hard max 内作为 stale 展示。
  if (!entry.data || (entry.data.buckets === undefined && !entry.data.balances?.length)) return false
  const truthAtMs = entry.fetchedAtMs ?? entry.data.fetchedAtMs ?? entry.receivedAtMs
  if (!truthAtMs || !Number.isFinite(truthAtMs)) return false
  const ageMs = now - truthAtMs
  return ageMs >= 0 && ageMs < AGENT_QUOTA_STALE_MAX_MS
}

export const useAgentQuotaStore = defineStore('agentQuota', () => {
  const entries = reactive<Record<string, AgentQuotaEntry>>({})
  const pendingByReqId = new Map<string, PendingQuotaRequest>()
  const timers = new Map<string, ReturnType<typeof setTimeout>>()

  function entryOf(machineId: string | null | undefined, vendor: string | null | undefined): AgentQuotaEntry | null {
    if (!machineId || !vendor) return null
    return entries[agentQuotaKey(machineId, vendor)] ?? null
  }

  function ensureEntry(machineId: string, vendor: string): AgentQuotaEntry {
    const key = agentQuotaKey(machineId, vendor)
    return (entries[key] ??= {
      machineId: machineId.trim(),
      vendor: normalizedVendor(vendor),
      data: null,
      loading: false,
      stale: false,
      cached: false,
      status: '',
      receivedAtMs: 0,
      lastAttemptAtMs: 0,
    })
  }

  // beginRequest 是缓存 + 在途合并的唯一入口。返回的是严格 wire payload：
  // machine/vendor 仅做本地 cache key，绝不随 web 上报（relay 按 sessionId 权威覆写）。
  function beginRequest(input: {
    sessionId: string
    machineId: string
    vendor: string
    force?: boolean
    /** 用户点了「刷新」：有些智能体的额度只在这时才读。 */
    trigger?: 'user'
  }): AgentQuotaRequest | null {
    const sessionId = input.sessionId.trim()
    const machineId = input.machineId.trim()
    const vendor = normalizedVendor(input.vendor)
    if (!sessionId || !machineId || !vendor) return null

    const key = agentQuotaKey(machineId, vendor)
    const entry = ensureEntry(machineId, vendor)
    if (entry.loading) return null
    const now = Date.now()
    if (!input.force && entry.lastAttemptAtMs > 0 && now - entry.lastAttemptAtMs < AGENT_QUOTA_CACHE_MS) {
      return null
    }

    const reqId = crypto.randomUUID?.() ?? `aq_${now}_${Math.round(Math.random() * 1e6)}`
    const req: AgentQuotaRequest = {
      reqId,
      sessionId,
      ...(input.force ? { force: true } : {}),
      ...(input.force && input.trigger ? { trigger: input.trigger } : {}),
    }
    entry.loading = true
    entry.lastAttemptAtMs = now
    entry.currentReqId = reqId
    pendingByReqId.set(reqId, { key, reqId, sessionId })

    timers.set(
      reqId,
      setTimeout(() => {
        timers.delete(reqId)
        const pending = pendingByReqId.get(reqId)
        if (!pending) return
        pendingByReqId.delete(reqId)
        const current = entries[pending.key]
        if (!current || current.currentReqId !== reqId) return
        current.loading = false
        current.currentReqId = undefined
        current.status = 'timeout'
        current.errorCode = 'web_timeout'
        current.message = undefined
        if (quotaTruthWithinStaleLifetime(current, Date.now())) {
          current.stale = true
        } else {
          current.data = null
          current.fetchedAtMs = undefined
          current.stale = false
        }
      }, AGENT_QUOTA_TIMEOUT_MS),
    )
    return req
  }

  function applyResponse(resp: AgentQuotaResponse | null | undefined) {
    if (!resp?.reqId) return
    const pending = pendingByReqId.get(resp.reqId)
    // 只接纳本页真实发起且仍在途的 reqId。响应自带的 machine/vendor 不能凭空创建
    // cache entry，否则 unsolicited / replay frame 会把伪造额度植入当前 actor 的内存。
    if (!pending) return
    const entry = entries[pending.key]
    if (!entry) return
    if (resp.sessionId && resp.sessionId.trim() !== pending.sessionId) return
    if (resp.machineId && resp.machineId.trim() !== entry.machineId) return
    if (resp.vendor && normalizedVendor(resp.vendor) !== entry.vendor) return
    // 已有更新请求在途时，旧响应不得覆盖。
    if (entry.currentReqId && entry.currentReqId !== resp.reqId) return

    const now = Date.now()
    const previousData = entry.data
    const previousFetchedAtMs = entry.fetchedAtMs ?? previousData?.fetchedAtMs
    const canKeepPrevious = quotaTruthWithinStaleLifetime(entry, now)

    pendingByReqId.delete(resp.reqId)
    const timer = timers.get(resp.reqId)
    if (timer) {
      clearTimeout(timer)
      timers.delete(resp.reqId)
    }
    entry.loading = false
    entry.currentReqId = undefined
    entry.status = resp.status
    entry.errorCode = resp.errorCode
    entry.message = resp.message
    entry.cached = !!resp.cached
    entry.fetchedAtMs = resp.fetchedAtMs
    entry.receivedAtMs = now

    // ok/unsupported 是本次可呈现终态。失败只可在 hard max 内保留旧真值；daemon
    // 自带 stale buckets 也必须有仍在 hard max 内的采集时刻。明确登出立即清账户边界。
    if (freshStatus(resp.status)) {
      entry.data = resp
      entry.stale = !!resp.stale
    } else if (resp.status === 'not_logged_in') {
      entry.data = null
      entry.fetchedAtMs = undefined
      entry.stale = false
    } else if (
      (resp.buckets !== undefined || !!resp.balances?.length) &&
      !!resp.fetchedAtMs &&
      now - resp.fetchedAtMs >= 0 &&
      now - resp.fetchedAtMs < AGENT_QUOTA_STALE_MAX_MS
    ) {
      entry.data = resp
      entry.stale = true
    } else if (canKeepPrevious) {
      entry.data = previousData
      entry.fetchedAtMs = previousFetchedAtMs
      entry.stale = true
    } else {
      entry.data = null
      entry.fetchedAtMs = undefined
      entry.stale = false
    }
  }

  // relay 将额度请求严格绑定到发起它的 web 连接，并在该连接断开时立即回收 pending。
  // 因此旧 WS 上尚未完成的 reqId 已不可能在新 WS 兑现；若仍保留 loading/5 分钟尝试锚，
  // 重连后的「立即取」会被本地挡住至 30 秒 timeout（甚至再等满缓存窗）。这里只撤销在途
  // 关联并把尝试锚归零，让当前选中会话在 conn 恢复时立刻重试；已有真值/失败状态原样
  // 保留，避免一次网络抖动把仍在 hard max 内的额度显示抹掉。
  function cancelInFlightForDisconnect() {
    for (const [reqId, pending] of pendingByReqId) {
      const timer = timers.get(reqId)
      if (timer) {
        clearTimeout(timer)
        timers.delete(reqId)
      }
      const entry = entries[pending.key]
      if (entry?.currentReqId === reqId) {
        entry.loading = false
        entry.currentReqId = undefined
        entry.lastAttemptAtMs = 0
      }
      pendingByReqId.delete(reqId)
    }
  }

  function reset() {
    for (const timer of timers.values()) clearTimeout(timer)
    timers.clear()
    pendingByReqId.clear()
    for (const key of Object.keys(entries)) delete entries[key]
  }

  return { entries, entryOf, beginRequest, applyResponse, cancelInFlightForDisconnect, reset }
})
