// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import type { SessionDelivery } from '../../api/session'
import type { Session } from '../../wire/view'
import { useAttachments } from '../../composables/useAttachments'
import { kite } from '../../api/ws'
import { useStagedStore } from '../../stores/staged'
import { parseSlashCommand } from '../../util/shellCommand'
import type { ConvCommand, SessionCommandResponse } from '../../wire/events'
import slashCases from '../../../../wire/testdata/slash_command_cases.json'
import ChatPane from './ChatPane.vue'
import SessionCommandDialog from './SessionCommandDialog.vue'

const postStaged = vi.fn()
const listMessages = vi.fn()
const putDraftCalls = vi.fn()
vi.mock('../../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../../api/convApi')>()),
  listMessages: (...a: unknown[]) => listMessages(...a),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => {
    putDraftCalls(d.text)
    return { text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }
  },
}))
vi.mock('../../api/stagedApi', async (orig) => ({
  ...(await orig<typeof import('../../api/stagedApi')>()),
  getStaged: async () => ({ ok: false, reason: 'unavailable' }),
  postStaged: (...a: unknown[]) => postStaged(...a),
}))

vi.mock('../../api/attachments', async (orig) => ({
  ...(await orig<typeof import('../../api/attachments')>()),
  uploadSessionAttachment: async () => ({ root: '/ws/proj', path: '.kite-uploads/shot.png', name: 'shot.png' }),
}))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const claude = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session
let w: VueWrapper
let router: Router

async function open(features: string[], slashCommands?: string[], commands?: ConvCommand[]) {
  w?.unmount()
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items: [], epoch: 'e1', rev: 0, lastSeq: 0, live: null, olderSeq: 0,
    support: { vendor: 'claude-code', version: '1', supported: true, features, ...(slashCommands ? { slashCommands } : {}), ...(commands ? { commands } : {}) }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  } as never
  router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:page(.*)*', component: { template: '<div />' } }] })
  await router.push('/sessions/s1')
  w = mount(ChatPane, { props: { session: claude }, global: { stubs: STUBS, plugins: [router] }, attachTo: document.body })
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
}
async function type(text: string) {
  ;(w.get('textarea').element as HTMLTextAreaElement).value = text
  await w.get('textarea').trigger('input')
}
const mode = () => w.find('[data-testid="chat-composer-slash-mode"]')

beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
  locale.value = 'zh'
  postStaged.mockReset()
  putDraftCalls.mockReset()
  postStaged.mockImplementation(async (_s: string, body: { id: string; text: string }) => {
    const delivery = { sessionId: 's1', deliveryId: body.id, text: body.text, source: 'web', state: 'inflight', outcome: '', attempts: 1, createdAt: new Date().toISOString(), updatedAt: new Date().toISOString() } as SessionDelivery
    listMessages.mockResolvedValue({ items: [delivery], pendingDeliveryCount: 0 })
    return { ok: true, result: 'sent', delivery }
  })
  listMessages.mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
})
afterEach(() => {
  w?.unmount()
  useAttachments({ session: () => 's1' }).clear('s1')
  vi.useRealTimers()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

// 斜杠命令（判据 C6，P4=B）：斜杠形正文进斜杠模式，模式行是浮层、只说明怎么处理；任何斜杠形正文都能发，不置灰、不改发送的正文。
it('输入框里的斜杠命令：清单里的说「交给智能体当作命令执行」，不在清单的说「会原样发给智能体」，都能发；不是斜杠形的不进模式；提示是浮层', async () => {
  await open(['conv.nav.v1', 'conv.shell.v1', 'conv.slash.v1'], ['compact'])
  await type('/compact')
  expect(mode().text()).toContain('斜杠命令')
  expect(mode().text()).toContain('交给智能体当作命令执行')
  expect(mode().attributes('data-verified')).toBe('true')
  // 模式行是浮层容器的子节点，不在输入框容器的文档流里（真实几何由视觉门量）。
  expect(mode().element.parentElement?.className).toContain('ccp-mode')
  expect(w.get('[data-testid="chat-send"]').attributes('disabled')).toBeUndefined()

  await type('/clear')
  expect(mode().text()).toContain('会原样发给智能体，由它自己处理')
  expect(mode().attributes('data-verified')).toBe('false')
  expect(w.get('[data-testid="chat-send"]').attributes('disabled')).toBeUndefined()
  await w.get('[data-testid="chat-send"]').trigger('click')
  await flushPromises()
  expect(postStaged.mock.calls.map((c) => (c[1] as { text: string }).text)).toEqual(['/clear'])

  // 对话没声明斜杠命令（旧版本）：清单里的名字也按「原样发出」说明，照样能发。
  await open(['conv.nav.v1', 'conv.shell.v1'])
  await type('/compact')
  expect(mode().text()).toContain('会原样发给智能体，由它自己处理')
  expect(w.get('[data-testid="chat-send"]').attributes('disabled')).toBeUndefined()

  // 不是斜杠形：路径开头、多行、带附件，都照普通消息，不出斜杠模式行。
  await type('/home/you/a.txt 看看')
  expect(mode().exists()).toBe(false)
  await type('/compact\n再说')
  expect(mode().exists()).toBe(false)
  const file = new File(['png'], 'shot.png', { type: 'image/png' })
  Object.defineProperty(w.get('[data-testid="chat-composer-file"]').element, 'files', { value: [file], configurable: true })
  await w.get('[data-testid="chat-composer-file"]').trigger('change')
  await flushPromises()
  await type('/compact')
  expect(mode().exists()).toBe(false)

  // 英文界面同样说明（前面带过的附件先清掉，带附件不进斜杠模式）。
  useAttachments({ session: () => 's1' }).clear('s1')
  locale.value = 'en'
  await open(['conv.nav.v1', 'conv.shell.v1', 'conv.slash.v1'], ['compact'])
  await type('/clear')
  expect(mode().text()).toContain('Slash command')
  expect(mode().text()).toContain('Sent to the agent as typed; the agent handles it')
  expect(mode().text()).not.toMatch(/[一-鿿]/)
})

// 对话命令（判据 D C1/C2/C3）：DeepSeek 对话声明 conv.command.v1 + mcp。命令回车直接执行，不进排队与送达，不开模型轮次；切词与 Go 共用一张用例表。
it('对话命令：/mcp 回车直接执行（不进排队与送达）；不在清单的先拦一次再作为消息发送；其余形态照普通消息发', async () => {
  for (const c of slashCases as unknown as { text: string; name?: string; args?: string }[]) {
    expect(parseSlashCommand(c.text), c.text).toEqual(c.name === undefined ? null : { name: c.name, args: c.args })
  }
  let release: (r: SessionCommandResponse) => void = () => {}
  const run = vi.spyOn(kite, 'runSessionCommand').mockImplementation(() => new Promise((resolve) => { release = resolve }))
  const stage = vi.spyOn(useStagedStore(), 'stage')
  await open(['conv.nav.v1', 'conv.shell.v1', 'conv.command.v1'], undefined, [{ name: 'mcp', argsHint: 'server_name' }])
  const enter = async () => { await w.get('textarea').trigger('keydown', { key: 'Enter' }); await flushPromises() }
  const input = () => (w.get('textarea').element as HTMLTextAreaElement).value
  const unknown = () => w.find('[data-testid="chat-composer-command-unknown"]')

  // 清单里的命令：浮层说明；回车走命令入口，命令返回前再按回车不发第二次；输入框清空，弹框列出服务；排队 / 草稿送出 / 送达都没碰。
  await type('/mcp')
  expect(mode().text()).toContain('回车直接执行 /mcp，不会发给模型')
  putDraftCalls.mockClear()
  await enter(); await enter()
  expect(run).toHaveBeenCalledTimes(1)
  expect(run).toHaveBeenCalledWith('s1', '/mcp')
  release({ reqId: 'r1', sessionId: 's1', state: 'ok', command: 'mcp', args: '', mcp: { servers: [{ name: 'lumenlan', transport: 'http', source: 'kite', state: 'connected' }, { name: 'board', transport: 'http', source: 'app', state: 'not_connected', reason: 'app_unavailable' }] } })
  await flushPromises()
  expect(input()).toBe('')
  expect(w.findComponent(SessionCommandDialog).props('open')).toBe(true)
  expect(document.body.textContent).toContain('这个对话经云鸢接入的 MCP 服务')
  expect(document.body.textContent).toContain('lumenlan')
  // 没连上的应用指到「设置 · 插件」，按钮就在这个对话上打开它。
  expect(document.body.textContent).toContain('可以到「设置 · 插件」重新连接后新开对话')
  document.querySelector<HTMLElement>('[data-testid="session-command-go"]')!.click(); await flushPromises()
  expect(router.currentRoute.value.fullPath).toBe('/sessions/s1?settings=plugins')
  expect(stage).not.toHaveBeenCalled()
  expect(postStaged).not.toHaveBeenCalled()
  expect(putDraftCalls).not.toHaveBeenCalled()

  // 不在清单（含区分大小写的 /MCP）：回车先拦一次，浮层列出可用命令与「作为消息发送」；正文一改就收起；原样再回车才当消息发。
  run.mockClear()
  await type('/MCP')
  await enter()
  expect(unknown().text()).toContain('这个对话没有 /MCP 命令')
  expect(unknown().text()).toContain('/mcp')
  await type('/foo x')
  expect(unknown().exists()).toBe(false)
  await enter()
  expect(unknown().text()).toContain('这个对话没有 /foo 命令')
  expect(run).not.toHaveBeenCalled()
  expect(stage).not.toHaveBeenCalled()
  await w.get('[data-testid="chat-composer-command-send"]').trigger('click'); await flushPromises()
  expect(postStaged.mock.calls.map((c) => (c[1] as { text: string }).text)).toEqual(['/foo x'])

  // 普通形态：首字符不是 /、多行、路径、空命令名，都直接走送达。
  for (const text of ['请解释 /mcp', '/mcp\n第二行', '/home/you/a.txt 看看', '/ mcp']) {
    await type(text); await enter()
  }
  expect(postStaged.mock.calls.map((c) => (c[1] as { text: string }).text)).toEqual(['/foo x', '请解释 /mcp', '/mcp\n第二行', '/home/you/a.txt 看看', '/ mcp'])
  expect(run).not.toHaveBeenCalled()

  // 带附件的 /mcp 不算命令。
  const file = new File(['png'], 'shot.png', { type: 'image/png' })
  Object.defineProperty(w.get('[data-testid="chat-composer-file"]').element, 'files', { value: [file], configurable: true })
  await w.get('[data-testid="chat-composer-file"]').trigger('change'); await flushPromises()
  await type('/mcp'); await enter()
  expect(run).not.toHaveBeenCalled()
  expect(postStaged.mock.calls.at(-1)?.[1]).toMatchObject({ text: '/mcp' })
})
