// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { config } from '../api/config'
import { setLocale } from '../i18n'
import { installTestAuth } from '../test/auth.fixture'
import AuditView from './AuditView.vue'

vi.mock('vue-router', async (orig) => ({ ...(await orig<object>()), useRoute: () => ({ query: {} }) }))
afterEach(() => { vi.unstubAllGlobals(); setLocale('zh') })

it('手机上的确认按结局说人话，中英文都不露内部字段', async () => {
  config.mock = false
  installTestAuth()
  // 服务端给这类记录的形状：事件码、结局、对象拼在行号里；折叠行带次数。
  const row = (result: string, extra: object = {}) => ({
    id: `record:decision.confirm:2027-01-01T00:00:00Z:ps_${result}`, kind: 'record', at: new Date().toISOString(),
    event: 'decision.confirm', category: 'authorization', origin: 'self', durationMs: 0, result, steps: 0, expandable: false, ...extra,
  })
  const entries = [row('ok'), row('denied'), row('failed'), row('ok', { id: 'group:1', kind: 'group', steps: 3, expandable: true })]
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ entries, total: 4, limit: 25, offset: 0 }),
    { status: 200, headers: { 'Content-Type': 'application/json' } })))
  const spoken = async (locale: 'zh' | 'en') => {
    setLocale(locale)
    const w = mount(AuditView, { props: { embedded: true, category: '' } })
    await flushPromises()
    expect(w.text()).not.toMatch(/decision\.confirm|digest|key=|ps_/)
    const rows = w.findAll('.au-what').map((n) => n.text())
    w.unmount()
    return rows
  }

  expect(await spoken('zh')).toEqual(['在手机上确认了一项操作', '手机上的确认没有通过', '手机上已确认，操作没有办成', '在手机上确认了一项操作 3 次'])
  expect(await spoken('en')).toEqual(['Confirmed an operation on your phone', 'A confirmation on your phone did not go through',
    'Confirmed on your phone, but the operation did not complete', 'Confirmed an operation on your phone × 3'])
})
