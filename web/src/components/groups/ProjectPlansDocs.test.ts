// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { installTestAuth } from '../../test/auth.fixture'
import ProjectPlansDocs from './ProjectPlansDocs.vue'

vi.mock('vue-router', async (orig) => ({ ...(await orig<object>()), useRoute: () => ({ query: {} }), useRouter: () => ({ replace: vi.fn() }) }))
afterEach(() => vi.unstubAllGlobals())

const PAGE = 30
const all = Array.from({ length: 70 }, (_, i) => ({ planId: `p${i}`, project: `项目${i % 3}`, title: `文档${i}`, version: 1, savedAt: '2026-12-01T00:00:00Z', from: { kind: 'web' } }))

it('项目文档超过一页：滚到底才取下一页，不重不漏，到底后不再请求；筛选能找到后面几页的', async () => {
  installTestAuth()
  const asked: (string | null)[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: string) => {
    const url = new URL(input, 'http://kite.test')
    const one = url.pathname.match(/\/plans\/(.+)$/)
    if (one) return new Response(JSON.stringify({ ...all.find((p) => p.planId === one[1]), markdown: '正文' }))
    const after = url.searchParams.get('after')
    asked.push(after)
    const from = Number(after ?? 0)
    return new Response(JSON.stringify({ plans: all.slice(from, from + PAGE), next: from + PAGE < all.length ? String(from + PAGE) : '' }))
  }))
  const open = async () => {
    const w = mount(ProjectPlansDocs)
    const el = w.get('[data-testid="plans-scroll"]').element
    // 每行 30 高、可视 300：一页铺得满，筛到只剩几行时铺不满。
    Object.defineProperty(el, 'clientHeight', { value: 300 })
    Object.defineProperty(el, 'scrollHeight', { get: () => el.querySelectorAll('.ppd-doc').length * 30 })
    await flushPromises()
    const titles = () => w.findAll('.ppd-t').map((x) => x.text())
    const bottom = async () => { el.scrollTop = el.scrollHeight - 300; await w.get('[data-testid="plans-scroll"]').trigger('scroll'); await flushPromises() }
    return { w, titles, bottom }
  }
  const { w, titles, bottom } = await open()
  expect(asked).toEqual([null])
  expect(titles()).toHaveLength(PAGE)
  await bottom()
  await bottom()
  await bottom()
  expect(asked).toEqual([null, '30', '60'])
  expect(titles().sort()).toEqual(all.map((p) => p.title).sort())
  w.unmount()

  const again = await open()
  await again.w.get('.ppd-q').setValue('文档69')
  await flushPromises()
  expect(again.titles()).toEqual(['文档69'])
  again.w.unmount()
})
