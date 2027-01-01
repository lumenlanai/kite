import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { onAppEvent, onAppsChanged } from '../apps/flowRuns'
import { installTestAuth } from '../test/auth.fixture'
import { config } from './config'
import { KiteSocket } from './ws'

// 应用事件：握手时声明认得；帧原样转给应用页；断过再连上时说一声「可能漏了」，第一次连上不说。
class FakeSocket {
  static OPEN = 1
  static all: FakeSocket[] = []
  readyState = 1
  bufferedAmount = 0
  onopen?: () => void
  onmessage?: (e: { data: string }) => void
  onclose?: () => void
  constructor(readonly url: string) { FakeSocket.all.push(this) }
  send() {}
  close() {}
}
let socket: KiteSocket
let stop: () => void
const mock = config.mock

beforeEach(() => {
  vi.useFakeTimers()
  FakeSocket.all = []
  config.mock = false
  installTestAuth('tok')
  vi.stubGlobal('WebSocket', FakeSocket)
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 404 })))
  const pinia = createPinia()
  setActivePinia(pinia)
  socket = new KiteSocket()
  ;(socket as unknown as { pinia: typeof pinia }).pinia = pinia
})
afterEach(() => {
  stop()
  socket.disconnect()
  config.mock = mock
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

it('声明能力、转发事件，重连后让应用全部重读', async () => {
  const heard: unknown[] = []
  stop = onAppEvent((e) => heard.push(e))
  void (socket as unknown as { connect: () => Promise<void> }).connect()
  await vi.waitFor(() => expect(FakeSocket.all).toHaveLength(1))
  expect(new URL(FakeSocket.all[0]!.url).searchParams.get('caps')!.split(',')).toContain('app.events.v1')
  FakeSocket.all[0]!.onopen!()
  expect(heard).toEqual([])
  const event = { topic: 'debug', id: 't1', installs: ['ad_1'] }
  FakeSocket.all[0]!.onmessage!({ data: JSON.stringify({ type: 'app.event', payload: event }) })
  expect(heard).toEqual([event])
  FakeSocket.all[0]!.onclose!()
  await vi.advanceTimersByTimeAsync(60_000)
  expect(FakeSocket.all.length).toBeGreaterThan(1)
  FakeSocket.all.at(-1)!.onopen!()
  expect(heard).toEqual([event, null])
})

it('装着的应用变了：首次连上、收到一帧、重连各通知一次，不混进应用事件', async () => {
  const changed = vi.fn()
  const event = vi.fn()
  const stops = [onAppsChanged(changed), onAppEvent(event)]
  stop = () => stops.forEach((s) => s())
  void (socket as unknown as { connect: () => Promise<void> }).connect()
  await vi.waitFor(() => expect(FakeSocket.all).toHaveLength(1))
  expect(changed).not.toHaveBeenCalled()
  FakeSocket.all[0]!.onopen!()
  expect(changed).toHaveBeenCalledTimes(1)
  FakeSocket.all[0]!.onmessage!({ data: JSON.stringify({ type: 'apps.changed', payload: {} }) })
  expect(changed).toHaveBeenCalledTimes(2)
  expect(event).not.toHaveBeenCalled()
  FakeSocket.all[0]!.onclose!()
  await vi.advanceTimersByTimeAsync(60_000)
  expect(FakeSocket.all.length).toBeGreaterThan(1)
  expect(changed).toHaveBeenCalledTimes(2)
  FakeSocket.all.at(-1)!.onopen!()
  expect(changed).toHaveBeenCalledTimes(3)
  // 重连时应用事件只有它自己那一声「可能漏了」。
  expect(event.mock.calls).toEqual([[null]])
})
