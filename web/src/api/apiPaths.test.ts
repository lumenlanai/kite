// REST 客户端路径的形态门。
//
// `config.apiBase` 本身就是 relay 的 v1 基址（生产 `/api` 经 nginx 落到 `/v1`，dev 由 vite 代理改写）。
// apiBase 已含 /v1，接口路径再加这个前缀会导致生产请求 404。开发 mock 可能遮住问题。
// 该测试检查源码中的路径表达式，以覆盖 mock 路径不会触发的问题。
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it, vi } from 'vitest'

const apiDir = join(__dirname)

describe('REST 客户端路径不得再拼 /v1 前缀', () => {
  it('src/api 下没有任何 apiBase}/v1 写法，也没有把 /v1 开头的路径作为参数传给请求函数', () => {
    const offenders: string[] = []
    for (const f of readdirSync(apiDir)) {
      if (!f.endsWith('.ts') || f.endsWith('.test.ts')) continue
      const src = readFileSync(join(apiDir, f), 'utf8')
      // 第二、三条抓「path 参数里带 /v1」：call('GET', '/v1/…')、pathname === '/v1/…'（apiBase 已含 /v1，拼出来是 /v1/v1/…）。
      if (/apiBase\}\/v1\b/.test(src) || /apiBase\s*\+\s*['"`]\/v1\b/.test(src) || /,\s*['"`]\/v1\b/.test(src) || /===\s*['"`]\/v1\b/.test(src)) offenders.push(f)
    }
    expect(offenders).toEqual([])
  })

  it('隧道四条接口与自动的接口在真模式下打到 apiBase 直下的路径', async () => {
    vi.resetModules()
    vi.doMock('./config', () => ({ config: { apiBase: '/api', mock: false } }))
    vi.doMock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
    const calls: string[] = []
    const fetchMock = vi.fn(async (url: string) => {
      calls.push(url)
      const cap = (files: string) => ({ carrier: 'oneshot', files, tools: true, cost: false, model: false, effort: false, resume: false })
      const machines = [{ machineId: 'm1', name: 'PC-A', online: true, agents: [{ agent: 'codex', agentCap: cap('readOnly'), writeCap: cap('write') }, { agent: 'old', agentCap: cap('readOnly') }],
        otherAgents: [{ agent: 'opencode', writeCap: cap('write'), readOnlyReason: 'no_read_only' }, { agent: 'goose', writeReason: 'no_unattended_write', readOnlyReason: 'no_read_only' }] }]
      return { ok: true, json: async () => ({ tunnels: [], enabled: true, ports: [], status: 'ok', asks: [], ...(url.endsWith('/bots/options') ? { machines } : {}) }) } as Response
    })
    vi.stubGlobal('fetch', fetchMock)
    const api = await import('./debugTunnels')
    await api.listDebugTunnels()
    await api.listListeningPorts('m1')
    await api.openDebugTunnel('m1', 5173, { path: '/x' })
    await api.reenterDebugTunnel('t1')
    await api.closeDebugTunnel('t1')
    expect(calls).toEqual([
      '/api/debug-tunnels',
      '/api/machines/m1/listening-ports',
      '/api/machines/m1/debug-tunnels',
      '/api/debug-tunnels/t1/ticket',
      '/api/debug-tunnels/t1',
    ])
    // 自动的接口：列表 / 选项 / 新建 / 暂停 / 删除 / 时区，实际 URL 落在 /api/bots…、/api/account/timezone，不出现 /v1。
    calls.length = 0
    const bots = (await import('./bots')).botsApi
    await bots.list()
    // 每家能选哪一档：[能只看, 能改, 不能改的原因, 不能只看的原因]；没报这一项的（要先更新）整项为空。
    expect((await bots.options()).machines[0]!.agents.map((a) => [a.agent, !!a.cap, a.write && [a.write.cap?.files, a.write.reason, a.write.readOnlyReason]])).toEqual([
      ['codex', true, ['write', undefined, undefined]], ['old', true, undefined],
      ['opencode', false, ['write', undefined, 'no_read_only']], ['goose', false, [undefined, 'no_unattended_write', 'no_read_only']],
    ])
    await bots.create({} as never, 'k1')
    await bots.pause('bot_a')
    await bots.confirmDelete('bot_a', 'tok_1')
    await bots.setTimezone('Asia/Shanghai')
    expect(calls).toEqual(['/api/bots', '/api/bots/options', '/api/bots', '/api/bots/bot_a/pause', '/api/bots/bot_a/delete', '/api/account/timezone'])
    vi.unstubAllGlobals()
    vi.doUnmock('./config')
    vi.doUnmock('@lumenlanai/kite-web/auth')
  })

  it('「等你决定」的页面类接口：列表带 kind、打开 / 不用看了走 /decisions/:id，不再碰 /debug-asks', async () => {
    vi.resetModules()
    vi.doMock('./config', () => ({ config: { apiBase: '/api', mock: false } }))
    vi.doMock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
    const calls: Array<[string, string | undefined, string | undefined]> = []
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      calls.push([url, init?.method, init?.body as string | undefined])
      return { ok: true, status: 200, json: async () => ({ decisions: [], kinds: ['ask', 'view'], tunnel: null, status: 'ok' }) } as Response
    }))
    const api = await import('./decisions')
    const inbox = await api.listInbox()
    await api.listEndedViews()
    await api.openDecision('vw_1', 'k1')
    await api.dismissDecision('vw_1')
    expect(inbox.viewsSupported).toBe(true)
    expect(calls).toEqual([
      ['/api/decisions?status=pending&kind=all', 'GET', undefined],
      ['/api/decisions?status=all&kind=view', 'GET', undefined],
      ['/api/decisions/vw_1/open', 'POST', JSON.stringify({ idempotencyKey: 'k1' })],
      ['/api/decisions/vw_1/dismiss', 'POST', undefined],
    ])
    vi.unstubAllGlobals()
    vi.doUnmock('./config')
    vi.doUnmock('@lumenlanai/kite-web/auth')
  })

  it('响应里没有 kinds 就是旧版本：照样返回提问，viewsSupported=false', async () => {
    vi.resetModules()
    vi.doMock('./config', () => ({ config: { apiBase: '/api', mock: false } }))
    vi.doMock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ decisions: [{ id: 'd1' }] }) }) as Response))
    const api = await import('./decisions')
    const inbox = await api.listInbox()
    expect(inbox.viewsSupported).toBe(false)
    expect(inbox.decisions).toHaveLength(1)
    vi.unstubAllGlobals()
    vi.doUnmock('./config')
    vi.doUnmock('@lumenlanai/kite-web/auth')
  })
})
