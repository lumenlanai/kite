import { beforeEach, afterEach, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'

import { SessionMessageError, sendSessionMessage } from './session'
import { DeliveryAlreadyResentError } from './deliveryErrors'
import { PAGE_ID } from './pageIdentity'

vi.mock('./config', () => ({ config: { mock: false, apiBase: '/v1' } }))

beforeEach(() => installTestAuth())

afterEach(() => vi.unstubAllGlobals())

it('tells the relay which page sent the message, so only that page gets the result prompt', async () => {
  const fetchMock = vi.fn(async () => new Response(JSON.stringify({ sessionId: 's', deliveryId: 'd1', text: 'hi', source: 'web', state: 'inflight', outcome: 'waiting', reason: 'waiting_answer' }), { status: 200 }))
  vi.stubGlobal('fetch', fetchMock)
  const out = await sendSessionMessage('s', 'hi', 'd1', 3, [{ kind: 'image', path: '/work/.kite-uploads/a.png', name: 'a.png', size: 12 }])
  expect(out.outcome).toBe('waiting')
  const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit]
  expect(url).toBe('/v1/sessions/s/messages')
  expect(JSON.parse(String(init.body))).toEqual({
    deliveryId: 'd1', text: 'hi', draftRev: 3, pageId: PAGE_ID, requestId: 'd1',
    attachments: [{ kind: 'image', path: '/work/.kite-uploads/a.png', name: 'a.png', size: 12 }],
  })
})

it('keeps one page identity for the whole page life', async () => {
  expect(PAGE_ID).toMatch(/\S{8,}/)
  const again = await import('./pageIdentity')
  expect(again.PAGE_ID).toBe(PAGE_ID)
})

it('carries the relay refusal code so the page can say "update the computer" instead of a generic failure', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'delivery_unsupported' }), { status: 409 })))
  const err = await sendSessionMessage('s', 'hi', 'd2').catch((e) => e)
  expect(err).toBeInstanceOf(SessionMessageError)
  expect((err as SessionMessageError).code).toBe('delivery_unsupported')
  // 电脑正在更新时 relay 拒收（409 daemon_upgrading）：码原样带出，页面据此说明，不是笼统的「没送到」
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'daemon_upgrading' }), { status: 409 })))
  const upgrading = await sendSessionMessage('s', 'hi', 'd2b').catch((e) => e)
  expect(upgrading).toBeInstanceOf(SessionMessageError)
  expect((upgrading as SessionMessageError).code).toBe('daemon_upgrading')
  // 响应体不是 JSON 也不能把这里炸成别的错误：仍是带空码的同一类错误
  vi.stubGlobal('fetch', vi.fn(async () => new Response('bad gateway', { status: 502 })))
  const other = await sendSessionMessage('s', 'hi', 'd3').catch((e) => e)
  expect(other).toBeInstanceOf(SessionMessageError)
  expect((other as SessionMessageError).code).toBe('')
})

it('换新编号重发（带 replaces）时：「已被另一次发送接走」仍是它自己的错误，其余拒绝码照样带出去', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'delivery_already_resent' }), { status: 409 })))
  expect(await sendSessionMessage('s', 'hi', 'd4', undefined, undefined, 'old').catch((e) => e)).toBeInstanceOf(DeliveryAlreadyResentError)
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'delivery_unsupported' }), { status: 409 })))
  const err = await sendSessionMessage('s', 'hi', 'd5', undefined, undefined, 'old').catch((e) => e)
  expect(err).toBeInstanceOf(SessionMessageError)
  expect((err as SessionMessageError).code).toBe('delivery_unsupported')
})
