import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useToasts } from '../composables/useToast'
import { useNotifyStore } from '../stores/notify'
import { setViewingSession } from '../util/viewingSession'
import { config } from './config'
import { KiteSocket } from './ws'

// 「一轮已完成」的浮层：页面在前台、而且这一轮就在你正看着的对话里时不弹；别的对话照弹；铃铛都照常加一。
let socket: KiteSocket
let originalMock: boolean
const visible = (v: 'visible' | 'hidden') => Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => v })
const turnDone = (id: string, sessionId: string) =>
  (socket as unknown as { dispatch: (raw: string) => void }).dispatch(
    JSON.stringify({ type: 'notification.new', payload: { id, notifType: 'turn.done', category: 'session', title: '一轮已完成', body: sessionId, payload: { sessionId }, createdAt: '2026-11-29T10:00:00Z' } }),
  )

beforeEach(() => {
  const pinia = createPinia()
  setActivePinia(pinia)
  socket = new KiteSocket()
  ;(socket as unknown as { pinia: typeof pinia }).pinia = pinia
  originalMock = config.mock
  config.mock = false
  useToasts().items.value.splice(0)
})
afterEach(() => {
  config.mock = originalMock
  setViewingSession('')
  visible('visible')
})

it('正在看这个对话且页面可见不弹浮层，看别的对话或页面在后台时的各自行为不变，铃铛每条都加一', () => {
  const applied = vi.spyOn(useNotifyStore(), 'applyNew')
  const toasts = () => useToasts().items.value.length
  visible('visible')
  setViewingSession('s_here')

  turnDone('n1', 's_here')
  expect(toasts()).toBe(0)
  expect(applied).toHaveBeenCalledTimes(1)

  turnDone('n2', 's_other')
  expect(toasts()).toBe(1)
  expect(applied).toHaveBeenCalledTimes(2)

  // 页面不在前台：交给系统通知，不在页面里弹。
  visible('hidden')
  turnDone('n3', 's_other')
  expect(toasts()).toBe(1)
  expect(applied).toHaveBeenCalledTimes(3)

  // 没有在看任何对话（离开行动页）：照弹。
  visible('visible')
  setViewingSession('')
  turnDone('n4', 's_here')
  expect(toasts()).toBe(2)
  expect(applied).toHaveBeenCalledTimes(4)
})
