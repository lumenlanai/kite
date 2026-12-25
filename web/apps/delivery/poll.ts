// 按各自的间隔去取数：看不见时全停，回到眼前把过期的立即补上；失败就把间隔加倍；上一次没回来不发下一次。
// 要取哪些由外面按「停在哪一页」给出：不在清单里的不再取。
import { onBeforeUnmount, onMounted, shallowReactive, watch } from 'vue'

export interface Want {
  key: string
  /** 隔多久取一次，毫秒；Infinity 是进来时取一次 */
  gap: number
  run: () => Promise<unknown>
  /** 换了就马上再取一次 */
  mark?: string
}
export interface Slot<W extends string = string> { value?: unknown; /** 内容是什么时候的 */ at?: number; /** 最近一次没取到的原因 */ why?: W }
const LONGEST = 300_000, MANUAL = 5_000

export function usePoll<W extends string>(wants: () => Want[], whyOf: (e: unknown) => W, /** 再试也没有用的，等用户处理 */ settled: (w: W) => boolean) {
  const slots = shallowReactive<Record<string, Slot<W>>>({})
  const runs = new Map<string, { tried?: number; mark?: string; fails: number; busy?: Promise<void> }>()
  let pressed = -Infinity, alive = true

  function due(w: Want, now: number) {
    const r = runs.get(w.key), slot = slots[w.key]
    if (!r) return true
    if (r.busy) return false
    if (r.tried === undefined || r.mark !== w.mark) return true
    if (slot?.why && settled(slot.why)) return false
    const gap = r.fails ? Math.min(Math.min(w.gap, LONGEST) * 2 ** r.fails, Math.max(LONGEST, Number.isFinite(w.gap) ? w.gap : 0)) : w.gap
    return now - r.tried >= gap
  }
  function fetch(w: Want): Promise<void> {
    const r = runs.get(w.key) ?? { fails: 0 }
    runs.set(w.key, r)
    r.tried = Date.now()
    r.mark = w.mark
    r.busy = w.run().then(
      (value) => { if (runs.get(w.key) !== r) return; r.fails = 0; slots[w.key] = { value, at: Date.now() } },
      (e) => { if (runs.get(w.key) !== r) return; r.fails++; slots[w.key] = { ...slots[w.key], why: whyOf(e) } },
    ).then(() => { r.busy = undefined; tick() })
    return r.busy
  }
  function tick() {
    if (document.hidden || !alive) return
    const list = wants(), keys = new Set(list.map((w) => w.key))
    // 离开了的：内容留着，下次进来重新取
    for (const [key, r] of runs) if (!keys.has(key) && !r.busy) runs.delete(key)
    const now = Date.now()
    for (const w of list) if (due(w, now)) void fetch(w)
  }
  let timer: ReturnType<typeof setInterval> | undefined
  onMounted(() => {
    timer = setInterval(tick, 1000)
    document.addEventListener('visibilitychange', tick)
    tick()
    watch(() => wants().map((w) => `${w.key} ${w.mark ?? ''}`).join('\n'), tick, { flush: 'post' })
  })
  onBeforeUnmount(() => { alive = false; clearInterval(timer); document.removeEventListener('visibilitychange', tick) })

  return {
    slots,
    /** 刚写进去的内容直接换上；写之前发出、还在路上的那一次不再算数。 */
    set(key: string, value: unknown) {
      runs.set(key, { tried: Date.now(), fails: 0 })
      slots[key] = { value, at: Date.now() }
    },
    /** 全部重取。手动的 5 秒内只算一次，算不算数由返回值说；force 不受这个限制。 */
    async refresh(force = false): Promise<boolean> {
      const now = Date.now()
      if (!force && now - pressed < MANUAL) return false
      if (!force) pressed = now
      for (const key of Object.keys(slots)) if (slots[key].why && settled(slots[key].why!)) slots[key] = { value: slots[key].value, at: slots[key].at }
      // 刚写完的重读：正在路上的那一次可能是写之前发出的，等它回来再取一次
      await Promise.all(wants().map((w) => { const busy = runs.get(w.key)?.busy; return busy ? (force ? busy.then(() => runs.get(w.key)?.busy ?? fetch(w)) : busy) : fetch(w) }))
      return true
    },
  }
}
