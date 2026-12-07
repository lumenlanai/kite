import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useContainersStore } from './containers'
import type { ContainerState } from '../wire/events'

const c = (over: Partial<ContainerState>): ContainerState => ({ containerId: 'dc_1', name: 'DSH 1', agent: 'deepseek-harness', channel: 'byok', purpose: 'interactive', state: 'running', blocksCharged: 0, ...over })

// 对话区「容器准备中」提示条的关联口径：先看会话启动时带的 containerId，再看机群快照里这台机器对应的容器。
describe('容器仓：会话与容器的关联', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('先看会话绑定的 containerId，再看机器上的容器', () => {
    const s = useContainersStore()
    s.reset([c({ containerId: 'dc_1', state: 'starting' }), c({ containerId: 'dc_2', name: 'DSH 2', machineId: 'm_2' })])
    expect(s.ofSession('s_x', 'm_2')?.containerId).toBe('dc_2')
    s.bindSession('s_x', 'dc_1')
    expect(s.ofSession('s_x', 'm_2')?.containerId).toBe('dc_1')
    expect(s.ofSession('s_y')).toBeUndefined()
  })

  it('回到对话去这台容器上最近的那个', () => {
    const s = useContainersStore()
    s.reset([c({ containerId: 'dc_1', machineId: 'm_1' })])
    s.bindSession('s_new', 'dc_1')
    const sessions = [
      { id: 's_old', machineId: 'm_1', startedAt: '2030-01-01T00:00:00Z' },
      { id: 's_new', machineId: 'm_none', startedAt: '2030-01-02T00:00:00Z' },
      { id: 's_other', machineId: 'm_9', startedAt: '2030-01-03T00:00:00Z' },
    ]
    expect(s.latestSession('dc_1', sessions)).toBe('s_new')
    expect(s.latestSession('dc_none', sessions)).toBe('')
  })
})
