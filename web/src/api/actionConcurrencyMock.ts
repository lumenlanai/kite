// 「最多同时几路」的 mock（只在 dev 的 mock 分支被调用）：内存里每条行动一个上限；?mockCap=3 可把默认上限调小，方便看「已满」。
import type { ActionConcurrencyView } from './actionConcurrency'
import { CONCURRENCY_DEFAULT } from '../i18n/actionGrant'

const limits = new Map<string, number>()

function defaultCap(): number {
  const raw = typeof location !== 'undefined' ? Number(new URLSearchParams(location.search).get('mockCap')) : NaN
  return Number.isInteger(raw) && raw >= 1 && raw <= 20 ? raw : CONCURRENCY_DEFAULT
}

export const mockActionConcurrency = {
  async request(taskId: string, method: 'GET' | 'PUT', body?: { maxConcurrent: number }): Promise<ActionConcurrencyView> {
    if (method === 'PUT' && body) limits.set(taskId, body.maxConcurrent)
    const max = limits.get(taskId) ?? defaultCap()
    return { maxConcurrent: max, running: 0, starting: 0, remaining: max, full: false }
  },
}
