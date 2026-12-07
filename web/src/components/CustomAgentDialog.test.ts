// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { dismissToast, useToasts } from '../composables/useToast'
import type { AgentInfo } from '../wire/view'
import type { Machine } from '../wire/view'

const save = vi.fn(async (_id: string, _draft: { id?: string; display: string; argv: string[] }) => 'cnew00001')
vi.mock('../api/machine', () => ({ saveCustomAgent: (id: string, draft: { id?: string; display: string; argv: string[] }) => save(id, draft) }))

import CustomAgentDialog from './CustomAgentDialog.vue'

const machine: Machine = { id: 'm1', online: true, os: 'linux', owned: true, pending: 0, agents: [] }
const aider: AgentInfo = {
  name: 'custom:caider001', vendor: 'custom', state: 'idle', installed: true, tier: 'custom',
  custom: { id: 'caider001', display: 'Aider', argv: ['aider', '--model', 'deepseek/deepseek-chat'] },
}
const toasts = () => useToasts().items.value

// 弹框自己的结构：除了输入框里敲的字，提示前后应当一模一样。
const shape = (root: Element) => [...root.querySelectorAll('*')].map((el) => el.tagName + (el.textContent ?? '').length).join('|')

describe('「添加其它智能体」弹框', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
    save.mockClear()
    for (const item of [...toasts()]) dismissToast(item.id)
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('新增：如实列出能做到与做不到；失败走浮层、弹框不变形、输入保留；成功后关闭并浮层说已添加', async () => {
    const w = mount(CustomAgentDialog, { props: { machine }, attachTo: document.body })
    expect(w.get('[data-testid="custom-agent-title"]').text()).toBe('添加其它智能体')
    expect(w.get('[data-testid="custom-agent-lead"]').text()).toBe('填上你在这台电脑终端里启动它的命令，云鸢会像打开终端一样打开它，你可以直接和它对话。')
    expect(w.findAll('[data-testid="custom-agent-can"] li').map((li) => li.text())).toEqual(['在这台电脑上打开它，和它直接对话', '对话记录照常保留'])
    expect(w.findAll('[data-testid="custom-agent-cant"] li').map((li) => li.text())).toEqual([
      '派成员干活', '使用云鸢的工具', '接着上一次的对话继续', '提醒你它在等回复（只能告诉你它安静下来了）',
    ])
    expect(w.text()).toContain('例如：aider --model deepseek/deepseek-chat')

    await w.get('[data-testid="custom-agent-name"]').setValue('Aider')
    await w.get('[data-testid="custom-agent-command"]').setValue('aider --model "deepseek/deepseek-chat" --read "my notes.md"')
    const before = shape(w.element)

    save.mockRejectedValueOnce(new Error('这台电脑上找不到这个命令'))
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(save).toHaveBeenCalledWith('m1', { id: undefined, display: 'Aider', argv: ['aider', '--model', 'deepseek/deepseek-chat', '--read', 'my notes.md'] })
    expect(toasts().map((x) => [x.kind, x.message])).toEqual([['error', '这台电脑上找不到这个命令']])
    expect(w.emitted('close')).toBeUndefined()
    expect((w.get('[data-testid="custom-agent-command"]').element as HTMLInputElement).value).toContain('my notes.md')
    expect(shape(w.element)).toBe(before) // 提示前后，弹框里的行、块与文字量都没有变

    await w.get('form').trigger('submit')
    await flushPromises()
    expect(toasts().map((x) => x.message)).toContain('已添加')
    expect(w.emitted('close')).toHaveLength(1)
  })

  it('编辑：预填已存的名称与命令（按 shell 规则拼回一行），保存带着原编号', async () => {
    const w = mount(CustomAgentDialog, { props: { machine, agent: aider }, attachTo: document.body })
    expect(w.get('[data-testid="custom-agent-title"]').text()).toBe('编辑智能体')
    expect((w.get('[data-testid="custom-agent-name"]').element as HTMLInputElement).value).toBe('Aider')
    expect((w.get('[data-testid="custom-agent-command"]').element as HTMLInputElement).value).toBe('aider --model deepseek/deepseek-chat')

    await w.get('[data-testid="custom-agent-command"]').setValue('aider --model deepseek/deepseek-reasoner')
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(save).toHaveBeenCalledWith('m1', { id: 'caider001', display: 'Aider', argv: ['aider', '--model', 'deepseek/deepseek-reasoner'] })
    expect(toasts().map((x) => x.message)).toContain('已保存')
  })
})
