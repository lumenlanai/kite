import { beforeEach, describe, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'

import { createPinia, setActivePinia } from 'pinia'
import type { DeliveryRecord } from '../util/deliveryModel'
import { useDeliveriesStore } from './deliveries'

// 发消息那一步在测试环境走本地演示分支，不经 fetch：换成记录入参的桩，其余（上传、记录、让位）都是真的。
const sent = vi.hoisted(() => [] as { sessionId: string; text: string; deliveryId: string; attachments?: unknown[]; replaces?: string }[])
vi.mock('../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../api/convApi')>()),
  sendMessage: async (sessionId: string, text: string, deliveryId: string, _rev?: number, attachments?: unknown[], replaces?: string) => {
    sent.push({ sessionId, text, deliveryId, attachments, replaces })
    return { sessionId, deliveryId, text, source: 'web', state: 'inflight', outcome: 'waiting', attempts: 1, createdAt: '2026-11-14T00:00:00Z', updatedAt: '2026-11-14T00:00:00Z', ...(attachments?.length ? { attachments } : {}) }
  },
}))

// 新建对话时首条消息带图：图是对话起来之前暂存、由服务端代送进去的，没送到的那条记录里只有正文。
// 网页本机留着原文件，点「重试」时重新传给对话、随消息一起发；没有原文件（刷新过）就不能悄悄只发正文。
const NOW = '2026-11-14T00:00:00Z'
const failedFirst = (): DeliveryRecord => ({
  sessionId: 's1', deliveryId: 'req1', text: '看看这张图', source: 'web', state: 'failed', outcome: 'failed', reason: 'attachment_failed', attempts: 1, createdAt: NOW, updatedAt: NOW,
})
let uploads = 0
let uploadOk = true

beforeEach(() => installTestAuth())

beforeEach(() => {
  setActivePinia(createPinia())
  uploads = 0
  sent.length = 0
  uploadOk = true
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url.endsWith('/attachments')) {
      uploads++
      if (!uploadOk) return new Response('{}', { status: 500 })
      return new Response(JSON.stringify({ attachments: [{ attachmentId: 'a1', path: '/home/u/ws/.kite-uploads/id-cat.png', name: 'cat.png' }] }), { status: 200 })
    }
    throw new Error(`unexpected ${url}`)
  }))
})

describe('首条带图没送到后重试', () => {
  it('重试连同图片一起重发（传给对话、随消息带上、让旧记录让位）；传不上去、或本机已没有原文件时不重发、原记录原样留着', async () => {
    const file = new File(['x'], 'cat.png', { type: 'image/png' })
    const store = useDeliveriesStore()
    store.list('s1').push(failedFirst())
    store.holdFirstFiles('s1', 'req1', [file])
    expect(await store.retry('s1', 'req1')).toBe(true)
    expect(uploads).toBe(1)
    expect(sent).toHaveLength(1)
    expect(sent[0]).toMatchObject({ sessionId: 's1', text: '看看这张图', replaces: 'req1', attachments: [{ kind: 'image', path: '/home/u/ws/.kite-uploads/id-cat.png', name: 'cat.png', mime: 'image/png', size: 1 }] })
    expect(store.find('s1', 'req1')).toBeUndefined() // 旧记录让位，一句话一个气泡
    expect(store.list('s1')).toHaveLength(1)
    expect(store.list('s1')[0].attachments).toHaveLength(1) // 新记录带着图：再失败时重试沿用同一份

    // 传不上去：不发正文，旧记录还在、还能再点重试。
    const again = useDeliveriesStore()
    again.list('s2').push({ ...failedFirst(), sessionId: 's2' })
    again.holdFirstFiles('s2', 'req1', [file])
    uploadOk = false
    expect(await again.retry('s2', 'req1')).toBe(false)
    expect(sent).toHaveLength(1)
    expect(again.find('s2', 'req1')).toBeDefined()

    // 本机没有原文件（比如刷新过页面）：同样不只发正文，悄悄把图丢掉。
    again.list('s3').push({ ...failedFirst(), sessionId: 's3' })
    expect(await again.retry('s3', 'req1')).toBe(false)
    expect(sent).toHaveLength(1)
  })
})
