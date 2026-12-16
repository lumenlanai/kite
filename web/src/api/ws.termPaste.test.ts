import { afterEach, beforeEach, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { KiteSocket } from './ws'
import { config } from './config'
import { deliverTextThenEnter } from '../util/termDraft'
import { useToasts } from '../composables/useToast'
import { t } from '../i18n'

// 草稿层「填入」只表达粘贴意图：二进制输入帧开着时，它仍是一帧带 paste 的 JSON，正文原样（含中文）、不带网页自拼的粘贴标记；普通按键仍走二进制帧。
let socket: KiteSocket
let sent: unknown[]
let was: { mock: boolean; termBinary: boolean }

beforeEach(() => {
  const pinia = createPinia()
  setActivePinia(pinia)
  socket = new KiteSocket()
  ;(socket as unknown as { pinia: typeof pinia }).pinia = pinia
  was = { mock: config.mock, termBinary: config.termBinary }
  config.mock = false
  config.termBinary = true
  sent = []
  ;(socket as unknown as { ws: unknown }).ws = { readyState: WebSocket.OPEN, bufferedAmount: 0, send: (raw: unknown) => void sent.push(raw) }
})
afterEach(() => { Object.assign(config, was) })

it('填入走粘贴意图：二进制开启时仍是一帧 paste:true 的 JSON，正文原样；单个按键仍是二进制帧', async () => {
  const text = '帮我看一下这段日志，\n再给个修复建议'
  await deliverTextThenEnter((d, o) => socket.sendTermInput('s1', d, o), text, false)
  expect(sent).toHaveLength(1)
  const frame = JSON.parse(sent[0] as string) as { type: string; payload: { sessionId: string; dataB64: string; paste?: boolean } }
  expect(frame.type).toBe('term.input')
  expect(frame.payload.paste).toBe(true)
  expect(new TextDecoder().decode(Uint8Array.from(atob(frame.payload.dataB64), (c) => c.charCodeAt(0)))).toBe(text)

  sent.length = 0
  socket.sendTermInput('s1', 'a')
  expect(sent).toHaveLength(1)
  expect(typeof sent[0]).not.toBe('string')
})

it('粘贴没能送进终端时，按原因提示「没能粘贴」，不退成笼统的「输入没送到」', () => {
  useToasts().items.value.splice(0)
  ;(socket as unknown as { dispatch: (raw: string) => void }).dispatch(
    JSON.stringify({ type: 'term.input.result', payload: { sessionId: 's1', result: 'failed', reason: 'paste_unavailable' } }),
  )
  expect(useToasts().items.value.map((it) => it.message)).toEqual([t('term.input.paste_unavailable')])
  expect(t('term.input.paste_unavailable')).not.toBe(t('err.ws.inputRejected'))
})
