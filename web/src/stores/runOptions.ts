// One response cache for conversation switching, new conversations and action creation.
import { defineStore } from 'pinia'
import { computed, onScopeDispose, reactive, ref, watch } from 'vue'
import { fetchRunOptions, type ModelOption, type EffortOption } from '../api/modelOptions'
import { refreshAgentRunOptions } from '../api/agentRunOptions'
import { useFleetStore } from './fleet'
import { useAuthStore } from './auth'

export const runOptionsKey = (machineId: string, agent: string) => `${machineId}\0${agent}`
export const useRunOptionsStore = defineStore('runOptions', () => {
  const fleet = useFleetStore()
  const auth = useAuthStore()
  const state = ref<'idle' | 'loading' | 'ready' | 'error'>('idle')
  const models = ref<ModelOption[]>([])
  const efforts = ref<EffortOption[]>([])
  const refreshing = reactive(new Set<string>())
  const readErrors = reactive(new Map<string, string>())
  const hasLoaded = ref(false)
  let generation = 0
  let inflight: Promise<void> | null = null
  let invalidated = false
  let timer: ReturnType<typeof setTimeout> | undefined

  function load(): Promise<void> {
    if (inflight) return inflight
    if (!hasLoaded.value) state.value = 'loading'
    const epoch = generation
    inflight = fetchRunOptions().then((rows) => {
      if (epoch !== generation) return
      for (const row of rows.models) {
        const old = models.value.find((r) => r.machineId === row.machineId && r.agent === row.agent)
        if (row.readState === 'failed' || (row.readAt && row.readAt !== old?.readAt)) readErrors.delete(runOptionsKey(row.machineId, row.agent))
      }
      models.value = rows.models
      efforts.value = rows.efforts
      hasLoaded.value = true
      state.value = 'ready'
    }).catch(() => { if (epoch === generation && !hasLoaded.value) state.value = 'error' }).finally(() => {
      if (epoch !== generation) return
      inflight = null
      if (invalidated) { invalidated = false; revalidate() }
    })
    return inflight
  }
  function ensure(): Promise<void> {
    return hasLoaded.value ? Promise.resolve() : load()
  }
  function revalidate(): void {
    if (timer) clearTimeout(timer)
    timer = setTimeout(() => {
      timer = undefined
      if (inflight) invalidated = true
      else void load()
    }, 500)
  }
  async function reread(machineId: string, agent: string): Promise<void> {
    const key = runOptionsKey(machineId, agent)
    if (refreshing.has(key)) return
    const epoch = generation
    refreshing.add(key)
    readErrors.delete(key)
    try {
      const response = await refreshAgentRunOptions(machineId, agent)
      if (epoch === generation && response.status !== 'ok') readErrors.set(key, response.code ?? 'probe_failed')
    } catch { if (epoch === generation) readErrors.set(key, 'probe_failed') }
    finally {
      if (epoch === generation) { refreshing.delete(key); revalidate() }
    }
  }
  // Snapshot sequence distinguishes an empty initial fleet from a received empty snapshot.
  const signature = computed(() => JSON.stringify(fleet.machines.map((m) => [m.id, (m.supportedAgents ?? []).map((a) => [a.name, a.version, a.modelsReadAt, a.modelsReading])]).sort()))
  const fleetReady = computed(() => fleet.snapshotSeq > 0)
  watch(() => (fleetReady.value ? signature.value : null), (sig, previous) => {
    if (sig === null) return
    if ((previous === null || previous === undefined) && !hasLoaded.value) void ensure()
    else revalidate()
  }, { immediate: true })
  // A late response from the previous account must not repopulate this cache.
  watch(() => auth.user?.id ?? '', () => {
    generation++
    if (timer) clearTimeout(timer)
    timer = undefined; inflight = null; invalidated = false
    models.value = []; efforts.value = []; hasLoaded.value = false; state.value = 'idle'
    refreshing.clear(); readErrors.clear()
  }, { flush: 'sync' })
  onScopeDispose(() => { if (timer) clearTimeout(timer) })
  return { state, models, efforts, refreshing, readErrors, hasLoaded, ensure, revalidate, reread }
})
