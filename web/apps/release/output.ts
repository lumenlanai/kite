// 步骤的输出：第一次取最后一段，之后都从上次读到的那一行往后接；往上翻再取更早的。
// 读过的行放在界面之外，界面重建后接着读，不从头来。
import { shallowReactive } from 'vue'
import type { FlowEvent } from '../../src/wire/flows'
import type { ReleaseSource } from './types'

export interface Log { events: FlowEvent[]; next: number; earlier: boolean; ready: boolean; /** 没读到的原因 */ failed?: unknown; busy: boolean }

export function createOutput(source: ReleaseSource) {
  const logs = new Map<string, Log>()
  const again = new Set<Log>()
  function log(runId: string, stepId: string): Log {
    const key = `${runId}/${stepId}`
    const old = logs.get(key)
    if (old) return old
    const fresh = shallowReactive<Log>({ events: [], next: 0, earlier: false, ready: false, busy: false })
    logs.set(key, fresh)
    return fresh
  }
  async function read(runId: string, stepId: string): Promise<void> {
    const l = log(runId, stepId)
    if (l.busy) { again.add(l); return }
    l.busy = true
    try {
      if (!l.ready) {
        const p = await source.output(runId, stepId)
        Object.assign(l, { events: p.events, next: p.next, earlier: p.more, ready: true })
      } else {
        for (let more = true; more;) {
          const p = await source.output(runId, stepId, { after: l.next })
          more = p.more && p.next > l.next
          l.events = [...l.events, ...p.events.filter((e) => e.seq > l.next)]
          l.next = Math.max(l.next, p.next)
        }
      }
      l.failed = undefined
    } catch (e) { l.failed = l.ready ? undefined : e } finally { l.busy = false }
    if (again.delete(l)) await read(runId, stepId)
  }
  async function earlier(runId: string, stepId: string): Promise<void> {
    const l = log(runId, stepId)
    if (l.busy || !l.earlier || !l.events.length) return
    l.busy = true
    try {
      const p = await source.output(runId, stepId, { before: l.events[0].seq })
      l.events = [...p.events, ...l.events]
      l.earlier = p.more
    } catch { /* 再往上翻会重取 */ } finally { l.busy = false }
    if (again.delete(l)) await read(runId, stepId)
  }
  return { log, read, earlier }
}
export type Output = ReturnType<typeof createOutput>
