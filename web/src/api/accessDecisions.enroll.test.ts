import { afterEach, expect, it, vi } from 'vitest'
import { answerAccess } from './accessDecisions'

// 电脑请求接入账号：用户在网页上同意 / 拒绝时，两段请求（云鸢 + 账号服务）的顺序与「对不上就一个字都不批」。
vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok', authIssuer: () => ({ baseURL: 'https://account.test/', host: 'account.test', clientId: 'kiteapp' }) }))
vi.mock('./config', () => ({ config: { mock: false, apiBase: '/v1' } }))

const machine = { hostname: 'dev-pc', os: 'linux', platform: 'linux-x64' }
const expectBody = { clientId: 'kite-daemon', legalProduct: 'kite' }

type Reply = { status?: number; json?: unknown }
function serve(replies: Record<string, Reply>) {
  const calls: { path: string; body: unknown }[] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const path = url.replace(/^https:\/\/account\.test/, 'account:').replace(/^\/v1/, 'relay:')
    calls.push({ path, body: init?.body ? JSON.parse(init.body as string) : undefined })
    const r = replies[path] ?? {}
    const status = r.status ?? 200
    return { ok: status < 400, status, json: async () => r.json ?? {} } as Response
  }))
  return calls
}
const approveReply = { json: { userCode: 'ABCD-1234', expect: expectBody, machine } }
const detail = (over: Record<string, unknown> = {}) => ({ json: { data: { client: { clientId: 'kite-daemon' }, legalProduct: 'kite', status: 'pending', ...machine, ...over } } })

afterEach(() => vi.unstubAllGlobals())

it('同意：云鸢批准 → 账号核对 → 账号批准 → 回报结果，顺序固定', async () => {
  const calls = serve({
    'relay:/machines/enroll-requests/en_1/approve': approveReply,
    'account:/v1/auth/device/inspect': detail(),
  })
  expect(await answerAccess({ sub: 'enroll', sourceId: 'en_1' }, 'once')).toBe('ok')
  expect(calls.map((c) => c.path)).toEqual([
    'relay:/machines/enroll-requests/en_1/approve',
    'account:/v1/auth/device/inspect',
    'account:/v1/auth/device/approve',
    'relay:/machines/enroll-requests/en_1/outcome',
  ])
  expect(calls[1]!.body).toEqual({ userCode: 'ABCD-1234' })
  expect(calls[3]!.body).toEqual({ result: 'approved' })
})

it('核对不上（电脑名对不上）：账号那边一个字都不批，向云鸢回报原因，卡上可重试', async () => {
  const calls = serve({
    'relay:/machines/enroll-requests/en_2/approve': approveReply,
    'account:/v1/auth/device/inspect': detail({ hostname: 'someone-else' }),
  })
  expect(await answerAccess({ sub: 'enroll', sourceId: 'en_2' }, 'once')).toBe('refused')
  expect(calls.map((c) => c.path)).not.toContain('account:/v1/auth/device/approve')
  expect(calls.at(-1)).toEqual({ path: 'relay:/machines/enroll-requests/en_2/outcome', body: { result: 'failed', code: 'machine_mismatch' } })
})

it('拒绝：云鸢拒绝 → 账号作废这个机器码', async () => {
  const calls = serve({ 'relay:/machines/enroll-requests/en_3/reject': { json: { userCode: 'ABCD-1234' } } })
  expect(await answerAccess({ sub: 'enroll', sourceId: 'en_3' }, 'reject')).toBe('ok')
  expect(calls).toEqual([
    { path: 'relay:/machines/enroll-requests/en_3/reject', body: undefined },
    { path: 'account:/v1/auth/device/deny', body: { userCode: 'ABCD-1234' } },
  ])
})
