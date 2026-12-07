import { computed, ref } from 'vue'
import { defineStore } from 'pinia'
import type { WebVersion } from '../wire/events'
import { webUpdateStatus, type WebUpdateStatus } from '../lib/webVersion'

// 「云鸢已更新」提示的状态：relay 每次（重）连下发线上版本，这里拿自己的构建版本去比。
// 纯前端视图态；唯一持久化的是「可更新」提示的关闭记录（按线上版本记，出更新的版本会再提示）。
const DISMISSED_KEY = 'kite.webUpdate.dismissed'

// ?mockWebVersion=required|updatable|latest（仅 dev，视觉门 / 支给用户看用）：mock 没有真连接，扮演 relay 下发的版本帧。
// 开机即取值——路由进入后 query 会被清掉（同 wfmock 纪律）。
const MOCK_FRAMES: Record<string, WebVersion> = {
  required: { current: 'v99.0.0', minCompatible: 'v99.0.0' },
  updatable: { current: 'v99.0.0', minCompatible: 'v0.0.1' },
}
const initialMockWebVersion: WebVersion | null = import.meta.env.PROD
  ? null
  : (MOCK_FRAMES[new URLSearchParams(location.search).get('mockWebVersion') ?? ''] ?? null)

function readDismissed(): string {
  try {
    return localStorage.getItem(DISMISSED_KEY) ?? ''
  } catch {
    return ''
  }
}

export const useWebVersionStore = defineStore('webVersion', () => {
  const info = ref<WebVersion | null>(initialMockWebVersion)
  const dismissedFor = ref(readDismissed())
  // 这份网页自己的构建版本；暴露成 ref 只是为了测试能换成别的版本。
  const buildVersion = ref<string>(__APP_VERSION__)

  const status = computed<WebUpdateStatus>(() =>
    info.value ? webUpdateStatus(buildVersion.value, info.value.current, info.value.minCompatible) : 'latest',
  )
  /** 提示是否显示：必须刷新常驻；可更新的在关闭过当前线上版本后不再出现。 */
  const visible = computed(() => {
    if (status.value === 'required') return true
    return status.value === 'updatable' && dismissedFor.value !== info.value?.current
  })

  function apply(frame: WebVersion | null | undefined) {
    if (frame && typeof frame.current === 'string' && frame.current) info.value = frame
  }
  function dismiss() {
    if (status.value !== 'updatable' || !info.value) return
    dismissedFor.value = info.value.current
    try {
      localStorage.setItem(DISMISSED_KEY, info.value.current)
    } catch {
      // localStorage 不可用：本次会话内仍然关得掉
    }
  }

  return { info, buildVersion, status, visible, apply, dismiss }
})
