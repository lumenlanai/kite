// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { installTestAuth } from '../../test/auth.fixture'

import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, disposePinia, setActivePinia, type Pinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import { locale, t } from '../../i18n'
import { chatSwitchMessages } from '../../i18n/chatSwitch'
import { chatMessages } from '../../i18n/chat'
import { useAttachments } from '../../composables/useAttachments'
import { dismissToast, useToasts } from '../../composables/useToast'
import { config } from '../../api/config'
import { convKey, useConvStore } from '../../stores/conv'
import { useFleetStore } from '../../stores/fleet'
import { useAuthStore } from '../../stores/auth'
import { useAgentReadinessStore } from '../../stores/agentReadiness'
import { useSessionStore } from '../../stores/session'
import type { AgentReadiness } from '../../wire/events'
import type { Machine, Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import ok from './__fixtures__/model-options-ok.json'
import reading from './__fixtures__/model-options-reading.json'
import failed from './__fixtures__/model-options-failed.json'

vi.mock('../../api/attachments', async (orig) => ({
  ...(await orig<typeof import('../../api/attachments')>()),
  uploadSessionAttachment: async () => ({ root: '/work/kite', path: '.kite-uploads/shot.png', name: 'shot.png' }),
}))

// C11/C12: real ChatPane + switch card + HTTP boundary; fixtures are compared to relay output.
const session = { id: 's-options', machineId: 'PC-model-options', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true, workspace: '/work/kite', runtimeOptions: { model: 'gpt-6.1-sol', effort: 'high' }, switchModel: { available: true } } as unknown as Session
let pinia: Pinia
let pane: VueWrapper | undefined
let layout: ReturnType<typeof installFakeLayout>
let response: unknown
let modelGets: number
let rereads: number
let release: ((value: Response) => void) | undefined
let hang: boolean
const machine = { id: session.machineId, online: true, agents: [{ name: 'codex', vendor: 'codex', state: 'idle' }], supportedAgents: [{ name: 'codex', vendor: 'codex', display: 'Codex', installed: true, version: 'codex-cli 0.167.0' }] } as Machine
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const pop = () => document.querySelector('[data-testid="switch-pop"]') as HTMLElement
async function open() { await pane!.get('[data-testid="chat-model"]').trigger('click'); await flushPromises(); await vi.advanceTimersByTimeAsync(0) }
async function mountPane() {
  pane = mount(ChatPane, { props: { session }, attachTo: document.body, global: { plugins: [pinia], stubs: { ChatStaged: true, ChatRecordBar: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true } } })
  await flushPromises()
}
function seed() {
  useFleetStore().machines = [structuredClone(machine)]
  const conv = useConvStore(); vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey(session.id, 'live')] = { items: [], epoch: 'options', rev: 0, lastSeq: 0, live: null, olderSeq: 0, support: { vendor: 'codex', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0, newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null }
}

beforeEach(() => installTestAuth('fixture-owner'))

beforeEach(() => {
  vi.useFakeTimers()
  pinia = createPinia(); setActivePinia(pinia)
  layout = installFakeLayout({ height: 800, width: 1440, gutterWidth: 200, rowHeight: () => 40 })
  locale.value = 'zh'; config.mock = false
  modelGets = 0; rereads = 0; hang = false; response = ok; release = undefined
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    if (url.endsWith('/model-options')) {
      modelGets++
      if (hang) return new Promise<Response>((resolve) => { release = resolve })
      return response === 503 ? json({}, 503) : json(response)
    }
    if (url.endsWith('/run-options') && init?.method === 'POST') { rereads++; response = ok; return json({ status: 'ok' }) }
    return json({ items: [], rev: 0, text: '', support: { supported: true, vendor: 'codex', version: '1' } })
  }))
  seed()
})
afterEach(() => {
  pane?.unmount(); pane = undefined
  disposePinia(pinia); layout.restore(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals(); document.body.innerHTML = ''
})
it('C11 请求在途及 daemon 读取中保留当前模型，不说不能选，读完给出档位', async () => {
  hang = true
  await mountPane(); await open()
  expect(pop().textContent).toContain('gpt-6.1-sol')
  expect(pop().textContent).toContain(chatSwitchMessages.zh.optionsLoading)
  expect(pop().textContent).not.toContain(t('newSession.effort.none'))
  release!(json(reading)); hang = false; await flushPromises()
  expect(pop().textContent).toContain(chatSwitchMessages.zh.optionsLoading)
  expect(pop().textContent).not.toContain(t('newSession.effort.none'))
  useFleetStore().snapshotSeq = 1
  useFleetStore().machines[0]!.supportedAgents![0]!.modelsReadAt = '2026-11-12T02:00:00Z'
  await vi.advanceTimersByTimeAsync(500); await flushPromises()
  expect(pop().querySelector('[role="slider"]')).not.toBeNull()
  expect(pop().textContent).not.toContain(chatSwitchMessages.zh.optionsLoading)
})
it('C11 只有明确读完且没有档位时才说不能选', async () => {
  const body = structuredClone(ok) as { effortOptions: { agent: string; companion: string[] }[] }
  body.effortOptions.find((r) => r.agent === 'codex')!.companion = []
  response = body
  await mountPane(); await open()
  expect(pop().textContent).toContain(t('newSession.effort.none'))
  expect(pop().textContent).not.toContain(chatSwitchMessages.zh.optionsLoading)
})
it('C11 网络失败及目录落后说明原因，重新读取只发一次 POST 并重取', async () => {
  response = 503
  await mountPane(); await open()
  expect(pop().textContent).toContain(chatSwitchMessages.zh.optionsFailed)
  expect(pop().textContent).not.toContain(t('newSession.effort.none'))
  response = failed
  ;(pop().querySelector('[data-testid="switch-options-reread"]') as HTMLButtonElement).click()
  await flushPromises(); await vi.advanceTimersByTimeAsync(500); await flushPromises()
  expect(rereads).toBe(1); expect(modelGets).toBe(2)
  // A later daemon failure uses its recorded reason and keeps its previous models selectable.
  response = failed; useFleetStore().snapshotSeq = 1
  useFleetStore().machines[0]!.supportedAgents![0]!.modelsReadAt = '2026-11-12T02:01:00Z'
  await vi.advanceTimersByTimeAsync(500); await flushPromises()
  expect(pop().textContent).toContain(chatSwitchMessages.zh.optionsCatalogStale.replace('{agent}', 'Codex'))
  expect(pop().querySelectorAll('[data-testid="switch-pop-model"]').length).toBeGreaterThan(1)
  // 金样本的目录项没有 group / provider：一个组都没有，不出现契约之外的小标题。
  expect(pop().querySelectorAll('[data-testid="model-pick-group-name"]')).toHaveLength(0)
})
it('C11 中英四态文案可见，不泄漏状态码', async () => {
  for (const lang of ['zh', 'en'] as const) {
    if (lang === 'en') { disposePinia(pinia); pinia = createPinia(); setActivePinia(pinia); seed() }
    locale.value = lang; response = 503
    await mountPane(); await open()
    const words = chatSwitchMessages[lang]
    expect(pop().textContent).toContain(words.optionsFailed)
    expect(pop().textContent).toContain(words.optionsRetry)
    ;(pop().querySelector('[data-testid="switch-options-reread"]') as HTMLButtonElement).click()
    await flushPromises(); response = failed
    await vi.advanceTimersByTimeAsync(500); await flushPromises()
    expect(pop().textContent).toContain(words.optionsCatalogStale.replace('{agent}', 'Codex'))
    const fleet = useFleetStore(); fleet.snapshotSeq = 1
    const login = structuredClone(failed); login.modelOptions.find((r) => r.agent === 'codex')!.reason = 'needs_login'
    response = login; fleet.machines[0]!.supportedAgents![0]!.version = 'codex-cli login'
    await vi.advanceTimersByTimeAsync(500); await flushPromises()
    expect(pop().textContent).toContain(t('modelRead.needsLogin', { agent: 'Codex' }))
    expect(pop().textContent).not.toContain('{agent}')
    const updating = structuredClone(failed)
    updating.modelOptions.find((r) => r.agent === 'codex')!.readState = 'reading'
    response = updating
    fleet.machines[0]!.supportedAgents![0]!.version = 'codex-cli updating'
    await vi.advanceTimersByTimeAsync(500); await flushPromises()
    expect(pop().textContent).toContain(words.optionsUpdating)
    expect(pop().querySelector('[role="slider"]')).not.toBeNull()
    response = reading; fleet.machines[0]!.supportedAgents![0]!.version = 'codex-cli reading'
    await vi.advanceTimersByTimeAsync(500); await flushPromises()
    expect(pop().textContent).toContain(words.optionsLoading)
    expect(pop().textContent).not.toContain(t('newSession.effort.none'))
    expect(pop().textContent).not.toMatch(/catalog_stale|readState|modelsReading/)
    pane!.unmount(); pane = undefined
  }
})
it('C12 第二次打开共用缓存，快照版本变化去抖后只重取一次', async () => {
  await mountPane(); await open()
  expect(modelGets).toBe(1)
  await open(); await open()
  expect(modelGets).toBe(1)
  response = 503 // a refresh failure keeps the already usable list without a new error banner
  const fleet = useFleetStore(); fleet.snapshotSeq = 1
  fleet.machines[0]!.supportedAgents![0]!.version = 'codex-cli 0.168.0'
  fleet.machines[0]!.supportedAgents![0]!.modelsReading = true
  await vi.advanceTimersByTimeAsync(500); await flushPromises()
  expect(modelGets).toBe(2)
  expect(pop().querySelectorAll('[data-testid="switch-pop-model"]').length).toBeGreaterThan(1)
  expect(pop().textContent).not.toContain(chatSwitchMessages.zh.optionsFailed)
  // 机群每来一帧（markSame、只改 metrics 的增量）都不重取；只有模型清单签名变了才重取一次
  fleet.applySnapshot({ agentsSplit: true, machines: [JSON.parse(JSON.stringify(fleet.machines[0])) as Machine], sessions: [], online: 1, running: 0, pending: 0 })
  for (let i = 0; i < 5; i++) fleet.markSame()
  for (let i = 0; i < 3; i++) fleet.applyDelta({ machines: [{ id: machine.id, lastSeen: `2026-11-12T03:00:0${i}Z`, metrics: { cpuPercent: 10 + i, memUsedPercent: 20, diskUsedPercent: 30, at: `2026-11-12T03:00:0${i}Z` } }] })
  await vi.advanceTimersByTimeAsync(1000); await flushPromises()
  expect(modelGets).toBe(2)
  fleet.machines[0]!.supportedAgents![0]!.modelsReadAt = '2026-11-12T02:05:00Z'
  await vi.advanceTimersByTimeAsync(500); await flushPromises()
  expect(modelGets).toBe(3)
  const auth = useAuthStore()
  auth.user = { id: 'another-account' } as NonNullable<typeof auth.user>
  response = { modelOptions: [], effortOptions: [] }
  await flushPromises(); await open(); await open()
  expect(pop().querySelectorAll('[data-testid="switch-pop-model"]')).toHaveLength(1)
})
it('B C3 发不了图时图片不进附件也不在输入区另起提示行；翻转时移出一次；翻回后可以再加', async () => {
  const acp = (imageConn?: boolean) => ({ ...session, transport: 'acp', runtimeOptions: { model: 'gpt-6.1-sol', imageConn } }) as unknown as Session
  const att = useAttachments({ session: () => session.id })
  const toasts = () => useToasts().items.value.map((x) => x.message)
  for (const x of [...useToasts().items.value]) dismissToast(x.id)
  const addImage = async () => {
    const box = pane!.get('[data-testid="chat-composer-file"]')
    Object.defineProperty(box.element, 'files', { value: [new File(['png'], 'shot.png', { type: 'image/png' })], configurable: true })
    await box.trigger('change'); await flushPromises()
  }
  pane = mount(ChatPane, { props: { session: acp(false) }, attachTo: document.body, global: { plugins: [pinia], stubs: { ChatStaged: true, ChatRecordBar: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true } } })
  await flushPromises()
  const box = () => pane!.get('[data-testid="chat-composer"]').element
  const before = box().children.length
  // 原因一：加图片时这个对话已经发不了图（页面没看到翻转）→ 图片不进附件，浮层说明，输入区没有多出一行。
  await addImage()
  expect(att.items.value).toHaveLength(0)
  expect(toasts()).toEqual([chatMessages.zh.imageNotAdded])
  expect(pane!.find('[data-testid="chat-composer-image-note"]').exists()).toBe(false)
  expect(box().children.length).toBe(before)
  // 能发 → 图片照常进附件；翻成不能发 → 已有图片移出，只弹一次「移出」浮层。
  await pane!.setProps({ session: acp(true) }); await addImage()
  expect(att.items.value).toHaveLength(1)
  await pane!.setProps({ session: acp(false) }); await flushPromises()
  expect(att.items.value).toHaveLength(0)
  expect(toasts().filter((m) => m === chatMessages.zh.imageRemovedAfterSwitch)).toHaveLength(1)
  expect(box().children.length).toBe(before)
  // 亲眼看到翻转之后再加图片 → 原因二的说法（换回原模型就能发）。
  await addImage()
  expect(toasts().at(-1)).toBe(chatMessages.zh.imageBlockedAfterSwitch)
  // 翻回能发：记忆清掉，图片又能加进来。
  await pane!.setProps({ session: acp(true) }); await addImage()
  expect(att.items.value).toHaveLength(1)
  att.clear(session.id)
})
it('带 choices 的对话，小卡清单来自对话自报的取值（DeepSeek 单列表按厂商分小标题）、换模型只提交模型；没有 choices 的团队 DeepSeek 仍带落档深度', async () => {
  const acp = (extra: object) => ({ ...session, transport: 'acp', tui: false, ...extra }) as unknown as Session
  const remount = async (s: Session) => {
    pane?.unmount()
    pane = mount(ChatPane, { props: { session: s }, attachTo: document.body, global: { plugins: [pinia], stubs: { ChatStaged: true, ChatRecordBar: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true } } })
    await flushPromises(); await open()
  }
  const switchBody = async (row: number) => {
    ;(pop().querySelectorAll('[data-testid="switch-pop-model"]')[row] as HTMLElement).click(); await flushPromises()
    pane!.findAllComponents(ConfirmDialog).find((c) => c.props('open'))!.vm.$emit('confirm'); await flushPromises()
    const sent = vi.mocked(fetch).mock.calls.filter(([url]) => String(url).endsWith('/switch')).at(-1)!
    return JSON.parse(String(sent[1]!.body))
  }
  const runtimeOptions = (choices: object) => ({ model: 'm1', effort: 'high', choices })
  // DeepSeek：对端给了厂商与厂商显示名，单列表以厂商作小标题、两个模型都直接可点；不去读机器清单。
  await remount(acp({ agent: 'deepseek', vendor: 'deepseek-harness', runtimeOptions: runtimeOptions({ models: [{ value: 'm1', provider: 'a', providerLabel: 'Alpha' }, { value: 'm2', provider: 'b', providerLabel: 'Beta' }], efforts: [{ value: 'high' }] }) }))
  expect([...pop().querySelectorAll('[data-testid="model-pick-group-name"]')].map((e) => e.textContent)).toEqual(['Alpha', 'Beta'])
  expect(pop().querySelectorAll('[data-testid="switch-pop-model"]')).toHaveLength(2)
  expect(modelGets).toBe(0)
  // agy：平铺，显示对端给的名字，选另一个模型只提交模型；输入框按钮与小卡同名，不用就绪清单里的写法。
  useAgentReadinessStore().results[`${session.machineId}\nagy`] = { version: 1, checkId: 'c1', machineId: session.machineId, agent: 'agy', checkedAt: 1, expiresAt: Number.MAX_SAFE_INTEGER, ready: true, items: [], catalog: { digest: 'd', default: { model: 'm1', effort: 'high' }, models: [{ id: 'm1', label: 'Catalog M1' }] } } as unknown as AgentReadiness
  await remount(acp({ agent: 'agy', vendor: 'antigravity', runtimeOptions: runtimeOptions({ models: [{ value: 'm1', label: 'Gemini 4 Carbon' }, { value: 'm2', label: 'Gemini 4 Silicon' }], efforts: [{ value: 'low' }, { value: 'high' }] }) }))
  const rows = [...pop().querySelectorAll('[data-testid="switch-pop-model"]')]
  expect(rows.map((r) => r.textContent)).toEqual([expect.stringContaining('Gemini 4 Carbon'), expect.stringContaining('Gemini 4 Silicon')])
  const button = pane!.get('[data-testid="chat-model"]').text()
  expect(button).toContain('Gemini 4 Carbon')
  expect(button).not.toContain('Catalog M1')
  expect(await switchBody(1)).toEqual({ model: 'm2', acknowledgeQualityImpact: true })
  // 没有 choices 的 acp 对话（团队 DeepSeek、旧接入程序）：照旧读机器清单，换模型时原深度不在档位里就落到最近的一档。
  await remount(acp({ runtimeOptions: { model: 'gpt-6.1-sol', effort: 'max' } }))
  expect(await switchBody(1)).toEqual({ model: 'gpt-6-astra', effort: 'xhigh', acknowledgeQualityImpact: true })
})
it('F-MCP-J8 两项设置一起没生效：浮层写明是哪两项并带「查看」，打开的模型小卡末尾是这两行', async () => {
  await mountPane()
  for (const x of [...useToasts().items.value]) dismissToast(x.id)
  useSessionStore().applyEvent({ type: 'session.unapplied', payload: { sessionId: session.id, unappliedOptions: ['permission', 'effort'],
    unappliedDetails: [{ code: 'permission', reason: 'not_supported' }, { code: 'effort', reason: 'version_too_old' }] } } as never)
  await flushPromises()
  const [item] = useToasts().items.value
  expect(item.message).toBe('有 2 项设置没生效：权限设置、思考深度')
  expect(item.action?.label).toBe('查看')
  item.action!.run(); await flushPromises(); await vi.advanceTimersByTimeAsync(0)
  expect([...pop().querySelectorAll('[data-testid="unapplied-row"]')].map((e) => e.textContent)).toEqual(['没生效：权限设置（这个智能体不支持）', '没生效：思考深度（这台电脑上的版本太旧）'])
})
