// @vitest-environment jsdom
import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import { readFileContent } from '../../api/files'
import type { StagedList } from '../../wire/events'
import ChatStaged from './ChatStaged.vue'
import { createRemoteImages } from './chatRemoteImages'

vi.mock('../../api/files', () => ({ readFileContent: vi.fn(async () => ({ status: 'ok', contentB64: 'AA==', mimeType: 'image/png' })), decodeFileBytes: () => new Uint8Array([0]), fetchPreviewBlob: vi.fn() }))

it('reads conversation images outside cwd and uses the reported send-now wording in both languages', async () => {
  vi.stubGlobal('URL', { createObjectURL: () => 'blob:image', revokeObjectURL: vi.fn() })
  const images = createRemoteImages(() => ({ sessionId: 's1', machineId: 'm1', root: '/w' }))
  const prior = locale.value
  try {
    images.want(['/outside/shot.png'])
    await flushPromises()
    expect(readFileContent).toHaveBeenCalledWith('m1', '/w', '/outside/shot.png', { sessionId: 's1' })
    expect(images.urlOf('/outside/shot.png')).toBe('blob:image')
    images.want(['/w/existing.svg'])
    await flushPromises()
    expect(readFileContent).toHaveBeenCalledWith('m1', '/w', 'existing.svg', {})
    const list: StagedList = { sessionId: 's1', rev: 1, max: 10, mode: 'auto', busy: true, sendNow: true, items: [{ id: 'q1', text: 'message', at: 1 }] }
    for (const lang of ['zh', 'en'] as const) {
      locale.value = lang
      const w = mount(ChatStaged, { props: { list, vendor: 'codex', loadPreview: async () => null } })
      const hints = {
        join: ['马上交给它，并进正在做的这一轮', 'Hands it over now; it joins the current turn'],
        turn_end: ['这一轮结束后第一个发出，排在其它排队消息前面', 'Sent first when this turn ends, ahead of the other queued messages'],
        terminal_queue: ['送进终端排队，不打断这一轮', 'Queues it in the terminal without stopping this turn'],
      } as const
      for (const mode of ['join', 'turn_end', 'terminal_queue'] as const) {
        await w.setProps({ list: { ...list, sendNowMode: mode } })
        expect(w.get('[data-testid="chat-staged-insert"]').attributes('title')).toBe(hints[mode][lang === 'zh' ? 0 : 1])
      }
      await w.setProps({ list: { ...list, sendNowMode: 'turn_end', sendNowInTurn: true } })
      expect(w.get('[data-testid="chat-staged-insert"]').attributes('title'))
        .toBe(lang === 'zh' ? '做完手上这一步就能看到，不打断正在做的事' : 'Read after the current step, without interrupting the work')
      w.unmount()
    }
  } finally {
    images.dispose()
    locale.value = prior
    vi.unstubAllGlobals()
  }
})
