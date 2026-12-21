// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import type { AgentCaps, BotView } from '../../wire/events'
import type { Machine } from '../../wire/view'

// 新建 / 编辑弹框：能力行、模型下拉、「能用的服务」、花费区都按所选智能体上报的能力走；提交的载荷是接口要的形状。
vi.mock('../../api/bots', async (orig) => {
  const real = await orig<typeof import('../../api/bots')>()
  return { ...real, botsApi: { update: vi.fn(), create: vi.fn() } }
})
import { botsApi } from '../../api/bots'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import BotEditDialog from './BotEditDialog.vue'

const cap = { carrier: 'oneshot', files: 'readOnly', resume: false, effort: false } as const
/** 电脑上报的智能体能力（生产形状：必填项齐全，可选项按家给）。 */
const caps = {
  dispatchable: true, resume: true, joinRunningTurn: true, status: 'full', permissionModes: ['bypassPermissions', 'default', 'plan'],
  unattendedWrite: true, imageGenerate: false, secretDelivery: true, acp: false,
} as const satisfies Partial<AgentCaps>
const bot: BotView = {
  botId: 'bot_b', name: '清理旧分支', brief: '每周五列出合入超过 14 天的远端分支。', triggers: [{ kind: 'weekly', time: '17:00', weekdays: [5] }], machineId: 'm1', agent: 'codex', workdir: '~/work/kite',
  offline: 'skip', services: [], deliver: { decide: true, notify: true }, limits: { runUsdMicros: 0, monthUsdMicros: 0, runMinutes: 20, monthRuns: 10 },
  state: 'enabled', running: false, monthUsdMicros: 0, monthRuns: 2, costReported: false, waitingConfirms: 0, machineOnline: true, rev: 3, createdAt: '2026-12-01T00:00:00Z', updatedAt: '2026-12-01T00:00:00Z',
}
const services = [{ id: 'github', name: 'GitHub' }]
const display = [
  { name: 'claude-code', vendor: 'claude', display: 'Claude Code', installed: true },
  { name: 'codex', vendor: 'codex', display: 'Codex', installed: true },
]
/** 机群快照里的一台电脑：电脑与智能体取这一份，不再取自动化选项。 */
function pc(id: string, displayName: string, extra: Partial<Machine> = {}): Machine {
  return {
    id, displayName, online: true, pending: 0, owned: true, supportedAgents: display,
    agents: [
      { name: 'claude-code', vendor: 'claude', state: 'idle', caps: { ...caps, permissionModes: [...caps.permissionModes], automation: { ...cap, tools: true, cost: true, model: true } } },
      { name: 'codex', vendor: 'codex', state: 'idle', caps: { ...caps, permissionModes: ['default'], joinRunningTurn: false, automation: { ...cap, tools: false, cost: false, model: false } } },
    ],
    ...extra,
  }
}
function mountWith(agent: string) {
  const st = useBotsStore()
  // 这台电脑上报的名字表：模型下拉写显示名，取值仍是原值。
  useFleetStore().machines = [pc('m1', 'PC-A', { supportedAgents: [{ ...display[0]!, modelLabels: { Sonnet: 'Sonnet 5.5' } }, display[1]!] })]
  st.options = {
    machines: [{ machineId: 'm1', name: 'PC-A', online: true, agents: [
      { agent: 'claude-code', label: 'Claude Code', models: ['Sonnet'], cap: { ...cap, tools: true, cost: true, model: true } },
      { agent: 'codex', label: 'Codex', models: [], cap: { ...cap, tools: false, cost: false, model: false } },
    ] }],
    groups: [], services, events: [], timezone: 'Asia/Shanghai',
  }
  return mount(BotEditDialog, { attachTo: document.body, props: { open: true, bot: { ...bot, agent, model: agent === 'claude-code' ? 'Sonnet' : undefined } } })
}
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh'; vi.clearAllMocks() })
afterEach(() => { document.body.innerHTML = '' })

describe('自动编辑弹框', () => {
  it('不报花费、不能用服务、不能选模型的家：花费区换成时长与次数，服务与模型下拉禁用，载荷按接口形状提交', async () => {
    vi.mocked(botsApi.update).mockResolvedValue({ ...bot, rev: 4 })
    const w = mountWith('codex')
    await flushPromises()
    const text = document.body.textContent ?? ''
    expect(text).toContain('Codex 不报花费，改按时长和次数封顶')
    expect(text).toContain('这个智能体用不了这些服务。')
    const boxes = [...document.body.querySelectorAll<HTMLInputElement>('[data-testid="bot-form-service"]')]
    expect(boxes).toHaveLength(2)
    expect(boxes.every((x) => x.disabled)).toBe(true)
    expect(document.body.querySelector<HTMLButtonElement>('button[aria-label^="模型"]')!.disabled).toBe(true)
    ;(document.body.querySelector('[data-testid="bot-form-save"]') as HTMLElement).click()
    await flushPromises()
    expect(botsApi.update).toHaveBeenCalledTimes(1)
    const [id, rev, input] = vi.mocked(botsApi.update).mock.calls[0]
    expect([id, rev]).toEqual(['bot_b', 3])
    expect(input.limits).toEqual({ runUsdMicros: 0, monthUsdMicros: 0, runMinutes: 20, monthRuns: 10 })
    expect(input.services).toEqual([])
    expect(input.model).toBeUndefined()
    expect(w.emitted('saved')).toHaveLength(1)
  })

  it('报花费、能用服务的家：按金额封顶，服务可勾，模型下拉可选，写显示名、提交原值', async () => {
    vi.mocked(botsApi.update).mockResolvedValue({ ...bot, rev: 4 })
    mountWith('claude-code')
    await flushPromises()
    expect(document.body.textContent).not.toContain('不报花费')
    const boxes = [...document.body.querySelectorAll<HTMLInputElement>('[data-testid="bot-form-service"]')]
    expect(boxes.map((x) => x.disabled)).toEqual([true, false])
    const picker = document.body.querySelector<HTMLButtonElement>('button[aria-label^="模型"]')!
    expect(picker.disabled).toBe(false)
    expect(picker.textContent).toContain('Sonnet 5.5')
    ;(document.body.querySelector('[data-testid="bot-form-save"]') as HTMLElement).click()
    await flushPromises()
    expect(vi.mocked(botsApi.update).mock.calls[0]![2].model).toBe('Sonnet')
  })

  it('两台本人在线电脑，选项没读到，下拉仍列出两台，选第二台后保存', async () => {
    vi.mocked(botsApi.create).mockResolvedValue({ ...bot, botId: 'bot_new', machineId: 'm2' })
    useBotsStore().options = null
    useFleetStore().machines = [pc('m1', 'PC-A'), pc('m2', 'PC-B'), pc('m3', 'PC-C', { owned: false })]
    const w = mount(BotEditDialog, { attachTo: document.body, props: { open: true, bot: null } })
    await flushPromises()
    document.body.querySelector<HTMLButtonElement>('button[aria-label^="电脑"]')!.click()
    await flushPromises()
    const opts = [...document.body.querySelectorAll<HTMLElement>('[role="option"]')]
    expect(opts.map((o) => o.textContent?.trim())).toEqual(['PC-A', 'PC-B'])
    opts[1]!.click()
    await flushPromises()
    const name = document.body.querySelector<HTMLInputElement>('[data-testid="bot-form-name"]')!
    name.value = '看分支'
    name.dispatchEvent(new Event('input'))
    const brief = document.body.querySelector<HTMLTextAreaElement>('[data-testid="bot-form-brief"]')!
    brief.value = '每周五列出旧分支。'
    brief.dispatchEvent(new Event('input'))
    await flushPromises()
    ;(document.body.querySelector('[data-testid="bot-form-save"]') as HTMLElement).click()
    await flushPromises()
    expect(botsApi.create).toHaveBeenCalledTimes(1)
    const input = vi.mocked(botsApi.create).mock.calls[0][0]
    expect(input.machineId).toBe('m2')
    expect(input.agent).toBe('claude-code')
    expect(w.emitted('saved')).toHaveLength(1)
  })
})
