import { createPinia, setActivePinia } from 'pinia'
import { afterEach, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'
import { STAGED_MAX, STAGED_REJECT_REASONS, type StagedList } from '../wire/events'
import { useStagedStore } from './staged'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.unstubAllEnvs()
})

it('保留预览合并时服务端返回的暂存拒绝原因', async () => {
  installTestAuth()
  setActivePinia(createPinia())
  vi.stubEnv('DEV', false)
  const list: StagedList = {
    sessionId: 's1',
    rev: 105,
    mode: 'auto',
    max: STAGED_MAX,
    busy: true,
    sendNow: true,
    items: [
      { id: 'm1', text: '【设备接入主持】请核对日志', expandMentions: false, at: 1 },
      { id: 'm2', text: '【测试主持】结果已整理', expandMentions: true, at: 2 },
      { id: 'm3', text: '【发布主持】已更新进度', expandMentions: true, at: 3 },
      { id: 'm4', text: '【运维主持】请查看报告', expandMentions: true, at: 4 },
    ],
  }
  const store = useStagedStore()
  store.apply(list)
  const ids = list.items.map(({ id }) => id)
  const fetchStub = vi.fn()
  vi.stubGlobal('fetch', fetchStub)

  for (const error of new Set(['mixed_mentions', ...STAGED_REJECT_REASONS])) {
    fetchStub.mockResolvedValueOnce(new Response(JSON.stringify({ error, list }), { status: 409 }))
    expect(await store.previewMerge(list.sessionId, ids)).toBeNull()
    expect(store.notice[list.sessionId]).toBe(error)
  }
})
