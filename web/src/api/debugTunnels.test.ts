// @vitest-environment jsdom
import { beforeEach, expect, it } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'

import { locale } from '../i18n'
import { fakeTeamBackend } from '../test/teamBackend'
import { openDebugTunnel } from './debugTunnels'

beforeEach(() => installTestAuth())

beforeEach(() => {
  locale.value = 'zh'
})

it('开调试隧道失败：端口用完 / 每人上限 / 没见过的码，都按码出人话，界面上不漏出码；中英文各自完整', async () => {
  const reply = { code: 'tunnel.ports_exhausted', status: 503 }
  fakeTeamBackend({ 'POST /machines/:id/debug-tunnels': () => ({ status: reply.status, body: { code: reply.code } }) })
  const fail = async () => (await openDebugTunnel('mc_1', 3000).then(() => null, (e: Error) => e))!.message

  const ports = await fail()
  expect(ports).toBe('调试页都占满了，关掉不用的再试，或请管理员加大。')
  reply.code = 'tunnel.member_limit'
  reply.status = 429
  const limit = await fail()
  expect(limit).toBe('你同时开的调试页太多了，先关掉几个。')
  reply.code = 'tunnel.some_future_code'
  reply.status = 500
  const unknown = await fail()
  expect(unknown).not.toContain('tunnel.')
  expect(new Set([ports, limit, unknown]).size).toBe(3)

  locale.value = 'en'
  reply.code = 'tunnel.member_limit'
  reply.status = 429
  expect(await fail()).not.toMatch(/[一-鿿]/)
})
