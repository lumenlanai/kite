// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Terminal } from '@xterm/xterm'
import { kite } from '../api/ws'
import { useConnStore } from '../stores/conn'
import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { useTermPrefsStore } from '../stores/termPrefs'
import { fixtureAgent, fixtureMachine } from '../test/fleetFixture'
import type { AgentInfo, Session } from '../wire/view'
import TerminalView from './TerminalView.vue'

// 终端的几处行为只看后台对这一家声明的能力：背景图告知（opaqueBackground）、原生选区复制（nativeSelectionCopy）、内联渲染不抖行列（看当前屏的类型）。
// 智能体那一行来自 daemon 投影夹具的副本；xterm 是真的，只替它挂上隐藏输入框。
let term: Terminal
let keyHandler: (e: KeyboardEvent) => boolean

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.spyOn(Terminal.prototype, 'open').mockImplementation(function (this: Terminal) {
    term = this
    Object.defineProperty(this, 'textarea', { value: document.createElement('textarea'), configurable: true })
  })
  const attach = Terminal.prototype.attachCustomKeyEventHandler
  vi.spyOn(Terminal.prototype, 'attachCustomKeyEventHandler').mockImplementation(function (this: Terminal, h) {
    keyHandler = h as typeof keyHandler
    return attach.call(this, h)
  })
  for (const m of ['requestTermSnapshot', 'sendTermResize', 'sendTermInput', 'sendTermWatch'] as const) if (m in kite) vi.spyOn(kite as unknown as Record<string, () => unknown>, m).mockImplementation(() => true)
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers() })

async function mountTerm(change: (row: AgentInfo) => void = () => {}, bgImage = '') {
  const machine = fixtureMachine()
  const row = fixtureAgent(machine, 'codex')
  change(row)
  useFleetStore().machines = [machine]
  const s = { id: 's1', machineId: 'm1', agent: row.name, vendor: row.vendor, kind: 'agent', tui: true, running: true } as unknown as Session
  useFleetStore().sessions = [s]
  vi.spyOn(useSessionStore(), 'isRunning').mockReturnValue(true)
  if (bgImage) useTermPrefsStore().prefs.bgImage = bgImage
  const w = mount(TerminalView, { props: { sessionId: 's1' }, attachTo: document.body })
  await flushPromises()
  return w
}
const write = (s: string) => new Promise<void>((done) => term.write(s, done))
const ctrlC = () => ({ type: 'keydown', key: 'c', ctrlKey: true, shiftKey: false, altKey: false, metaKey: false, isComposing: false, isTrusted: false, preventDefault: vi.fn() }) as unknown as KeyboardEvent

it('C18 背景图告知只看 opaqueBackground：声明了才告知；false、没声明都不告知', async () => {
  const img = 'https://example.com/bg.png'
  expect((await mountTerm((r) => { r.caps!.opaqueBackground = true }, img)).find('[data-testid="opaque-bg-notice"]').exists()).toBe(true)
  document.body.innerHTML = ''
  expect((await mountTerm((r) => { r.caps!.opaqueBackground = false }, img)).find('[data-testid="opaque-bg-notice"]').exists()).toBe(false)
  document.body.innerHTML = ''
  expect((await mountTerm((r) => { delete r.caps!.opaqueBackground }, img)).find('[data-testid="opaque-bg-notice"]').exists()).toBe(false)
})

it('C18 原生选区：声明了 nativeSelectionCopy 且在全屏界面里开了鼠标跟踪，Ctrl+C 交给终端自己；没声明就先提醒一次、不送打断', async () => {
  const pressInAltScreen = async (change: (r: AgentInfo) => void) => {
    const w = await mountTerm(change)
    await write('\x1b[?1049h\x1b[?1000h')
    const e = ctrlC()
    const passedThrough = keyHandler(e)
    await flushPromises()
    return { passedThrough, hint: w.find('[data-testid="term-interrupt-hint"]').exists() }
  }
  expect(await pressInAltScreen((r) => { r.caps!.nativeSelectionCopy = true })).toEqual({ passedThrough: true, hint: false })
  document.body.innerHTML = ''
  expect(await pressInAltScreen((r) => { r.caps!.nativeSelectionCopy = false })).toEqual({ passedThrough: false, hint: true })
})

it('C18 重绘：内联渲染（普通屏）只本地重绘、不发改行列；全屏界面才改行列再还原', async () => {
  vi.useFakeTimers()
  const resize = vi.spyOn(kite, 'sendTermResize')
  const w = await mountTerm()
  await vi.advanceTimersByTimeAsync(3000)
  resize.mockClear()
  await w.get('[data-testid="term-repaint"]').trigger('click')
  expect(resize.mock.calls.filter((c) => c[3] === true)).toHaveLength(0)

  term.write('\x1b[?1049h')
  await vi.advanceTimersByTimeAsync(3000)
  await w.get('[data-testid="term-repaint"]').trigger('click')
  await vi.advanceTimersByTimeAsync(300)
  expect(resize.mock.calls.filter((c) => c[3] === true)).toHaveLength(2)
})

it('连接已开但未回包时重连落定不补发快照请求', async () => {
  const conn = useConnStore()
  conn.markDisconnected()
  const ask = vi.mocked(kite.requestTermSnapshot)
  const first = await mountTerm()
  const initial = ask.mock.calls.length
  // 首拉请求已经写进连接（send 返回 true）：重连落定时不再补发第二份。
  conn.markConnected()
  await flushPromises()
  expect(ask).toHaveBeenCalledTimes(initial)
  first.unmount()
  document.body.innerHTML = ''
  // 首拉请求被静默丢弃（send 返回 false）：重连落定仍补发一次。
  conn.markDisconnected()
  ask.mockImplementation(() => false)
  await mountTerm()
  const dropped = ask.mock.calls.length
  conn.markConnected()
  await flushPromises()
  expect(ask).toHaveBeenCalledTimes(dropped + 1)
})
