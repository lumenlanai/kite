// 账号派活分档的前端状态（牵线 H-2）：新建会话 / 新建行动按默认档预填时读它；改分档在行动应用里。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import {
  DispatchPolicyError,
  fetchDispatchPolicy,
  type DispatchPolicyState,
  type DispatchTier,
  type TierKey,
} from '../api/dispatchPolicy'

export const useDispatchPolicyStore = defineStore('dispatchPolicy', () => {
  const state = ref<DispatchPolicyState | null>(null)
  const loading = ref(false)
  /** 最近一次读取失败的码（读成功后清空）。 */
  const loadError = ref('')
  let inflight: Promise<void> | null = null

  async function load(force = false): Promise<void> {
    if (state.value && !force) return
    if (inflight) return inflight
    loading.value = true
    inflight = fetchDispatchPolicy()
      .then((next) => {
        state.value = next
        loadError.value = ''
      })
      .catch((e: unknown) => {
        loadError.value = e instanceof DispatchPolicyError ? e.code : 'load_failed'
      })
      .finally(() => {
        loading.value = false
        inflight = null
      })
    return inflight
  }

  const tiers = computed<DispatchTier[]>(() => state.value?.tiers.filter((row) => row.agent) ?? [])
  const defaultTier = computed<TierKey | ''>(() => state.value?.defaultTier ?? '')
  const tierByKey = (key: TierKey | string): DispatchTier | null => state.value?.tiers.find((t) => t.key === key) ?? null

  return { state, loading, loadError, tiers, defaultTier, tierByKey, load }
})
