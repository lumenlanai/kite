// @vitest-environment jsdom
// 进了一边外壳后，浏览器空闲时才把另一边外壳的代码取下来；减少动态效果、省流量时不取。
import { nextTick, ref } from 'vue'
import { afterEach, expect, it, vi } from 'vitest'
import type { ShellKind } from './shellKind'
import { preloadOtherShell } from './shellPreload'

function setup({ reduce = false, saveData = false } = {}) {
  const idle: Array<() => void> = []
  vi.stubGlobal('requestIdleCallback', (cb: () => void) => idle.push(cb))
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: reduce && q.includes('reduced-motion') }))
  Object.defineProperty(navigator, 'connection', { value: { saveData }, configurable: true })
  const shell = ref<ShellKind>('gate')
  const narrow = ref(false)
  const creator = vi.fn(() => Promise.resolve())
  const consoleShell = vi.fn(() => Promise.resolve())
  preloadOtherShell(() => shell.value, () => narrow.value, { creator, console: consoleShell })
  return { idle, shell, narrow, creator, console: consoleShell }
}
afterEach(() => {
  vi.unstubAllGlobals()
  delete (navigator as { connection?: unknown }).connection
})

it('进了一边外壳，空闲回调里才取另一边的代码、每边只取一次；减少动态效果或省流量时不取', async () => {
  const s = setup()
  expect(s.idle).toHaveLength(0)
  s.shell.value = 'console'
  await nextTick()
  expect(s.creator).not.toHaveBeenCalled()
  expect(s.idle).toHaveLength(1)
  s.idle.shift()!()
  expect(s.creator).toHaveBeenCalledTimes(1)
  s.shell.value = 'creator'
  await nextTick()
  s.idle.shift()!()
  expect(s.console).toHaveBeenCalledTimes(1)
  s.shell.value = 'console'
  await nextTick()
  s.shell.value = 'creator'
  await nextTick()
  expect(s.idle).toHaveLength(0)
  expect(s.creator).toHaveBeenCalledTimes(1)
  expect(s.console).toHaveBeenCalledTimes(1)

  // 窄屏：手机应用页上取创作台；窄屏创作台的「开发」是手机应用页，不取控制台。
  const n = setup()
  n.narrow.value = true
  n.shell.value = 'zhaoye'
  await nextTick()
  n.idle.shift()!()
  expect(n.creator).toHaveBeenCalledTimes(1)
  n.shell.value = 'creator'
  await nextTick()
  expect(n.idle).toHaveLength(0)
  expect(n.console).not.toHaveBeenCalled()

  // 系统要求减少动态效果、或浏览器开了省流量时不取。
  for (const opt of [{ reduce: true }, { saveData: true }]) {
    const r = setup(opt)
    r.shell.value = 'console'
    await nextTick()
    r.shell.value = 'creator'
    await nextTick()
    expect(r.idle).toHaveLength(0)
    expect(r.creator).not.toHaveBeenCalled()
    expect(r.console).not.toHaveBeenCalled()
    vi.unstubAllGlobals()
  }
})
