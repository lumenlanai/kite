import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { installAuthProvider } from '@lumenlanai/kite-web/auth'
import { InstallCodeError } from '../api/onboard'
import { useInstallCommand } from './useInstallCommand'

// 单人版「添加电脑」每签一张码都会让上一张失效，所以网页必须在浏览器内共用一张。
let posts: number
function stubInstallCodes(reply: (n: number) => { status: number; body: unknown }) {
  vi.stubGlobal('fetch', vi.fn(async () => {
    const { status, body } = reply(++posts)
    return { ok: status < 400, status, json: async () => body, text: async () => JSON.stringify(body) }
  }))
}
const issued = (n: number) => ({ status: 201, body: { command: `sh${n}`, commands: { linux: `sh${n}`, macos: `sh${n}`, windows: `ps${n}` }, expiresAt: 0, expiresInSec: 900 } })

beforeEach(() => {
  posts = 0
  installAuthProvider({ bootstrap: async () => null, login: async () => {}, logout: async () => {}, accessToken: async () => 't' })
  stubInstallCodes(issued)
})
afterEach(() => {
  useInstallCommand().consume()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

it('依次两次要命令只签一张码', async () => {
  const c = useInstallCommand()
  await c.ensure('linux')
  await c.ensure('windows')
  expect([posts, c.commands.value?.linux, c.commands.value?.windows]).toEqual([1, 'sh1', 'ps1'])
})

it('请求在途时并发再要，等同一个请求、得同一张码', async () => {
  const c = useInstallCommand()
  await Promise.all([c.ensure('linux'), c.ensure('linux'), c.regenerate('linux')])
  expect([posts, c.commands.value?.linux]).toEqual([1, 'sh1'])
})

it('点重新生成才另签一张，旧命令被新的取代', async () => {
  const c = useInstallCommand()
  await c.ensure('linux')
  await c.regenerate('linux')
  expect([posts, c.commands.value?.linux]).toEqual([2, 'sh2'])
})

it('有效期从收到响应的那一刻起算，到点算过期，再要就是新的', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  const c = useInstallCommand()
  await c.ensure('linux')
  vi.advanceTimersByTime(899_000)
  expect([c.expired.value, c.minutesLeft.value]).toEqual([false, 1])
  vi.advanceTimersByTime(2_000)
  expect(c.expired.value).toBe(true)
  await c.ensure('linux')
  expect([posts, c.expired.value, c.commands.value?.linux]).toEqual([2, false, 'sh2'])
})

it('站点没配数据库时拿到 database_required，不留命令', async () => {
  stubInstallCodes(() => ({ status: 503, body: { error: 'database_required' } }))
  const c = useInstallCommand()
  await c.ensure('linux')
  const e = c.error.value
  expect([e instanceof InstallCodeError && e.code, c.commands.value]).toEqual(['database_required', null])
})
