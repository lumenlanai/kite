// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { config } from '../api/config'
import { installTestAuth } from '../test/auth.fixture'
import { useAuthzStore } from '../stores/authz'
import { useFleetStore } from '../stores/fleet'
import type { Machine } from '../wire/view'
import AuthzView from './AuthzView.vue'

vi.mock('vue-router', async (orig) => ({ ...(await orig<object>()), useRoute: () => ({ query: {} }) }))
afterEach(() => { vi.unstubAllGlobals(); document.body.innerHTML = '' })

// 从页面点到请求发出：操作密码 5 分钟内免重输时服务端直接放行，所以这里的接口一律成功，只靠确认框拦误点。
it('临时接入转常设：先确认谁控制谁、范围与期限；取消不提交，确认才提交一次', async () => {
  config.mock = false
  installTestAuth()
  const promoted: unknown[] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    if (String(url).includes('/delegations/promote')) promoted.push(JSON.parse(String(init?.body)))
    const body = String(url).includes('/attach-links') ? { attachLinks: [{ controllerMachine: 'm_a', targetMachine: 'm_b' }], total: 1 } : {}
    return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }))
  setActivePinia(createPinia())
  useFleetStore().machines = [{ id: 'm_a', displayName: '工作室' }, { id: 'm_b' }] as Machine[]
  const w = mount(AuthzView, { props: { embedded: true }, attachTo: document.body })
  await useAuthzStore().loadAttachLinks()
  await flushPromises()
  const box = () => document.body.querySelector<HTMLElement>('[data-testid="promote-confirm"]')
  const promote = () => w.get('[data-testid="attach-link-promote"]').trigger('click')

  await promote()
  for (const part of ['工作室 ▶ 一台电脑', '执行命令', '长期有效，直到你撤销']) expect(box()!.textContent).toContain(part)
  expect(box()!.textContent).not.toMatch(/m_a|m_b/)
  box()!.querySelector<HTMLElement>('.cd-cancel')!.click()
  await flushPromises()
  expect(box()).toBeNull()
  expect(promoted).toEqual([])

  await promote()
  box()!.querySelector<HTMLElement>('.cd-confirm')!.click()
  await flushPromises()
  expect(promoted).toEqual([{ controllerMachine: 'm_a', targetMachine: 'm_b' }])
  w.unmount()
})
