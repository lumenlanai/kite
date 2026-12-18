// 行动的「最多同时几路」共享读取：页头徽标与概览办公室读同一份值、同一个 60 秒轮询（页面在后台时不读，回到前台补读一次），不各读各的。
// - 按行动缓存（本次使用内）；同一行动只有一个轮询，最后一个订阅方离开时停；
// - reload() 立即重读；每次读取带递增 seq，晚到的旧结果丢弃；
// - set(n) 改上限成功后直接写缓存，订阅方同一轮收到；
// - 换行动时返回该行动的缓存值（没有则 null），不沿用上一个行动的值；
// - ready(ms)：读到或超时即完成，给场景首帧用。
import { computed, onBeforeUnmount, reactive, watch, type ComputedRef } from 'vue'
import { getActionConcurrency, setActionConcurrency } from '../api/actionConcurrency'
import { startVisiblePoll } from '../util/visiblePoll'

const POLL_MS = 60_000

interface Entry {
  refs: number
  seq: number
  stop?: () => void
  inflight: boolean
  waiters: (() => void)[]
}

const values = reactive(new Map<string, { value: number; at: number }>())
const entries = new Map<string, Entry>()

function entryOf(id: string): Entry {
  let e = entries.get(id)
  if (!e) {
    e = { refs: 0, seq: 0, inflight: false, waiters: [] }
    entries.set(id, e)
  }
  return e
}

function store(id: string, value: number) {
  values.set(id, { value, at: Date.now() })
  const e = entryOf(id)
  const waiters = e.waiters.splice(0)
  for (const w of waiters) w()
}

async function reload(id: string): Promise<void> {
  if (!id) return
  const e = entryOf(id)
  const mine = ++e.seq
  e.inflight = true
  try {
    const next = await getActionConcurrency(id)
    if (mine === e.seq) store(id, next.maxConcurrent)
  } catch {
    /* 读不到就保持原样，下一轮再试 */
  } finally {
    if (mine === e.seq) e.inflight = false
  }
}

function subscribe(id: string) {
  if (!id) return
  const e = entryOf(id)
  e.refs++
  if (e.refs === 1) e.stop = startVisiblePoll(() => void reload(id), POLL_MS)
  if (!values.has(id) && !e.inflight) void reload(id)
}

function unsubscribe(id: string) {
  const e = entries.get(id)
  if (!e || e.refs === 0) return
  e.refs--
  if (e.refs === 0) {
    e.stop?.()
    e.stop = undefined
  }
}

export interface ActionConcurrency {
  /** 当前行动的上限；本次使用中还没读到过时为 null。 */
  value: ComputedRef<number | null>
  reload: () => Promise<void>
  set: (n: number) => Promise<number>
  ready: (ms?: number) => Promise<void>
}

export function useActionConcurrency(taskId: () => string): ActionConcurrency {
  let current = ''
  watch(
    taskId,
    (id) => {
      if (id === current) return
      unsubscribe(current)
      current = id
      subscribe(id)
    },
    { immediate: true },
  )
  onBeforeUnmount(() => unsubscribe(current))
  return {
    value: computed(() => values.get(taskId())?.value ?? null),
    reload: () => reload(taskId()),
    async set(n: number) {
      const id = taskId()
      const next = await setActionConcurrency(id, n)
      entryOf(id).seq++
      store(id, next.maxConcurrent)
      return next.maxConcurrent
    },
    ready(ms = 1200) {
      const id = taskId()
      if (values.has(id)) return Promise.resolve()
      return new Promise<void>((resolve) => {
        let done = false
        const finish = () => {
          if (done) return
          done = true
          clearTimeout(timer)
          resolve()
        }
        const timer = setTimeout(finish, ms)
        entryOf(id).waiters.push(finish)
      })
    },
  }
}

/** 测试用：清空各行动的缓存与轮询。 */
export function resetActionConcurrencyCache(): void {
  for (const e of entries.values()) e.stop?.()
  entries.clear()
  values.clear()
}
