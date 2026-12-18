// @vitest-environment jsdom
import { flushPromises, shallowMount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { getWorkflow } from '../../api/workflows'
import { locale } from '../../i18n'
import { useWorkflowPushStore } from '../../stores/workflowPush'
import WorkflowRunPanel from './WorkflowRunPanel.vue'

const live = vi.hoisted(() => ({ status: 'executing' }))
vi.mock('../../api/workflows', async (orig) => ({
  ...(await orig<object>()),
  getWorkflow: vi.fn(async (id: string) => ({
    run: { id, title: '发布准备', goal: '完成发布', status: live.status, template: { name: '标准' }, machineId: 'm1', repo: '/w/kite', planRevision: 1, tasks: [], createdAt: '2026-12-18T00:00:00Z', updatedAt: '2026-12-18T00:00:00Z', version: 1 },
    events: [],
  })),
}))

const hide = (v: boolean) => {
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => v })
  document.dispatchEvent(new Event('visibilitychange'))
}
beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
  locale.value = 'zh'
  live.status = 'executing'
  vi.mocked(getWorkflow).mockClear()
})
afterEach(() => {
  hide(false)
  vi.useRealTimers()
})

it('兜底隐藏时不读、可见时三分钟一次，推送照常立即读，终态后不再兜底', async () => {
  const w = shallowMount(WorkflowRunPanel, { props: { runId: 'wf_1' } })
  try {
    await flushPromises()
    expect(getWorkflow).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(180_000)
    expect(getWorkflow).toHaveBeenCalledTimes(2)
    hide(true)
    await vi.advanceTimersByTimeAsync(600_000)
    expect(getWorkflow).toHaveBeenCalledTimes(2)
    hide(false)
    await flushPromises()
    expect(getWorkflow).toHaveBeenCalledTimes(3)
    useWorkflowPushStore().updated({ runId: 'wf_1', status: 'executing', version: 2 })
    await flushPromises()
    expect(getWorkflow).toHaveBeenCalledTimes(4)
    live.status = 'completed'
    useWorkflowPushStore().updated({ runId: 'wf_1', status: 'completed', version: 3 })
    await flushPromises()
    expect(getWorkflow).toHaveBeenCalledTimes(5)
    await vi.advanceTimersByTimeAsync(600_000)
    expect(getWorkflow).toHaveBeenCalledTimes(5)
  } finally {
    w.unmount()
  }
})
