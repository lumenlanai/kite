// 看得见的一块内容：进来时取一次，收到更新再取；页面在后台时只记下「有更新」，回到眼前才补。
import { onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import type { FlowRunEvent } from '../../src/wire/flows'
import type { Page, ReleaseSource } from './types'

export function onUpdate(source: ReleaseSource, matters: (e: FlowRunEvent) => boolean, reload: () => unknown) {
  let missed = false
  const off = source.watch((e) => {
    if (e && !matters(e)) return
    if (document.hidden) missed = true
    else void reload()
  })
  const seen = () => { if (!document.hidden && missed) { missed = false; void reload() } }
  document.addEventListener('visibilitychange', seen)
  onBeforeUnmount(() => { off(); document.removeEventListener('visibilitychange', seen) })
}

export function useBlock<T>(source: ReleaseSource, key: () => string, load: (old?: T) => Promise<T>, matters: (e: FlowRunEvent, now?: T) => boolean) {
  const data = shallowRef<T>()
  /** 没读到的原因；已有内容时不算 */
  const failed = shallowRef<unknown>()
  let turn = 0, busy = false, again = false
  async function reload(): Promise<void> {
    if (busy) { again = true; return }
    busy = true
    const mine = turn
    try {
      const got = await load(data.value)
      if (mine === turn) { data.value = got; failed.value = undefined }
    } catch (e) {
      // 已有内容就留着旧的，等下一次更新
      if (mine === turn) failed.value = data.value ? undefined : e
    }
    if (mine !== turn) return
    busy = false
    if (again) { again = false; await reload() }
  }
  watch(key, () => { turn++; busy = again = false; data.value = failed.value = undefined; void reload() }, { immediate: true })
  onUpdate(source, (e) => matters(e, data.value), reload)
  onBeforeUnmount(() => { turn++ })
  return { data, failed, reload }
}

/** 分页清单：滚到底取下一页；有更新只重取第一页，已经翻出来的留着。 */
export function usePages<T>(source: ReleaseSource, key: () => string, load: (after?: string) => Promise<Page<T>>, idOf: (row: T) => string, matters: (e: FlowRunEvent, rows: T[]) => boolean) {
  const loading = ref(false)
  const block = useBlock<Page<T>>(source, key, async (old) => {
    const first = await load()
    if (!old) return first
    const ids = new Set(first.rows.map(idOf))
    const rest = old.rows.filter((r) => !ids.has(idOf(r)))
    // 旧清单与新的第一页接不上时从头来，免得中间漏几行
    return rest.length < old.rows.length ? { rows: [...first.rows, ...rest], next: rest.length ? old.next : first.next } : first
  }, (e, now) => matters(e, now?.rows ?? []))
  async function more() {
    const from = block.data.value
    if (!from?.next || loading.value) return
    loading.value = true
    try {
      const page = await load(from.next)
      const now = block.data.value
      if (now && now.next === from.next) {
        const ids = new Set(now.rows.map(idOf))
        block.data.value = { rows: [...now.rows, ...page.rows.filter((r) => !ids.has(idOf(r)))], next: page.next }
      }
    } catch { /* 留在原处，再滚一次会重取 */ } finally { loading.value = false }
  }
  return { ...block, loading, more }
}
