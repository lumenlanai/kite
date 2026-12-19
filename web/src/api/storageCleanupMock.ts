// 清除卡的 mock（仅 dev mock 页、视觉门用）：确认后先停在「正在清除」，第一次「再看一次结果」翻成「已清除」；拒绝直接翻成「没有清除」。
// 卡由页面用 __KITE_MOCK_PUSH_DECISION__ 推进来，这里只按卡号记它走到了哪一步。
import type { Cleanup } from './storageTypes'

const steps = new Map<string, 'executing' | 'done' | 'rejected'>()

function cleanupOf(id: string, state: Cleanup['state'], done: boolean): Cleanup {
  const items = Array.from({ length: 3 }, (_, i) => ({ kind: 'archive', id: `a${i}`, path: `s_${i}`, version: 1, bytes: 4096, state: 'active', refs: [] }))
  return {
    id, decisionId: id, mode: 'purge', state, items, bytes: 101 * 4096, externalRefsUnknown: false,
    expiresAt: new Date(Date.now() + 86_400_000).toISOString(), createdAt: new Date().toISOString(), selections: [],
    results: done ? items.map((x) => ({ kind: x.kind, id: x.id, path: x.path, version: 1, state: 'purged', freedBytes: x.bytes, attempts: 1 })) : [],
    job: state === 'done' || state === 'executing' ? { id: `job_${id}`, state: done ? 'done' : 'executing', freedBytes: done ? 101 * 4096 : 0, count: done ? 101 : 0, failed: done ? 0 : 101 } : undefined,
    group: { id, tickets: 1, items: 101, bytes: 101 * 4096 },
  }
}

const wait = <T>(v: T) => new Promise<T>((resolve) => setTimeout(() => resolve(v), 120))

export const mockStorageCleanup = {
  answer(id: string, action: 'confirm' | 'reject'): Promise<Cleanup> {
    steps.set(id, action === 'confirm' ? 'executing' : 'rejected')
    return wait(cleanupOf(id, action === 'confirm' ? 'executing' : 'rejected', false))
  },
  get(id: string): Promise<Cleanup> {
    if (steps.get(id) === 'rejected') return wait(cleanupOf(id, 'rejected', false))
    steps.set(id, 'done')
    return wait(cleanupOf(id, 'done', true))
  },
}
