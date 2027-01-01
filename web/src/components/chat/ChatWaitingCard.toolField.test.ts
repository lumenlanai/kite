// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import approvals from '../../../../internal/daemon/testdata/codex_appserver/approval-options.json'
import { chatEntriesOf } from '../../util/chatModel'
import { glossOption } from '../../util/optionGloss'
import type { ConvItem } from '../../wire/events'
import ChatWaitingCard from './ChatWaitingCard.vue'
import type { ChatEntry } from './chatTypes'

type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const OPTIONS = [
  { index: 0, label: 'Allow', hint: 'Run the tool and continue' },
  { index: 1, label: 'Allow for this session', hint: 'Run the tool and remember this choice for this session' },
  { index: 2, label: 'Always allow', hint: 'Run the tool and remember this choice for future tool calls' },
  { index: 3, label: 'Cancel', hint: 'Cancel this tool call' },
]
const entry = (over: Partial<Waiting> = {}): Waiting => ({
  kind: 'waiting', id: 'w1', seq: 1, turn: 1, waitKind: 'approval',
  prompt: 'Allow download from https://example.com/test?\n\norigin: https://example.com',
  options: OPTIONS, state: 'open', menuId: 'conv:field:abc', ...over,
}) as Waiting
const mountCard = (e: Waiting) => {
  setActivePinia(createPinia())
  return mount(ChatWaitingCard, { props: { entry: e, agent: 'Codex' }, global: { stubs: { RouterLink: true } } })
}
afterEach(() => { locale.value = 'zh' })

describe('Codex 工具授权卡', () => {
  it('中文：一句用户话作标题，网址与来源原样显示，四个按钮是中文，不露英文原文', () => {
    locale.value = 'zh'
    const w = mountCard(entry())
    expect(w.text()).toContain('它想从这个网址下载文件，要允许吗？')
    expect(w.get('[data-testid="chat-waiting-field-url"]').text()).toBe('https://example.com/test')
    expect(w.get('[data-testid="chat-waiting-field-origin"]').text()).toBe('https://example.com')
    const opts = w.findAll('.dc-opt').map((b) => b.text())
    expect(opts).toHaveLength(4)
    expect(opts[0]).toContain('允许一次')
    expect(opts[1]).toContain('本次对话都允许')
    expect(opts[2]).toContain('以后都允许')
    expect(opts[3]).toContain('不允许')
    expect(w.text()).not.toMatch(/Allow download|Run the tool|Field 1/)
  })
  it('英文：同样四个选项，不混中文', () => {
    locale.value = 'en'
    const w = mountCard(entry())
    const opts = w.findAll('.dc-opt').map((b) => b.text())
    expect(opts[0]).toContain('Allow once')
    expect(opts[1]).toContain('Allow for this conversation')
    expect(opts[2]).toContain('Always allow')
    expect(opts[3]).toContain("Don't allow")
    expect(w.get('[data-testid="chat-waiting-field-url"]').text()).toBe('https://example.com/test')
    expect(/[一-鿿]/.test(w.text())).toBe(false)
  })
  it('点按钮选的仍是面板里那一项的编号', async () => {
    const w = mountCard(entry())
    await w.findAll('.dc-opt')[2]!.trigger('click')
    expect(w.emitted('pick')).toEqual([[2]])
  })
  it('作答后卡消失：只剩一行已回答，没有选项按钮', () => {
    const w = mountCard(entry({ state: 'answered', answer: 'Allow' }))
    expect(w.findAll('.dc-opt')).toHaveLength(0)
    expect(w.find('[data-testid="chat-waiting-field"]').exists()).toBe(false)
    expect(w.get('[data-testid="chat-waiting-closed"]').text()).toBe('已回答')
  })
  it('别的审批不受影响：命令审批照旧显示命令与原文选项', () => {
    const w = mountCard(entry({ prompt: 'Run this?', detail: 'ls -la', options: [{ index: 0, label: 'Allow' }, { index: 1, label: 'Cancel' }] }))
    expect(w.find('[data-testid="chat-waiting-field"]').exists()).toBe(false)
    expect(w.get('[data-testid="chat-waiting-command"]').text()).toBe('ls -la')
    expect(w.findAll('.dc-opt').map((b) => b.text())).toEqual(['Allow', 'Cancel（取消）'])
  })
  it('工具确认框：写明工具与参数、按钮是终端原文；答不了时没有按钮，请用户到终端处理', () => {
    const tool = 'mcp__claude-artifacts__delete_artifact'
    const w = mountCard(entry({ prompt: '', tool, detail: 'slug: "158d85c7"', options: [{ index: 0, label: 'No' }, { index: 1, label: 'Yes' }] }))
    expect(w.text()).toContain('要使用工具「claude-artifacts · delete_artifact」吗？')
    expect(w.get('[data-testid="chat-waiting-command"]').text()).toBe('slug: "158d85c7"')
    expect(w.findAll('.dc-opt').map((b) => b.text())).toEqual(['No（拒绝）', 'Yes（同意）'])
    for (const [lang, asked] of [['zh', '在等你确认'], ['en', 'is waiting for your confirmation']] as const) {
      locale.value = lang
      const manual = mountCard(entry({ prompt: '', tool, options: [] }))
      expect(manual.get('[data-testid="chat-waiting-geek"]').text() + manual.text()).toContain(asked)
    }
  })

  it('授权钩子接住的文件与网络工具：题面说要做什么，内容与两个按钮照常', () => {
    const titles = [
      ['Edit', '要修改这个文件吗？', 'Allow this file change?'], ['Write', '要修改这个文件吗？', 'Allow this file change?'],
      ['NotebookEdit', '要修改这个文件吗？', 'Allow this file change?'], ['Read', '要读取这个文件吗？', 'Allow reading this file?'],
      ['WebFetch', '要打开这个网址吗？', 'Open this URL?'], ['WebSearch', '要在网上搜索这些内容吗？', 'Search the web for this?'],
    ] as const
    for (const [tool, zh, en] of titles) {
      for (const [lang, asked] of [['zh', zh], ['en', en]] as const) {
        locale.value = lang
        const w = mountCard(entry({ prompt: '', tool, detail: '/ws/a.txt', menuId: 'conv:hook:0', options: [{ index: 0, label: 'Yes' }, { index: 1, label: 'No' }] }))
        expect(w.text(), tool).toContain(asked)
        expect(w.get('[data-testid="chat-waiting-command"]').text()).toBe('/ws/a.txt')
        expect(w.findAll('.dc-opt')).toHaveLength(2)
      }
    }
  })

  it('被拦下的命令：题面说清被拦了、只运行一次，命令原文照放，不露终端英文原句', async () => {
    for (const [lang, asked, yes] of [['zh', '这条命令被拦下了，要运行一次吗？', 'Yes（同意）'], ['en', 'This command was blocked. Run it once?', 'Yes']] as const) {
      locale.value = lang
      const w = mountCard(entry({ prompt: 'Run anyway?', detail: 'echo one; echo two', menuId: 'conv:hook:rerun:0', waitQueued: true, options: [{ index: 0, label: 'Yes' }] }))
      expect(w.text()).toContain(asked)
      expect(w.text()).not.toContain('Run anyway')
      expect(w.get('[data-testid="chat-waiting-command"]').text()).toBe('echo one; echo two')
      expect(w.findAll('.dc-opt').map((b) => b.text())).toEqual([yes])
      await w.get('.dc-opt').trigger('click')
      expect(w.emitted('pick')).toEqual([[0]])
    }

    // 长命令不许只露前半段：超出的收起并说还有几行，点开整段显示；有风险提醒的默认整段展开。
    const command = [...Array.from({ length: 17 }, (_, i) => `echo ${i}`), 'rm -rf build'].join('\n')
    const long = (risk: string) => chatEntriesOf([{ id: 'w2', seq: 1, kind: 'waiting', waitKind: 'approval', state: 'open', detail: command, menuId: 'm', options: [{ index: 0, label: 'Yes' }], risk } as ConvItem])
      .find((e): e is Waiting => e.kind === 'waiting')!
    const sizes = [vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(337.5), vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(131.25)]
    const show = async (risk: string) => {
      const w = mountCard(long(risk))
      await nextTick()
      return w
    }
    const more = '[data-testid="chat-waiting-command-more"]'
    locale.value = 'zh'
    // 量不出行高时不编行数。
    expect((await show('normal')).get(more).text()).toBe('展开全部')
    const styles = vi.spyOn(window, 'getComputedStyle').mockReturnValue({ lineHeight: '18.75px' } as CSSStyleDeclaration)
    for (const [lang, text] of [['zh', '还有 11 行'], ['en', '11 more lines']] as const) {
      locale.value = lang
      const w = await show('normal')
      expect(w.get(more).text()).toBe(text)
      expect(w.get('code').classes()).toContain('cwc-clip')
      await w.get(more).trigger('click')
      expect(w.find(more).exists()).toBe(false)
      expect(w.get('code').classes()).not.toContain('cwc-clip')
    }
    const risky = await show('high')
    expect(risky.find(more).exists()).toBe(false)
    expect(risky.get('code').classes()).not.toContain('cwc-clip')
    for (const spy of [...sizes, styles]) spy.mockRestore()
  })

  // C3：录制经 daemon 的生产转换产出的卡面，全部选项在中文界面有释义。
  it('命令、文件、网站授权和取消均补中文；英文保留原文，选择编号不变', async () => {
    const exact: Record<string, string> = {
      'Yes, proceed': '同意',
      "Yes, and don't ask again for this command in this session": '同意，本次对话中运行这条命令不再询问',
      "Yes, and don't ask again for these files": '同意，修改这些文件不再询问',
      'No, continue without running it': '拒绝，跳过这条命令继续',
      'No, continue without applying': '拒绝，跳过这次修改继续',
      'No, and tell Codex what to do differently': '拒绝，并告诉智能体换个做法',
      'Cancel': '取消',
    }
    for (const card of approvals) {
      const e = entry({ prompt: 'Run this?', options: card.options.map((label, index) => ({ label, index })) })
      const w = mountCard(e)
      const buttons = w.findAll('.dc-opt')
      for (const [i, label] of card.options.entries()) {
        // 工具下载面板的 Allow 释义由既有用例覆盖；Cancel 与通用授权共用 glossOption。
        if (!label.startsWith('Allow') && label !== 'Always allow') {
          const text = buttons[i]!.text()
          expect(text, label).toBe(glossOption(label, 'zh'))
          expect(text, label).toMatch(/[\u3400-\u9fff]/)
          if (exact[label]) expect(text).toBe(`${label}（${exact[label]}）`)
        }
        await buttons[i]!.trigger('click')
      }
      expect(w.emitted('pick')).toEqual(card.options.map((_, i) => [i]))
      w.unmount()
      locale.value = 'en'
      const english = mountCard(e)
      expect(english.findAll('.dc-opt').map(b => b.text())).toEqual(card.options)
      english.unmount()
      locale.value = 'zh'
    }
    for (const value of ['git log --oneline', 'npm run build']) {
      expect(glossOption(`Yes, and don't ask again for commands that start with \`${value}\``, 'zh')).toContain('运行以这些内容开头的命令不再询问')
    }
    for (const host of ['docs.example.net', 'api.example.net:443']) {
      expect(glossOption(`Yes, and always allow ${host}`, 'zh')).toContain('以后都允许访问这个网站')
      expect(glossOption(`No, and always block ${host}`, 'zh')).toContain('以后都禁止访问这个网站')
    }
    expect(glossOption('Yes, and always allow https://docs.example.net/guide', 'zh')).toContain('以后都允许访问这个网站')
    // 放开目录的那一句不能说成网站；认不准的（含文件名）保持原文。
    for (const path of ['/work/repo', '~/repo', './src', '../shared dir', 'C:\\work\\repo']) {
      const label = `Yes, and always allow access to ${path} from this project`
      expect(glossOption(label, 'zh')).toBe(`${label}（同意，以后在这个项目里都允许访问这个目录）`)
    }
    for (const label of ['Yes, and always allow main.py', 'No, and always block build.sh', 'Yes, and always allow access to the network', 'Yes, and always allow example.com and run it']) {
      expect(glossOption(label, 'zh')).toBe(label)
    }
    expect(glossOption('Yes', 'zh')).toBe('Yes（同意）')
    expect(glossOption("Yes, and don't ask again", 'zh')).toContain('同类操作不再询问')
    expect(glossOption('Yes, with an unknown condition', 'zh')).toBe('Yes, with an unknown condition')
  })

})
