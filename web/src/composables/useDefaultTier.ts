import { computed, ref, watch } from 'vue'
import { useDispatchPolicyStore } from '../stores/dispatchPolicy'
import { useModelLabels } from './useModelLabels'
import { tierMissingReason, tierName, tierSummary, type TierMachine } from '../api/dispatchPolicy'

// 账号的「默认档」（设置 · 派活分档）：新建会话 / 新建行动的表单打开时，把默认档里的智能体、模型、思考深度
// 一次填好，之后照样可以改。不再有「按分档」下拉，也没有额外的说明行。
// 这台电脑上用不了的默认档不硬填、也不悄悄换成别的，如实说一句；换到用得上的电脑再试一次。
export function useDefaultTier(
  machineId: () => string | null | undefined,
  apply: (values: { agent: string; model: string; effort: string }) => void,
  /** 表单里现在的选择：和默认档不一样时 modified 为真，界面上不再声称「按默认档」。 */
  current?: () => { agent: string; model: string; effort: string },
) {
  const store = useDispatchPolicyStore()
  const { labelsForAgent } = useModelLabels()
  void store.load()

  const tier = computed(() => (store.defaultTier ? store.tiers.find((row) => row.key === store.defaultTier) ?? null : null))
  const name = computed(() => (tier.value ? tierName(tier.value.key, tier.value.label) : ''))
  const summary = computed(() => (tier.value ? tierSummary(tier.value, labelsForAgent(tier.value.agent)) : ''))
  /** 这一档在当前电脑上缺什么；电脑不在服务端的列表里就按可用算（由服务端派发时最终把关）。 */
  const missing = computed<Pick<TierMachine, 'missing' | 'keyReason'>>(() => {
    const id = machineId()
    const row = tier.value && id ? tier.value.machines.find((m) => m.machineId === id) : undefined
    return { missing: row?.missing ?? [], keyReason: row?.keyReason }
  })
  const skippedReason = ref('')
  // 默认档套得上、而表单里现在的值已经和它不一样（用户改过，或默认档里的值这台电脑上不能选）。
  const modified = computed(() => {
    const row = tier.value
    const now = current?.()
    return !!row && !!now && !skippedReason.value && (now.agent !== row.agent || now.model !== (row.model || '') || now.effort !== (row.effort || ''))
  })

  // 只套一次：套过之后用户怎么改都不再替他填；没套成（用不了）才在换电脑后重试。
  let applied = false
  function attempt() {
    if (applied || !tier.value || !machineId()) return
    if (missing.value.missing.length) {
      skippedReason.value = tierMissingReason(missing.value)
      return
    }
    applied = true
    skippedReason.value = ''
    apply({ agent: tier.value.agent, model: tier.value.model, effort: tier.value.effort })
  }
  watch(() => [store.state, machineId()] as const, attempt, { immediate: true })

  return { tier, name, summary, skippedReason, modified }
}
