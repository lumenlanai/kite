// 账号派活分档的前端状态（牵线 H-2）：设置里的「派活分档」与新建会话 / 新建行动的「按分档」共用同一份。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import {
  DispatchPolicyError,
  fetchDispatchPolicy,
  saveDispatchPolicy,
  type DispatchPolicyDraft,
  type DispatchPolicyState,
  type DispatchTier,
  type TierKey,
  type TierValues,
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

  function draftOf(): DispatchPolicyDraft {
    return {
      tiers: (state.value?.tiers ?? []).map(({ key, label, agent, model, effort, description }) => ({ key, label, agent, model, effort, description })),
      defaultTier: defaultTier.value,
    }
  }

  /** 整份写回。冲突时把服务端最新状态收下来再抛，调用方提示用户重来。 */
  async function save(next: DispatchPolicyDraft): Promise<void> {
    try {
      state.value = await saveDispatchPolicy(state.value?.revision ?? 0, next)
    } catch (e) {
      if (e instanceof DispatchPolicyError && e.current) state.value = e.current
      throw e
    }
  }

  /** 设置 / 修改一档（key 不在则新增；新的自定义档 key 留空，由服务端发）。没选智能体的档不能当默认。 */
  function upsertTier(values: TierValues): Promise<void> {
    const draft = draftOf()
    const i = values.key ? draft.tiers.findIndex((t) => t.key === values.key) : -1
    if (i >= 0) draft.tiers[i] = { ...draft.tiers[i], ...values }
    else draft.tiers.push(values)
    if (!values.agent && values.key && draft.defaultTier === values.key) draft.defaultTier = ''
    return save(draft)
  }

  /** 删除一档。删的是默认档时默认一并清空，不替用户改选别的档。 */
  function deleteTier(key: TierKey): Promise<void> {
    const draft = draftOf()
    draft.tiers = draft.tiers.filter((row) => row.key !== key)
    if (draft.defaultTier === key) draft.defaultTier = ''
    return save(draft)
  }

  /** 按给定顺序整份写回（拖动或键盘调整顺序）。 */
  function reorder(keys: TierKey[]): Promise<void> {
    const draft = draftOf()
    const byKey = new Map(draft.tiers.map((row) => [row.key, row]))
    const ordered = keys.map((key) => byKey.get(key)).filter((row): row is TierValues => !!row)
    draft.tiers = [...ordered, ...draft.tiers.filter((row) => !keys.includes(row.key))]
    return save(draft)
  }

  function clearTier(key: TierKey): Promise<void> {
    const draft = draftOf()
    draft.tiers = draft.tiers.map((row) => row.key === key ? { ...row, agent: '', model: '', effort: '' } : row)
    if (draft.defaultTier === key) draft.defaultTier = ''
    return save(draft)
  }

  function setDefault(key: TierKey | ''): Promise<void> {
    const draft = draftOf()
    draft.defaultTier = key
    return save(draft)
  }

  return { state, loading, loadError, tiers, defaultTier, tierByKey, load, save, upsertTier, deleteTier, reorder, clearTier, setDefault }
})
