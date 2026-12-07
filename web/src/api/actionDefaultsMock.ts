// 新行动默认设置的 mock（只在 dev 的 mock 分支被调用）：内存里一份；带 ?mockDefaults=auto 时一开始就是「不逐个问 · 8 路」，=six 是「不逐个问 · 6 路」。
import type { ActionDefaultsChange, ActionDefaultsView } from './actionDefaults'

let current: ActionDefaultsView | null = null

function initial(): ActionDefaultsView {
  const seed = typeof location !== 'undefined' ? new URLSearchParams(location.search).get('mockDefaults') : null
  if (seed === 'six') return { revision: 2, approvalMode: 'auto', maxConcurrent: 6 }
  return seed === 'auto' ? { revision: 1, approvalMode: 'auto', maxConcurrent: 8 } : { revision: 0, approvalMode: 'ask', maxConcurrent: 10 }
}

export const mockActionDefaults = {
  async request(method: 'GET' | 'PUT', body?: ActionDefaultsChange): Promise<ActionDefaultsView> {
    current ??= initial()
    if (method === 'PUT' && body) {
      if (body.expectedRevision !== current.revision) {
        const { TaskApiError } = await import('./tasks')
        throw new TaskApiError('defaults_conflict', 409)
      }
      current = {
        revision: current.revision + 1,
        approvalMode: body.approvalMode ?? current.approvalMode,
        maxConcurrent: body.maxConcurrent ?? current.maxConcurrent,
        updatedAt: new Date().toISOString(),
      }
    }
    return { ...current }
  },
}
