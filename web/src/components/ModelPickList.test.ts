// @vitest-environment jsdom
// C5 两级菜单（新建对话的浮卡与对话中的换模型小卡，同一份 groups）：组名与计数、进组、返回、Esc 层级、emit 完整取值、带斜杠的模型名原样；
// C9 DeepSeek 同一套（JSON 数组取值，两张卡逐项一致、不显示 JSON、单厂商平铺）。
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { ModelGroup } from '../api/workflows'
import ModelEffortPopover from './ModelEffortPopover.vue'
import ModelPickList from './ModelPickList.vue'
import SwitchModelPop from './chat/SwitchModelPop.vue'

// OpenCode 报来的真实形态：取值 `厂商/模型`，按第一个斜杠分；模型名本身带斜杠的（经聚合平台转接）其余斜杠留在模型里。
const groups: ModelGroup[] = [
  { provider: 'opencode', models: ['opencode/deepseek-v4.1-flash-free', 'opencode/glm-5-flash-free'] },
  { provider: 'zai-coding-plan', models: ['zai-coding-plan/glm-5.3', 'zai-coding-plan/glm-5.3-flash'] },
  { provider: 'openrouter', models: ['openrouter/anthropic/claude-sonnet-5-5'] },
]
const models = groups.flatMap((g) => g.models)
const body = () => document.body
const q = (id: string) => body().querySelector<HTMLElement>(`[data-testid="${id}"]`)
const all = (id: string) => [...body().querySelectorAll<HTMLElement>(`[data-testid="${id}"]`)]
const esc = () => window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
})
afterEach(() => {
  document.body.innerHTML = ''
  locale.value = 'zh'
})

describe('模型两级清单', () => {
  it('新建浮卡与换模型小卡共用两级：先厂商后模型，Esc 先退一层，交出去的是完整取值，只有一个厂商时平铺', async () => {
    const anchor = document.createElement('button')
    document.body.appendChild(anchor)

    // ── 新建对话的浮卡 ──
    const pop = mount(ModelEffortPopover, {
      props: { open: true, anchor, model: 'zai-coding-plan/glm-5.3', models, groups, effort: '', efforts: [] },
      attachTo: document.body,
    })
    await flushPromises()
    // 头一行是「厂商 · 模型」；点开清单：智能体默认 + 三个厂商，计数与「当前」标在对的组上。
    expect(q('model-effort-head')!.textContent).toContain('zai-coding-plan · glm-5.3')
    q('model-effort-head')!.click()
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')
    expect(q('model-pick-default')!.textContent).toContain('智能体默认')
    const rows = all('model-pick-group')
    expect(rows.map((r) => r.dataset.provider)).toEqual(['opencode', 'zai-coding-plan', 'openrouter'])
    expect(rows[0]!.textContent).toContain('2 个模型')
    expect(rows[2]!.textContent).toContain('1 个模型')
    expect(rows[1]!.textContent).toContain('当前')
    expect(rows[0]!.textContent).not.toContain('当前')

    // 进组：顶上「‹ 全部厂商」，组名，模型行只写模型那一段；带斜杠的模型名斜杠原样。
    rows[2]!.click()
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('models')
    expect(q('model-pick-back')!.textContent).toContain('‹ 全部厂商')
    expect(q('model-pick-group-name')!.textContent).toBe('openrouter')
    expect(all('model-pick-model').map((r) => r.textContent!.trim())).toEqual(['anthropic/claude-sonnet-5-5'])

    // Esc：第二层先退回第一层，浮卡还开着；第一层再按 Esc 才收浮层。
    esc()
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')
    expect(pop.emitted('close')).toBeUndefined()
    // ← 与「‹ 全部厂商」按钮同样退回一层。
    all('model-pick-group')[1]!.click()
    await flushPromises()
    q('model-pick-list')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true }))
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')

    // 选一个模型：交出去完整取值（含厂商前缀），清单收起。
    all('model-pick-group')[0]!.click()
    await flushPromises()
    all('model-pick-model')[1]!.click()
    await flushPromises()
    expect(pop.emitted('update:model')![0]).toEqual(['opencode/glm-5-flash-free'])
    esc()
    await flushPromises()
    expect(pop.emitted('close')).toHaveLength(1)
    pop.unmount()

    // ── 对话中的换模型小卡：同一份 groups，当前模型标「当前」，点当前模型只收起，点别的交出完整取值 ──
    const sw = mount(SwitchModelPop, {
      props: { open: true, anchor, model: 'zai-coding-plan/glm-5.3', models, groups, effort: '', efforts: [] },
      attachTo: document.body,
    })
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')
    expect(all('model-pick-group').map((r) => r.dataset.provider)).toEqual(['opencode', 'zai-coding-plan', 'openrouter'])
    expect(q('model-pick-default')).toBeNull() // 对话中途没有「智能体默认」这一格
    all('model-pick-group')[1]!.click()
    await flushPromises()
    const swRows = all('switch-pop-model')
    expect(swRows.map((r) => r.textContent!.trim())).toEqual(['glm-5.3当前', 'glm-5.3-flash'])
    swRows[0]!.click()
    expect(sw.emitted('close')).toHaveLength(1)
    expect(sw.emitted('model')).toBeUndefined()
    swRows[1]!.click()
    expect(sw.emitted('model')![0]).toEqual(['zai-coding-plan/glm-5.3-flash'])

    // 英文界面：不混中文；单数写「1 model」。
    locale.value = 'en'
    await flushPromises()
    q('model-pick-back')!.click()
    await flushPromises()
    expect(q('model-pick-group-name')).toBeNull()
    expect(all('model-pick-group')[2]!.textContent).toContain('1 model')
    expect(all('model-pick-group')[2]!.textContent).not.toContain('1 models')
    all('model-pick-group')[0]!.click()
    await flushPromises()
    expect(q('model-pick-back')!.textContent).toContain('‹ All providers')
    expect(q('model-pick-list')!.textContent).not.toMatch(/[一-鿿]/)
    sw.unmount()

    // ── DeepSeek 同一套：取值是 JSON 数组 ["厂商","模型"]，按第一项分组；两张卡对同一份数据厂商与模型逐项一致，界面上不出现 JSON 原文 ──
    locale.value = 'zh'
    await flushPromises()
    const ds = (p: string, m: string) => JSON.stringify([p, m])
    const dsGroups: ModelGroup[] = [
      { provider: 'deepseek-official', models: [ds('deepseek-official', 'deepseek-v4-flash'), ds('deepseek-official', 'deepseek-v4-pro')] },
      { provider: 'siliconflow', models: [ds('siliconflow', 'deepseek-v4-flash'), ds('siliconflow', 'qwen3-coder-480b')] },
    ]
    const dsModels = dsGroups.flatMap((g) => g.models)
    const dsLabels = { [dsModels[0]!]: 'DeepSeek V4 Flash', [dsModels[1]!]: 'DeepSeek V4 Pro', [dsModels[2]!]: 'DeepSeek V4 Flash', [dsModels[3]!]: 'Qwen3 Coder 480B' }
    const dsPop = mount(ModelEffortPopover, { props: { open: true, anchor, model: dsModels[3]!, models: dsModels, groups: dsGroups, labels: dsLabels, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    expect(q('model-effort-head')!.textContent).toContain('siliconflow · Qwen3 Coder 480B')
    q('model-effort-head')!.click()
    await flushPromises()
    const dsSw = mount(SwitchModelPop, { props: { open: true, anchor, model: dsModels[3]!, models: dsModels, groups: dsGroups, labels: dsLabels, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    // 两张卡各有一份 model-pick-list：新建浮卡先、换模型小卡后。逐个厂商进去，读模型行的显示字与完整取值。
    const readCard = async (card: number, rowId: string) => {
      const out: Record<string, { text: string; value: string | undefined }[]> = {}
      const names = [...all('model-pick-list')[card]!.querySelectorAll<HTMLElement>('[data-testid="model-pick-group"]')].map((r) => r.dataset.provider!)
      for (const name of names) {
        all('model-pick-list')[card]!.querySelector<HTMLElement>(`[data-provider="${name}"]`)!.click()
        await flushPromises()
        out[name] = [...all('model-pick-list')[card]!.querySelectorAll<HTMLElement>(`[data-testid="${rowId}"]`)].map((r) => ({ text: r.textContent!.trim().replace(/当前$/, ''), value: r.dataset.model }))
        all('model-pick-list')[card]!.querySelector<HTMLElement>('[data-testid="model-pick-back"]')!.click()
        await flushPromises()
      }
      return out
    }
    const fromPop = await readCard(0, 'model-pick-model')
    const fromSw = await readCard(1, 'switch-pop-model')
    expect(Object.keys(fromPop)).toEqual(['deepseek-official', 'siliconflow'])
    expect(fromSw).toEqual(fromPop)
    expect(fromPop['siliconflow']).toEqual([{ text: 'DeepSeek V4 Flash', value: dsModels[2] }, { text: 'Qwen3 Coder 480B', value: dsModels[3] }])
    expect(all('model-pick-group')[1]!.textContent).toContain('当前')
    expect(body().textContent).not.toMatch(/\[\s*"/)
    // 没给显示名清单时，模型行退到取值里的模型那一项，仍不显示 JSON。
    dsPop.unmount()
    dsSw.unmount()
    const bare = mount(SwitchModelPop, { props: { open: true, anchor, model: dsModels[0]!, models: dsModels, groups: dsGroups, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    q('model-pick-group')!.click()
    await flushPromises()
    expect(all('switch-pop-model').map((r) => r.textContent!.trim().replace(/当前$/, ''))).toEqual(['deepseek-v4-flash', 'deepseek-v4-pro'])
    bare.unmount()
    // 只有一个厂商（DeepSeek 现状）：平铺，芯片只写模型显示名。
    const one = mount(ModelEffortPopover, { props: { open: true, anchor, model: dsModels[0]!, models: dsGroups[0]!.models, groups: [dsGroups[0]!], labels: dsLabels, effort: '', efforts: [] }, attachTo: document.body })
    await flushPromises()
    expect(q('model-effort-head')!.textContent).toContain('DeepSeek V4 Flash')
    expect(q('model-effort-head')!.textContent).not.toContain('deepseek-official')
    q('model-effort-head')!.click()
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('flat')
    one.unmount()

    // ── 只有一个厂商、或没有 modelGroups：平铺（其它智能体的现状），没有「全部厂商」 ──
    for (const g of [undefined, [groups[0]!]]) {
      const flat = mount(SwitchModelPop, {
        props: { open: true, anchor, model: 'opencode/glm-5-flash-free', models: groups[0]!.models, groups: g, effort: '', efforts: [] },
        attachTo: document.body,
      })
      await flushPromises()
      expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('flat')
      expect(q('model-pick-back')).toBeNull()
      expect(all('switch-pop-model')).toHaveLength(2)
      flat.unmount()
    }
  })

  it('三层：单供应商单厂商时平铺，默认行写实际模型名；多供应商多厂商时逐层进，到模型才交出取值', async () => {
    const v = (route: string, id: string) => JSON.stringify([route, id])
    const flatGroups: ModelGroup[] = [{ provider: 'DeepSeek', models: [v('deepseek', 'flash'), v('deepseek', 'pro')], families: [{ family: 'DeepSeek', models: [v('deepseek', 'flash'), v('deepseek', 'pro')] }] }]
    const labels = { [v('deepseek', 'flash')]: 'DeepSeek Flash', [v('deepseek', 'pro')]: 'DeepSeek V4 Pro' }
    const flat = mount(ModelPickList, {
      props: { model: '', models: flatGroups[0]!.models, groups: flatGroups, labels, withDefault: true, defaultText: '默认（DeepSeek Flash）', defaultNote: '默认模型对你不可用，改用这个' },
      attachTo: document.body,
    })
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('flat')
    expect(q('model-pick-default')!.textContent).toContain('默认（DeepSeek Flash）')
    expect(q('model-pick-default-note')!.textContent).toBe('默认模型对你不可用，改用这个')
    expect(all('model-pick-group')).toHaveLength(0)
    expect(body().textContent).not.toContain('["deepseek"')
    expect(body().textContent).toContain('DeepSeek V4 Pro')
    flat.unmount()

    const deep: ModelGroup[] = [
      { provider: 'DeepSeek', models: [v('deepseek', 'flash')], families: [{ family: 'DeepSeek', models: [v('deepseek', 'flash')] }] },
      { provider: '内网网关', models: [v('gw', 'qwen-max'), v('gw', 'glm-5')], families: [{ family: 'Qwen', models: [v('gw', 'qwen-max')] }, { family: 'GLM', models: [v('gw', 'glm-5')] }] },
    ]
    const tree = mount(ModelPickList, { props: { model: '', models: deep.flatMap((g) => g.models), groups: deep, withDefault: true }, attachTo: document.body })
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')
    expect(all('model-pick-group').map((r) => r.dataset.provider)).toEqual(['DeepSeek', '内网网关'])
    all('model-pick-group')[1]!.click()
    await flushPromises()
    expect(q('model-pick-default')).toBeNull()
    expect(all('model-pick-group').map((r) => r.dataset.provider)).toEqual(['Qwen', 'GLM'])
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('groups')
    all('model-pick-group')[0]!.click()
    await flushPromises()
    expect(q('model-pick-list')!.getAttribute('data-layer')).toBe('models')
    expect(all('model-pick-model').map((r) => r.dataset.model)).toEqual([v('gw', 'qwen-max')])
    all('model-pick-model')[0]!.click()
    expect(tree.emitted('pick')![0]).toEqual([v('gw', 'qwen-max')])
    // Esc 逐层退回：模型层 → 厂商层 → 供应商层。
    q('model-pick-back')!.click()
    await flushPromises()
    expect(all('model-pick-group').map((r) => r.dataset.provider)).toEqual(['Qwen', 'GLM'])
    q('model-pick-back')!.click()
    await flushPromises()
    expect(all('model-pick-group').map((r) => r.dataset.provider)).toEqual(['DeepSeek', '内网网关'])
    tree.unmount()
  })
})
