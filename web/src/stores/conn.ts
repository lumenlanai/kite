import { defineStore } from 'pinia'
import { computed, ref } from 'vue'

// web ↔ relay 的连接面状态（独立于机群 / 会话业务态）。
// ws.ts 在 onopen/onclose 翻转 connected；Topbar 据此显「连接中断 / 重连中」指示。
//
// 设计要点（WS-F ①）：
//   · connected：当前 socket 是否 OPEN。断连只标态、不清机群（避重连闪烁）。
//   · 断连超过 staleAfterMs 阈值 → stale=true，机群降级为「陈旧」（机器列表仍在，
//     但不再当「在线」可信——红线 G1：断连态必须诚实可见，不许伪造在线）。
//   · reconnecting：曾连过、当前断开且未达 stale 阈值（短暂抖动 → 显「重连中」而非「中断」）。
export const useConnStore = defineStore('conn', () => {
  // 是否已建立过至少一次连接（区分「从未连上」与「连过又断」）。
  const everConnected = ref(false)
  const connected = ref(false)
  // 最近一次断开的时间戳（ms）；null = 当前未处于断开态。
  const disconnectedSince = ref<number | null>(null)
  // 断连超过此阈值即把机群降级为 stale（默认 8s，覆盖一般重连退避抖动）。
  const staleAfterMs = ref(8000)
  // 单调时钟：组件可写入「现在」推进 stale 判定（测试可注入固定值，避免依赖真实时间）。
  const now = ref(Date.now())

  function markConnected() {
    connected.value = true
    everConnected.value = true
    disconnectedSince.value = null
  }

  function markDisconnected() {
    connected.value = false
    if (disconnectedSince.value === null) disconnectedSince.value = Date.now()
  }

  // 推进内部时钟（驱动 stale 计算）；不传则取 Date.now()。
  function tick(t?: number) {
    now.value = t ?? Date.now()
  }

  // 断连已久（超阈）：机群该降级为陈旧。仅在「连过又断」时为真——从未连上交登录门处理。
  const stale = computed<boolean>(() => {
    if (connected.value) return false
    if (!everConnected.value) return false
    if (disconnectedSince.value === null) return false
    return now.value - disconnectedSince.value >= staleAfterMs.value
  })

  // 重连中：连过、当前断开、但还没久到 stale（短暂抖动 → 显「重连中」更准）。
  const reconnecting = computed<boolean>(() => everConnected.value && !connected.value && !stale.value)

  return {
    everConnected,
    connected,
    disconnectedSince,
    staleAfterMs,
    now,
    markConnected,
    markDisconnected,
    tick,
    stale,
    reconnecting,
  }
})
