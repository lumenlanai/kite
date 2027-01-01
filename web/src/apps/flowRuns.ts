// 运行更新从实时连接到应用页的一小段：连接收到就叫一声，应用页挑出自己这个应用看得到的交给应用。
import type { AppEvent } from '../wire/apps'
import type { FlowRunEvent } from '../wire/flows'

/** null 表示连接断过又接上，期间的更新可能漏了。 */
type Listener = (e: FlowRunEvent | null) => void

const listeners = new Set<Listener>()

export function announceFlowRun(e: FlowRunEvent | null): void {
  for (const listener of listeners) listener(e)
}

export function onFlowRun(listener: Listener): () => void {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

// 应用实时事件（哪一类里哪几个变了）走同样的一小段；和上面放在一起，首屏不为它多取一个文件。
type AppListener = (e: AppEvent | null) => void
const appListeners = new Set<AppListener>()

export function announceAppEvent(e: AppEvent | null): void {
  for (const listener of appListeners) listener(e)
}

export function onAppEvent(listener: AppListener): () => void {
  appListeners.add(listener)
  return () => { appListeners.delete(listener) }
}

// 账号里装着的应用变了（装好、卸载）：顶栏听到就重读应用列表。
const appsChangedListeners = new Set<() => void>()

export function announceAppsChanged(): void {
  for (const listener of appsChangedListeners) listener()
}

export function onAppsChanged(listener: () => void): () => void {
  appsChangedListeners.add(listener)
  return () => { appsChangedListeners.delete(listener) }
}

/** 一个应用页要交给应用的那一份。看不看得到由服务端定（installs），网页不自己判断。 */
export function appRuns() {
  const seen = new Map<string, Omit<FlowRunEvent, 'installs'>>()
  let sync = 0
  return {
    /** 有要告诉应用的变化时返回 true。 */
    take(e: FlowRunEvent | null, installId: string | undefined): boolean {
      if (!e) { sync++; return true }
      const { installs, ...run } = e
      if (!installId || !installs?.includes(installId)) return false
      // 到得晚的旧版本不顶掉新的。
      const had = seen.get(run.runId)
      if (had && run.rev <= had.rev) return false
      seen.set(run.runId, run)
      return true
    },
    context: () => ({ ...(seen.size ? { runs: [...seen.values()] } : {}), ...(sync ? { runsSync: sync } : {}) }),
    clear: () => seen.clear(),
  }
}
