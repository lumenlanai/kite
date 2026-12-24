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
  return { ...real, botsApi: { update: vi.fn(), create: vi.fn(), previewTimezone: vi.fn(), setTimezone: vi.fn() } }
})
import { botsApi } from '../../api/bots'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import { useToasts } from '../../composables/useToast'
import { botTimeZone } from './botTime'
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
afterEach(() => { document.body.innerHTML = ''; vi.useRealTimers(); vi.restoreAllMocks(); localStorage.clear(); botTimeZone.value = '' })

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

  it('电脑上的文件：默认只看；选可以改才显示警告并照选的提交；不能选的写原因，换过去退回只看', async () => {
    vi.mocked(botsApi.update).mockResolvedValue({ ...bot, rev: 4 })
    mountWith('codex')
    const m = pc('m1', 'PC-A')
    const both = m.agents[1]!.caps!.automation
    const write = { ...both!, files: 'write' as const }
    const agent = (name: string, automation: typeof both, automationWrite?: AgentCaps['automationWrite']) => ({ ...m.agents[1]!, name, vendor: name, caps: { ...m.agents[1]!.caps!, automation, automationWrite } })
    useFleetStore().machines = [{ ...m, agents: [agent('codex', both, { cap: write }), agent('claude-code', both), agent('opencode', undefined, { cap: write, readOnlyReason: 'no_read_only' }), agent('goose', undefined, { reason: 'no_unattended_write', readOnlyReason: 'no_read_only' }), agent('antigravity', both, { reason: 'no_unattended_write' }), agent('kimi', both, { reason: 'not_a_known_code' })] }]
    await flushPromises()
    const el = <T extends HTMLElement = HTMLElement>(id: string) => document.body.querySelector<T>(`[data-testid="bot-form-${id}"]`)!
    const radios = () => [el<HTMLInputElement>('files-view'), el<HTMLInputElement>('files-write')]
    const shown = (id: string) => !el(id).classList.contains('hid')
    const pickAgent = async (i: number) => {
      document.body.querySelector<HTMLButtonElement>('button[aria-label^="智能体"]')!.click()
      await flushPromises()
      const o = [...document.body.querySelectorAll<HTMLElement>('[role="option"]')][i]!
      o.click()
      await flushPromises()
      return o
    }
    expect(radios().map((x) => [x.checked, x.disabled])).toEqual([[true, false], [false, false]])
    expect([shown('files-warn'), shown('files-why')]).toEqual([false, false])
    radios()[1]!.click()
    await flushPromises()
    expect(shown('files-warn')).toBe(true)
    expect(el('files-warn').textContent).toContain('可能有安全风险：它会直接改动或删除这台电脑上的文件、运行命令，过程中不再问你。')
    document.body.querySelector<HTMLButtonElement>('[data-testid="bot-form-notify"]')!.click()
    await flushPromises()
    el('notify-opt-issues').click()
    await flushPromises()
    el('save').click()
    await flushPromises()
    const input = vi.mocked(botsApi.update).mock.calls[0]![2]
    expect([input.files, input.deliver]).toEqual(['write', { decide: true, notify: true, notifyWhen: 'issues' }])
    // 别的去向都去掉、只留「不通知结果」也能保存。
    ;[...document.body.querySelectorAll<HTMLLabelElement>('.bf-checks label')].find((x) => x.textContent!.trim() === '等你决定')!.querySelector('input')!.click()
    document.body.querySelector<HTMLButtonElement>('[data-testid="bot-form-notify"]')!.click()
    await flushPromises()
    el('notify-opt-never').click()
    await flushPromises()
    el('save').click()
    await flushPromises()
    expect(vi.mocked(botsApi.update).mock.calls[1]?.[2].deliver).toEqual({ decide: false, notify: false, notifyWhen: 'never' })
    // 电脑上的云鸢没更新：退回只看，写明要先更新。
    await pickAgent(1)
    expect(radios().map((x) => [x.checked, x.disabled])).toEqual([[true, false], [false, true]])
    expect([shown('files-warn'), el('files-why').textContent]).toEqual([false, 'PC-A 上的云鸢要先更新，才能选「可以改文件、运行命令」。'])
    // 只能「可以改」的不替用户选，选了才能保存。
    await pickAgent(2)
    expect(radios().map((x) => [x.checked, x.disabled])).toEqual([[false, true], [false, false]])
    expect(el('files-why').textContent).toBe('这个智能体没法保证只看不改，所以不能选「只看不改」。')
    expect(el<HTMLButtonElement>('save').disabled).toBe(true)
    // 两档都不能用的整个置灰，点了不选中；只能看的写原因；不认识的码用通用说法，不露出码。
    const goose = await pickAgent(3)
    expect([goose.getAttribute('aria-disabled'), goose.querySelector('small')!.textContent]).toEqual(['true', '不能用于自动任务'])
    goose.parentElement!.querySelector<HTMLElement>('[data-i="4"]')!.click()
    await flushPromises()
    expect(radios().map((x) => [x.checked, x.disabled])).toEqual([[true, false], [false, true]])
    expect(el('files-why').textContent).toBe('在自动任务里只能查看，不能改文件。')
    await pickAgent(5)
    expect(el('files-why').textContent).toBe('这个智能体暂时不能选这一项。')
    expect(document.body.textContent).not.toContain('not_a_known_code')
  })

  it('两台本人在线电脑，选项没读到，下拉仍列出两台，选第二台后保存', async () => {
    vi.mocked(botsApi.create).mockResolvedValue({ ...bot, botId: 'bot_new', machineId: 'm2' })
    useBotsStore().options = null
    useBotsStore().optionsFailed = true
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

  it('这台设备的时区和账号的不一样：提示一次、不自动改；选了新时区列出影响，保存才提交；旧服务端没有入口', async () => {
    vi.useFakeTimers({ now: new Date('2026-12-22T12:00:00Z'), toFake: ['Date'] })
    vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockReturnValue({ timeZone: 'America/Los_Angeles' } as Intl.ResolvedDateTimeFormatOptions)
    const el = (id: string) => document.body.querySelector<HTMLElement>(`[data-testid="${id}"]`)
    const click = async (id: string) => { el(id)!.click(); await flushPromises() }
    const open = async (zone: string, timezoneSet?: boolean) => {
      document.body.innerHTML = ''
      const w = mountWith('codex')
      botTimeZone.value = zone
      useBotsStore().options = { ...useBotsStore().options!, timezone: zone, timezoneSet }
      await flushPromises()
      return w
    }
    // 连着旧服务端：没有「更改」，也不提示。
    let w = await open('UTC')
    expect([el('bot-form-tz-change'), el('timezone-mismatch')]).toEqual([null, null])
    w.unmount()
    // 时区一样：有「更改」，不提示。
    w = await open('America/Los_Angeles', true)
    expect(el('bot-form-tz-change')!.textContent).toContain('更改')
    expect(el('timezone-mismatch')).toBeNull()
    w.unmount()

    w = await open('UTC', true)
    expect(el('timezone-mismatch')!.textContent).toContain('这台设备在洛杉矶（UTC−8），和这里的时区不一样。')
    await click('timezone-mismatch-keep')
    expect(el('timezone-mismatch')).toBeNull()
    w.unmount()
    w = await open('UTC', true)
    expect(el('timezone-mismatch')).toBeNull()
    expect(document.body.querySelector('.bf-tzdot.on')).not.toBeNull()
    expect(botsApi.setTimezone).not.toHaveBeenCalled()

    vi.mocked(botsApi.previewTimezone).mockResolvedValue({ affected: [{ id: 'b1', name: '上线提醒', nextAt: null }, { id: 'b2', name: '每日汇总', nextAt: '2026-12-23T17:00:00Z' }], affectedTotal: 5 })
    vi.mocked(botsApi.setTimezone).mockResolvedValue({ tz: 'America/Los_Angeles', rescheduled: 1 })
    await click('bot-form-tz-change')
    expect(botsApi.previewTimezone).not.toHaveBeenCalled()
    await click('timezone-here')
    expect(vi.mocked(botsApi.previewTimezone).mock.calls).toEqual([['America/Los_Angeles']])
    expect(el('timezone-effect')!.textContent).toContain('保存后，5 个已开启的自动会按新时区重新安排：')
    expect([...el('timezone-effect')!.querySelectorAll('li')].map((x) => x.textContent!.trim())).toEqual(['上线提醒时间已过，不会再运行', '每日汇总下次 12/23 09:00'])
    expect(botsApi.setTimezone).not.toHaveBeenCalled()
    locale.value = 'en'
    await click('timezone-save')
    expect(vi.mocked(botsApi.setTimezone).mock.calls).toEqual([['America/Los_Angeles', 'user']])
    expect(useToasts().items.value.at(-1)!.message).toBe('Time zone changed to Los Angeles (UTC−8). 1 automation was rescheduled.')
    expect(el('timezone-dialog')).toBeNull()
    expect(document.body.querySelector('.bf-tzdot.on')).toBeNull()
    // 重新安排的和不会再运行的分开说。
    const changed = { zh: '时区已改为洛杉矶（UTC−8）', en: 'Time zone changed to Los Angeles (UTC−8).' }
    for (const [lang, rescheduled, expired, want] of [
      ['zh', 3, 0, '，3 个自动已重新安排'],
      ['zh', 2, 1, '，2 个自动已重新安排，1 个时间已过、不会再运行'],
      ['zh', 0, 1, '，1 个自动时间已过、不会再运行'],
      ['en', 2, 1, ' 2 automations were rescheduled. 1 will not run because its time has passed.'],
      ['en', 1, 2, ' 1 automation was rescheduled. 2 will not run because their times have passed.'],
      ['en', 0, 1, ' 1 automation will not run because its time has passed.'],
      ['en', 0, 2, ' 2 automations will not run because their times have passed.'],
    ] as const) {
      locale.value = lang
      botTimeZone.value = 'UTC'
      vi.mocked(botsApi.setTimezone).mockResolvedValue({ tz: 'America/Los_Angeles', rescheduled, expired })
      await flushPromises()
      await click('bot-form-tz-change')
      await click('timezone-here')
      await click('timezone-save')
      expect(useToasts().items.value.at(-1)!.message).toBe(changed[lang] + want)
    }
    w.unmount()
  })
})
