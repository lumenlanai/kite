// 应用页挑出自己这个应用看得到的实时事件交给应用；事件由 flowRuns.ts 从实时连接转来。
// 只说哪一类里哪几个变了，内容由应用自己重读。
import type { AppEvent } from '../wire/apps'

type AppTopic = AppEvent['topic']
type AppChange = { n: number; ids: string[] }

const TOPICS: readonly AppTopic[] = ['debug', 'container', 'action', 'decision', 'fleet']
const MAX_IDS = 20

/** 一个应用页要交给应用的那一份。看不看得到由服务端定（installs），网页不自己判断。 */
export function appChanges() {
  const counts = new Map<AppTopic, number>()
  /** 上次下发以来变过的编号；null 表示这一类要全部重读。 */
  const waiting = new Map<AppTopic, Set<string> | null>()
  function note(topic: AppTopic, id: string | undefined) {
    counts.set(topic, (counts.get(topic) ?? 0) + 1)
    const had = waiting.get(topic)
    if (!id || had === null) { waiting.set(topic, null); return }
    const ids = (had ?? new Set<string>()).add(id)
    waiting.set(topic, ids.size > MAX_IDS ? null : ids)
  }
  return {
    /** 有要告诉应用的变化时返回 true。null（连接断过又接上）与服务端说漏了：全部主题都要重读。 */
    take(e: AppEvent | null, installId: string | undefined): boolean {
      if (!e || e.missed) { for (const topic of TOPICS) note(topic, undefined); return true }
      if (!installId || !e.installs?.includes(installId)) return false
      note(e.topic, e.id)
      return true
    },
    pending: () => waiting.size > 0,
    /** 取出要下发的一份；取过之后编号重新开始记。 */
    context(): { changes?: Partial<Record<AppTopic, AppChange>> } {
      if (!counts.size) return {}
      const changes = Object.fromEntries([...counts].map(([topic, n]) => [topic, { n, ids: [...(waiting.get(topic) ?? [])] }]))
      waiting.clear()
      return { changes }
    },
    clear() { counts.clear(); waiting.clear() },
  }
}
