// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Terminal } from '@xterm/xterm'
import { useOpPasswordStore } from '../stores/opPassword'
import { kite } from '../api/ws'
import { openAdminRun, cancelAdminRun } from '../api/adminRuns'
import type { AdminOutput, DecisionAccessAdmin } from '../wire/events'
import AdminTerminalDialog from './AdminTerminalDialog.vue'

vi.mock('../api/ws', () => ({ kite: { sendAdminInput: vi.fn(() => true), sendAdminResize: vi.fn(), onAdminOutput: vi.fn(() => () => {}), onAdminDetached: vi.fn(() => () => {}), sendAdminClose: vi.fn() } }))
vi.mock('../api/adminRuns', async (orig) => ({ ...(await orig<object>()), openAdminRun: vi.fn(), cancelAdminRun: vi.fn() }))
vi.mock('../api/opPassword', async (orig) => ({ ...(await orig<object>()), getOpPwStatus: vi.fn().mockResolvedValue({ hasPin: true, required: true }) }))

// 授权终端弹框：输入的密码只作为按键下发，终端缓冲、本地存储、控制台里都找不到它；状态变化不挪动终端与按钮。
const MARK = 'kite-priv-check-7Qx'
const admin = (state: DecisionAccessAdmin['state']): DecisionAccessAdmin => ({
  runId: 'adm_x', state, kind: 'template', template: 'sandbox_enable', summary: { zh: '开启沙箱支持', en: 'Turn on sandbox support' }, command: 'c', full: 'f',
  initiator: { name: '修沙箱' }, initiatorKind: 'agent', timeoutSeconds: 120, opens: 0,
})
const stored: unknown[] = []
const logged: unknown[] = []

beforeEach(() => {
  setActivePinia(createPinia())
  vi.mocked(openAdminRun).mockReset().mockResolvedValueOnce({ ok: false, code: 'op_password_required' }).mockResolvedValue({ ok: true })
  vi.mocked(cancelAdminRun).mockReset().mockResolvedValue({ state: 'cancelled' })
  vi.mocked(kite.sendAdminInput).mockClear()
  vi.mocked(kite.sendAdminClose).mockClear()
  vi.mocked(kite.onAdminOutput).mockClear()
  // 终端的渲染依赖浏览器排版，这里只替它挂上隐藏输入框；缓冲、选项与按键回调都是真的 xterm。
  vi.spyOn(Terminal.prototype, 'open').mockImplementation(function (this: Terminal) {
    Object.defineProperty(this, 'textarea', { value: document.createElement('textarea'), configurable: true })
  })
  stored.length = 0
  logged.length = 0
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation((...args) => void stored.push(args))
  const writeRecord = vi.fn((...args: unknown[]) => {
    stored.push(args)
    const request: { onsuccess?: () => void } = {}
    queueMicrotask(() => request.onsuccess?.())
    return request
  })
  const db = { transaction: () => ({ objectStore: () => ({ put: writeRecord, add: writeRecord }) }), close: vi.fn() }
  vi.stubGlobal('indexedDB', { open: vi.fn((...args: unknown[]) => {
    stored.push(args)
    const request: { result: typeof db; onsuccess?: () => void } = { result: db }
    queueMicrotask(() => request.onsuccess?.())
    return request
  }) })
  for (const level of ['log', 'info', 'warn', 'error', 'debug'] as const) vi.spyOn(console, level).mockImplementation((...args) => void logged.push(args))
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

it('授权终端弹框：只经按键通道下发密码、不留任何痕迹，状态变化不挪位置，操作密码通过后只重发一次打开', async () => {
  const challenge = vi.spyOn(useOpPasswordStore(), 'runChallenge').mockResolvedValue(true)
  const w = mount(AdminTerminalDialog, { props: { machineName: 'lgt-pc', admin: admin('requested') }, global: { stubs: { teleport: true } } })
  await flushPromises()

  // 没过操作密码门：先弹现有的操作密码框，通过后只重发一次，两次带同样的申请号与固定 12 行。
  expect(challenge).toHaveBeenCalledTimes(1)
  expect(vi.mocked(openAdminRun).mock.calls).toEqual([['adm_x', 80, 12], ['adm_x', 80, 12]])

  const term = (w.vm as unknown as { terminal: () => Terminal }).terminal()
  expect(term.options.screenReaderMode).toBe(false)
  expect(term.rows).toBe(12)
  const input = term.textarea!
  expect(['autocomplete', 'autocorrect', 'autocapitalize'].map((k) => input.getAttribute(k))).toEqual(['off', 'off', 'off'])
  expect(input.getAttribute('spellcheck')).toBe('false')

  // 终端的输出照写；等密码时输入的按键原样（一个字节不差）交给 sendAdminInput，终端缓冲里不出现它。
  const emit = vi.mocked(kite.onAdminOutput).mock.calls[0]![1] as (o: AdminOutput) => void
  const write = (s: string) => new Promise<void>((done) => term.write(s, done))
  const nodes = () => ['admin-terminal', 'admin-line', 'admin-cancel', 'admin-close', 'admin-transit'].map((id) => w.get(`[data-testid="${id}"]`).element)
  // 状态变了，卡里的节点个数、顺序与按钮仍是同一套，只有状态行的文字在变。
  const shapeOf = () => nodes().map((n) => `${n.tagName}:${n.getAttribute('data-testid')}:${n.children.length}`).join('|')
  const shapeBefore = shapeOf()
  await w.setProps({ admin: admin('awaiting_password') })
  emit({ runId: 'adm_x', seq: 1, data: btoa('[sudo] password: ') })
  await write('')
  term.input(MARK + '\r')
  await write('')
  expect(vi.mocked(kite.sendAdminInput).mock.calls).toEqual([['adm_x', MARK + '\r']])
  expect(w.get('[data-testid="admin-line"]').text()).toBe('请在上面输入这台电脑的登录密码，输完按回车')
  const buffer = Array.from({ length: term.buffer.active.length }, (_, i) => term.buffer.active.getLine(i)?.translateToString(true) ?? '').join('\n')
  expect(buffer).toContain('[sudo] password:')
  expect(buffer).not.toContain(MARK)

  // 执行中与结束后：终端只读（按键直接丢弃），状态行文字变、节点与按钮原地不动；结束后「取消执行」位置留空。
  const lines: string[] = []
  for (const state of ['running', 'succeeded'] as const) {
    await w.setProps({ admin: admin(state) })
    term.input(MARK)
    lines.push(w.get('[data-testid="admin-line"]').text())
    expect(shapeOf()).toBe(shapeBefore)
  }
  expect(lines).toEqual(['已确认，正在执行…', '已完成'])
  expect(vi.mocked(kite.sendAdminInput)).toHaveBeenCalledTimes(1)
  expect(w.get('[data-testid="admin-cancel"]').classes()).toContain('ad-off')
  expect(w.get('[data-testid="admin-transit"]').text()).toBe('密码经过云鸢服务器转交给这台电脑，云鸢不保存。')

  // C3 网页持久化和控制台都没有这串按键。
  await flushPromises()
  expect(JSON.stringify([stored, logged])).not.toContain(MARK)
  const sessionEntries = Object.keys(sessionStorage).map((key) => [key, sessionStorage.getItem(key)])
  expect(JSON.stringify(sessionEntries)).not.toContain(MARK)
  // 关闭弹框：告诉 relay 一次；被别处接走（收到 detached）之后再关，不再发。
  w.unmount()
  expect(vi.mocked(kite.sendAdminClose).mock.calls).toEqual([['adm_x']])
  const second = mount(AdminTerminalDialog, { props: { machineName: 'lgt-pc', admin: admin('awaiting_password') }, global: { stubs: { teleport: true } } })
  await flushPromises()
  vi.mocked(kite.onAdminDetached).mock.calls.at(-1)![1]()
  second.unmount()
  expect(vi.mocked(kite.sendAdminClose)).toHaveBeenCalledTimes(1)
})
