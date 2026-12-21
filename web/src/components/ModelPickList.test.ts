// @vitest-environment jsdom
// G5 单列表选择器（新建对话的浮卡与对话中的换模型小卡同一份目录项）：小标题只取契约字段（group → providerLabel，没有就是不带标题的默认组），
// 所有模型行首屏可直接点、点选交出完整规范键；选中后的显示只写模型名，同名跨厂商写「厂商 · 模型」，两个未命名来源写「其他来源 1 / 2」。
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { ModelCatalogOption } from '../wire/modelKey'
import ModelEffortPopover from './ModelEffortPopover.vue'
import ModelPickList from './ModelPickList.vue'
import SwitchModelPop from './chat/SwitchModelPop.vue'

const body = () => document.body
const q = (id: string) => body().querySelector<HTMLElement>(`[data-testid="${id}"]`)
const all = (id: string) => [...body().querySelectorAll<HTMLElement>(`[data-testid="${id}"]`)]
const texts = (id: string) => all(id).map((e) => e.textContent)
const o = (provider: string, providerLabel: string, model: string, label: string, extra: Partial<ModelCatalogOption> = {}): ModelCatalogOption => ({ key: `${provider}/${model}`, provider, providerLabel, model, label, ...extra })
const collab = { key: 'collab', label: { zh: '协作模式', en: 'Collaboration' } }
// 线上 agy 八个模型的真实上报形状：四个 Gemini、两个 Orchestrator（带协作模式分组与规划模型）、两个 Claude。
const agy: ModelCatalogOption[] = [
  o('google', 'Google', 'gemini-4-neon', 'Gemini 4 Neon'),
  o('google', 'Google', 'gemini-4-carbon', 'Gemini 4 Carbon'),
  o('google', 'Google', 'gemini-helium', 'Gemini Helium'),
  o('google', 'Google', 'gemini-4-hydrogen', 'Gemini 4 Hydrogen'),
  o('google', 'Google', 'gemini-pro-orchestrator-neon', 'Orchestrator (Neon)', { group: collab, planner: 'Neon' }),
  o('google', 'Google', 'gemini-pro-orchestrator', 'Orchestrator (Carbon)', { group: collab, planner: 'Carbon' }),
  o('anthropic', 'Anthropic', 'claude-opus-5-5', 'Claude Opus 5.5'),
  o('anthropic', 'Anthropic', 'claude-sonnet-5-5', 'Claude Sonnet 5.5'),
]
let anchor: HTMLElement

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  anchor = document.createElement('button')
  document.body.appendChild(anchor)
})
afterEach(() => {
  document.body.innerHTML = ''
  locale.value = 'zh'
})

describe('模型单列表', () => {
  it('agy 八个模型：首屏全部可点，小标题依次为 Google / 协作模式 / Anthropic，协作模式各带规划模型；点选交出完整键，芯片只写模型名；英文界面不混中文；只有一个组不带小标题', async () => {
    // ── 新建对话的浮卡 ──
    const pop = mount(ModelEffortPopover, { props: { open: true, anchor, model: 'google/gemini-4-neon', options: agy, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    expect(q('model-effort-head')!.textContent).toContain('Gemini 4 Neon')
    expect(q('model-effort-head')!.textContent).not.toContain('Google')
    q('model-effort-head')!.click()
    await flushPromises()
    expect(texts('model-pick-group-name')).toEqual(['Google', '协作模式', 'Anthropic'])
    expect(all('model-pick-model').map((r) => r.dataset.model)).toEqual(['google/gemini-4-neon', 'google/gemini-4-carbon', 'google/gemini-helium', 'google/gemini-4-hydrogen', 'google/gemini-pro-orchestrator-neon', 'google/gemini-pro-orchestrator', 'anthropic/claude-opus-5-5', 'anthropic/claude-sonnet-5-5'])
    expect(texts('model-pick-planner')).toEqual(['规划模型：Neon', '规划模型：Carbon'])
    expect(q('model-pick-back')).toBeNull()
    all('model-pick-model')[7]!.click()
    await flushPromises()
    expect(pop.emitted('update:model')![0]).toEqual(['anthropic/claude-sonnet-5-5'])
    pop.unmount()

    // ── 对话中的换模型小卡：同一份目录项，当前模型标「当前」，点当前模型只收起，点别的交出完整键 ──
    const sw = mount(SwitchModelPop, { props: { open: true, anchor, model: 'google/gemini-4-neon', options: agy, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    const rows = all('switch-pop-model')
    expect(rows).toHaveLength(8)
    expect(texts('model-pick-group-name')).toEqual(['Google', '协作模式', 'Anthropic'])
    expect(q('model-pick-default')).toBeNull() // 对话中途没有「智能体默认」这一格
    expect(rows[0]!.textContent).toContain('当前')
    rows[0]!.click()
    expect(sw.emitted('close')).toHaveLength(1)
    expect(sw.emitted('model')).toBeUndefined()
    rows[4]!.click()
    expect(sw.emitted('model')![0]).toEqual(['google/gemini-pro-orchestrator-neon'])
    locale.value = 'en'
    await flushPromises()
    expect(texts('model-pick-group-name')).toEqual(['Google', 'Collaboration', 'Anthropic'])
    expect(texts('model-pick-planner')).toEqual(['Planner: Neon', 'Planner: Carbon'])
    expect(q('model-pick-list')!.textContent).not.toMatch(/[一-鿿]/)
    sw.unmount()

    // ── 只有一个组（Claude）：没有小标题，两行都直接可点 ──
    const one = mount(SwitchModelPop, { props: { open: true, anchor, model: 'anthropic/claude-opus-5-5', options: agy.slice(6), effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    expect(all('model-pick-group-name')).toHaveLength(0)
    expect(all('switch-pop-model')).toHaveLength(2)
    one.unmount()
  })

  it('同名跨厂商写「厂商 · 模型」、两个未命名来源写「其他来源 1 / 2」；认不出的新取值进默认组、原样显示、可选；团队默认行照旧', async () => {
    const cross = [o('alpha', 'Alpha', 'shared', 'Shared Model'), o('beta', 'Beta', 'shared', 'Shared Model'), o('alpha', 'Alpha', 'solo', 'Solo')]
    const head = async (model: string, options: ModelCatalogOption[]) => {
      const pop = mount(ModelEffortPopover, { props: { open: true, anchor, model, options, effort: '', efforts: [] }, attachTo: document.body })
      await flushPromises()
      const text = q('model-effort-head')!.textContent!
      pop.unmount()
      return text
    }
    expect(await head('beta/shared', cross)).toContain('Beta · Shared Model')
    expect(await head('alpha/solo', cross)).toContain('Solo')
    expect(await head('alpha/solo', cross)).not.toContain('Alpha')

    // 两个没有显示名的来源：同名时写「其他来源 1 / 2」（英文 Other source 1 / 2），小标题同样编号。
    const unnamed: ModelCatalogOption[] = [{ key: 'p1/m', provider: 'p1', model: 'm', label: 'Same' }, { key: 'p2/m', provider: 'p2', model: 'm', label: 'Same' }]
    expect(await head('p2/m', unnamed)).toContain('其他来源 2 · Same')
    const list = mount(ModelPickList, { props: { model: '', options: unnamed }, attachTo: document.body })
    await flushPromises()
    expect(texts('model-pick-group-name')).toEqual(['其他来源 1', '其他来源 2'])
    locale.value = 'en'
    await flushPromises()
    expect(texts('model-pick-group-name')).toEqual(['Other source 1', 'Other source 2'])
    expect(await head('p1/m', unnamed)).toContain('Other source 1 · Same')
    list.unmount()
    locale.value = 'zh'

    // 认不出的新取值（无 group、无 provider）：进不带标题的默认组、原样显示、可选；别的组与小标题不变。团队版的「默认」行写实际模型并带说明。
    const mystery: ModelCatalogOption = { key: 'mystery-x', model: 'mystery-x' }
    const withNew = mount(ModelPickList, { props: { model: '', options: [...agy, mystery], withDefault: true, defaultText: '默认（Gemini 4 Neon）', defaultNote: '默认模型对你不可用，改用这个' }, attachTo: document.body })
    await flushPromises()
    expect(q('model-pick-default')!.textContent).toContain('默认（Gemini 4 Neon）')
    expect(q('model-pick-default-note')!.textContent).toBe('默认模型对你不可用，改用这个')
    expect(texts('model-pick-group-name')).toEqual(['Google', '协作模式', 'Anthropic'])
    const row = all('model-pick-model').at(-1)!
    expect(row.textContent).toBe('mystery-x')
    row.click()
    expect(withNew.emitted('pick')![0]).toEqual(['mystery-x'])
    withNew.unmount()
  })
})
