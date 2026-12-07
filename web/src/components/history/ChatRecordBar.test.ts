// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import ChatRecordBar from './ChatRecordBar.vue'
import { locale } from '../../i18n'
import { useContainersStore } from '../../stores/containers'
import { useWebCapsStore } from '../../stores/webCaps'
import type { Session } from '../../wire/view'

const api = vi.hoisted(() => ({ start: vi.fn(async () => ({ containerId: 'c1', name: '我的容器', agent: 'deepseek-harness', channel: 'platform', purpose: 'interactive', state: 'starting', blocksCharged: 0, machineId: 'm1' })) }))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock('../../api/history', async (orig) => ({ ...(await orig<typeof import('../../api/history')>()), fetchContinue: async () => ({ available: false, reason: 'machine_offline' }) }))
vi.mock('../../api/containers', async (orig) => ({ ...(await orig<typeof import('../../api/containers')>()), startContainer: api.start }))

const session = { id: 's1', machineId: 'm1', endedAt: '2026-11-23T01:00:00Z' } as unknown as Session
afterEach(() => { document.body.innerHTML = ''; locale.value = 'zh' })

describe('云电脑上已结束对话的记录栏', () => {
  it('云电脑关机后写「已关机」并给「开机并继续」，点了请求开机；开着且是最后一个对话时说一声还开着并给「现在关机」', async () => {
    const pinia = createPinia()
    useWebCapsStore(pinia).apply({ containerPower: true })
    const ctr = useContainersStore(pinia)
    ctr.reset([{ containerId: 'c1', name: '我的容器', agent: 'deepseek-harness', channel: 'platform', purpose: 'interactive', state: 'stopped', blocksCharged: 0, machineId: 'm1' }])
    const w = mount(ChatRecordBar, { props: { session, canContinue: true }, global: { plugins: [pinia] } })
    await flushPromises()
    expect(w.get('[data-testid="chat-record-ctr"]').text()).toBe('「我的容器」已关机。')
    await w.get('[data-testid="chat-record-power-continue"]').trigger('click')
    await flushPromises()
    expect(api.start).toHaveBeenCalledWith('c1')
    expect(w.get('[data-testid="chat-record-ctr"]').text()).toBe('正在开机，好了会接着这段对话…')
    // 开好后现查说接不上：如实说，并给「新开对话」。
    ctr.reset([{ ...ctr.list[0]!, state: 'idle' }])
    await flushPromises()
    expect(w.get('[data-testid="chat-record-cant-resume"]').text()).toBe('这段对话接不上了，「我的容器」已经开好，可以新开一个。新开对话')
    w.unmount()
    // 开着、这是最后一个对话：说一声还开着。
    const on = mount(ChatRecordBar, { props: { session, canContinue: true }, global: { plugins: [pinia] } })
    await flushPromises()
    expect(on.get('[data-testid="chat-record-still-on"]').text()).toBe('「我的容器」还开着，空闲 1 小时后自动关机。现在关机')
    on.unmount()
  })
})
