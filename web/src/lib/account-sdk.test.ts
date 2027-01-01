// @vitest-environment jsdom
// 网页账号会话的静默续期：到期前换票成功不打扰；暂时连不上（断网 / 5xx）只在后台退避重试、不登出；
// 账号服务明确说会话没了 / 已断开才掉线，并带上原因。夹具用账号服务真实回执形态 {code,msg,error:{code,message,type}}。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { AccountSDK, RenewError } from './account-sdk'

const USER = { id: 'u1', nickname: 'Lin', avatarUrl: '', role: 'user', adminLevel: '' }
const reply = (status: number, body: unknown) => ({ ok: status >= 200 && status < 300, status, headers: { get: () => null }, text: async () => JSON.stringify(body) })
const token = (accessToken: string) => reply(200, { code: 0, msg: 'ok', data: { accessToken, expiresIn: 900 } })
const refuse = (status: number, code?: string) => reply(status, { code: -1, msg: '失败', ...(code ? { error: { code, message: '失败', type: 'x' } } : {}) })

// 登录一次（首张票 t1），之后每次 session/token 依次取队列里的回执；Error 表示网络异常。
async function signedIn(renewals: (Error | ReturnType<typeof reply>)[]) {
  const queue = [token('t1'), ...renewals]
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (!url.endsWith('/v1/auth/session/token')) return reply(200, { code: 0, msg: 'ok', data: USER })
    const next = queue.shift()
    if (!next) throw new TypeError('Failed to fetch')
    if (next instanceof Error) throw next
    return next
  }))
  const onUnauthorized = vi.fn()
  const onRenewTrouble = vi.fn()
  const sdk = new AccountSDK({ baseURL: 'https://account.test', product: 'kite', onUnauthorized, onRenewTrouble })
  await expect(sdk.bootstrap()).resolves.toBe(true)
  return { sdk, onUnauthorized, onRenewTrouble }
}
// 走到定时器到点并让后续的异步续期跑完。
const advance = async (ms: number) => {
  await vi.advanceTimersByTimeAsync(ms)
  for (let i = 0; i < 50; i++) await Promise.resolve()
}

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  localStorage.clear()
})

it('到期前静默续期成功：用户不变、不掉线、新票生效', async () => {
  const { sdk, onUnauthorized, onRenewTrouble } = await signedIn([token('t2')])
  const tokens: string[] = []
  sdk.onAccessToken((v) => tokens.push(v))
  const user = sdk.currentUser()
  await advance(840_000)
  expect(sdk.currentAccessToken()).toBe('t2')
  expect(sdk.currentUser()).toBe(user)
  expect([onUnauthorized.mock.calls, onRenewTrouble.mock.calls]).toEqual([[], []])
  await sdk.logout()
  expect(tokens).toEqual(['t1', 't2'])
})

it('断网 / 账号服务暂时不可用只在后台重试：不登出，连续 3 次起提示一次，恢复后收起', async () => {
  const { sdk, onUnauthorized, onRenewTrouble } = await signedIn([
    new TypeError('Failed to fetch'),
    refuse(503, 'session_store_unavailable'),
    new TypeError('Failed to fetch'),
    new TypeError('Failed to fetch'), // 留给下面这次主动取票
    token('t2'),
  ])
  const user = sdk.currentUser()
  await advance(840_000) // 第 1 次失败，5 秒后重试
  await advance(5_000) // 第 2 次失败，15 秒后重试
  expect(onRenewTrouble).not.toHaveBeenCalled()
  await advance(15_000) // 第 3 次失败：提示一次，30 秒后重试
  expect(onRenewTrouble.mock.calls).toEqual([['degraded']])
  await expect(sdk.ensureAccessToken()).rejects.toBeInstanceOf(RenewError)
  await advance(30_000)
  expect(onRenewTrouble.mock.calls).toEqual([['degraded'], ['recovered']])
  expect([sdk.currentUser(), sdk.currentAccessToken()]).toEqual([user, 't2'])
  expect(onUnauthorized).not.toHaveBeenCalled()
})

it.each([
  ['会话已失效', refuse(401, 'session_missing')],
  ['旧服务端不带错误码的 401', refuse(401)],
])('续期被明确拒绝才掉线（%s）：清掉用户并以「会话」通知', async (_name, rejection) => {
  const { sdk, onUnauthorized } = await signedIn([rejection])
  await advance(840_000)
  expect(onUnauthorized.mock.calls).toEqual([['session']])
  expect([sdk.currentUser(), sdk.currentAccessToken(), sdk.lastFailure()]).toEqual([null, null, 'session'])
})

it('本人在账号中心断开了云鸢：以「已断开」通知，退出后不再自动回登录', async () => {
  const { sdk, onUnauthorized } = await signedIn([refuse(401, 'product_disconnected')])
  expect(sdk.hadSignedIn()).toBe(true)
  await advance(840_000)
  expect(onUnauthorized.mock.calls).toEqual([['disconnected']])
  expect(sdk.lastFailure()).toBe('disconnected')
  await sdk.logout()
  expect(sdk.hadSignedIn()).toBe(false)
})
