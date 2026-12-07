// 某个会话所用智能体账号的订阅额度：选中即取，之后每 5 分钟刷新一次（
// 从侧栏额度挂件抽出，行动页主对话的紧凑额度共用）。
// 只要上下文仍在、页面可见、连接正常且机器在线，就保留轮询；会话是否在跑不影响账户额度刷新。
// 同一机器×智能体的真值、在途合并与 5 分钟缓存都在 agentQuota store，多处同时挂着也只发一笔。
import { computed, onBeforeUnmount, onMounted, ref, watch, type ComputedRef } from 'vue'
import { useAgentQuotaStore, AGENT_QUOTA_CACHE_MS } from '../stores/agentQuota'
import { useConnStore } from '../stores/conn'
import { useFleetStore } from '../stores/fleet'
import { kite } from '../api/ws'
import type { Session } from '../wire/view'

export interface AgentQuotaContext {
  sessionId: string
  machineId: string
  agent: string
  vendor: string
  online: boolean
}

/**
 * 额度只属于机器主人的订阅：分享来的机器、远端 shell 一律不请求（返回 null）。
 * relay 侧同样只认机器主人，这里提前挡住，避免发一笔注定被拒的请求。
 */
export function useAgentQuotaContext(session: () => Session | null | undefined): ComputedRef<AgentQuotaContext | null> {
  const fleet = useFleetStore()
  return computed(() => {
    const s = session()
    if (!s) return null
    const m = fleet.machines.find((x) => x.id === s.machineId)
    if (!m || m.owned === false || s.kind === 'shell' || s.vendor === 'shell') return null
    return { sessionId: s.id, machineId: s.machineId, agent: s.agent, vendor: s.vendor, online: m.online }
  })
}

function readPageVisible(): boolean {
  try {
    return document.visibilityState === 'visible'
  } catch {
    return false
  }
}

export function useAgentQuota(context: ComputedRef<AgentQuotaContext | null>) {
  const conn = useConnStore()
  const quota = useAgentQuotaStore()

  const entry = computed(() => {
    const c = context.value
    return c ? quota.entryOf(c.machineId, c.vendor) : null
  })

  const pageVisible = ref(readPageVisible())
  const eligible = computed(() => !!context.value && pageVisible.value && conn.connected && context.value.online)
  const contextSignature = computed(() => {
    const c = context.value
    return c ? `${c.sessionId}\u001f${c.machineId}\u001f${c.vendor}` : ''
  })

  function request(force = false, trigger?: 'user'): boolean {
    const c = context.value
    if (!c || !eligible.value) return false
    const req = quota.beginRequest({
      sessionId: c.sessionId,
      machineId: c.machineId,
      vendor: c.vendor,
      force,
      trigger,
    })
    if (!req) return false
    kite.requestAgentQuota(req)
    return true
  }

  let pollTimer: ReturnType<typeof setTimeout> | null = null
  function stopPolling() {
    if (!pollTimer) return
    clearTimeout(pollTimer)
    pollTimer = null
  }
  function schedulePolling() {
    stopPolling()
    if (!eligible.value) return
    // 轮询以 machine×vendor 的最近一次真实尝试为锚，而不是以选中会话的时刻为锚。
    // 这样同 key 切会话不会把一份 t0 真值拖到 t9 才刷新，手动刷新也会从手刷时刻
    // 重新计完整 5 分钟。请求仍在途时先等 loading 终态，再由下面的 watch 重排。
    if (entry.value?.loading) return
    const lastAttemptAtMs = entry.value?.lastAttemptAtMs ?? 0
    const delayMs = lastAttemptAtMs > 0 ? Math.max(0, lastAttemptAtMs + AGENT_QUOTA_CACHE_MS - Date.now()) : 0
    pollTimer = setTimeout(() => {
      pollTimer = null
      // 真正发起会推进 lastAttempt/loading，watch 会按新锚重排；cache/loading
      // 拦截时两者不变，当前回调自行按既有锚补排。
      if (!request(false)) schedulePolling()
    }, delayMs)
  }

  // 切会话/恢复可见/重连/机器回线时立即尝试；store 会用 5 分钟 cache 消掉重复。
  watch(
    [contextSignature, eligible],
    ([signature, base], [previousSignature, previousBase]) => {
      // 切上下文时拆旧 timeout，再依这个 quota key 的 lastAttempt 重排。
      if (signature !== previousSignature) stopPolling()
      let requested = false
      if (base && (signature !== previousSignature || !previousBase)) {
        requested = request(false)
      }
      if (!requested) schedulePolling()
    },
    { immediate: true },
  )

  // beginRequest（包括 force）会同步推进 lastAttempt；响应/本地超时会结束 loading。
  // 两者都可能改变下一次到期点，因此每次变化都重排单次 timeout。
  watch([() => entry.value?.lastAttemptAtMs ?? 0, () => !!entry.value?.loading], schedulePolling)

  function reevaluatePageVisible() {
    pageVisible.value = readPageVisible()
  }
  onMounted(() => {
    document.addEventListener('visibilitychange', reevaluatePageVisible)
  })
  onBeforeUnmount(() => {
    stopPolling()
    document.removeEventListener('visibilitychange', reevaluatePageVisible)
  })

  return { entry, eligible, request }
}
