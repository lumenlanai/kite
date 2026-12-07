// @vitest-environment jsdom
// 对话页每轮结束的分隔线（XKW6 追加 2）：做完写「结束时间 · 用时」，被停下 / 没做成 / 对话结束也在原文前加结束时间；
// 没有结束时间（旧数据）只写原来的内容。结束时间按运行环境的本地时区，期望值用同一个函数算。
import { afterEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import { locale } from '../../i18n'
import ChatView from './ChatView.vue'
import type { ChatEntry } from './chatTypes'
import { turnEndTime } from './chatTurnTime'

const END = Date.now() - 5 * 60_000
const user = (seq: number): ChatEntry => ({ kind: 'user', id: `u${seq}`, seq, turn: seq, text: `第 ${seq} 句`, attachments: [], source: 'terminal', sender: { kind: 'user', name: '' } }) as ChatEntry
const turn = (seq: number, over: Partial<Extract<ChatEntry, { kind: 'turn' }>>): ChatEntry => ({ kind: 'turn', id: `t${seq}`, seq, turn: seq - 1, state: 'done', ...over }) as ChatEntry

let layout: ReturnType<typeof installFakeLayout> | null = null
function lines(entries: ChatEntry[]) {
  layout = installFakeLayout({ height: 600, width: 1280, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  const w = mount(ChatView, {
    attachTo: document.body,
    props: { agent: 'Claude Code', load: 'ready', loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: async (id: string) => ({ sessionId: 's', actionId: id, ok: false, reason: 'ended' }), entries },
    global: { stubs: { RouterLink: true } },
  })
  return w
}
afterEach(() => {
  layout?.restore()
  layout = null
  locale.value = 'zh'
  document.body.innerHTML = ''
})

describe('每轮结束的分隔线', () => {
  it.each(['zh', 'en'] as const)('%s：做完 / 停下 / 没做成 / 对话结束前面加结束时间，缺结束时间只写原文', async (lang) => {
    locale.value = lang
    const w = lines([
      user(1), turn(2, { durationMs: 6000, endedAt: END }),
      user(3), turn(4, { state: 'interrupted', endedAt: END }),
      user(5), turn(6, { endReason: 'cli_exit', endedAt: END }),
      user(7), turn(8, { state: 'ended', endedAt: END }),
      user(9), turn(10, { durationMs: 6000 }),
    ])
    await flushPromises()
    const at = turnEndTime(END, Date.now(), lang)!
    const got = w.findAll('[data-testid="chat-turn-end"] span').map((s) => ({ text: s.text(), title: s.attributes('title') }))
    const zh = lang === 'zh'
    expect(got.map((g) => g.text)).toEqual([
      `${at.label} · ${zh ? '用时 6 秒' : 'Took 6s'}`,
      `${at.label} · ${zh ? '已停止' : 'Stopped'}`,
      `${at.label} · ${zh ? '这一轮没有完成' : "This turn didn't finish"}`,
      `${at.label} · ${zh ? '已结束' : 'Ended'}`,
      zh ? '用时 6 秒' : 'Took 6s',
    ])
    expect(got.slice(0, 4).every((g) => g.title === at.title)).toBe(true)
    expect(got[4]!.title).toBeUndefined()
    expect(got.some((g) => g.text.includes('1970'))).toBe(false)
  })
})
