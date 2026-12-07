import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../i18n'
import MarkdownRenderer from './MarkdownRenderer.vue'
import { fileProbeKey, type FileProbeHub } from './chat/useFileProbe'
import { chatComposerKey } from './chat/chatComposer'
import type { ConvEmbed } from '../wire/events'

// 正文占位 → 文件卡。
const P = (n: number | string) => `${n}`
const file = (layout: 'block' | 'inline', path: string, format = 'markdown'): ConvEmbed => ({ kind: 'file', layout, path, name: path.split('/').pop(), format, directive: 'codex-file-citation' })

// 假的文件状态：记下正在盯着的卡，看卸载后是不是都停了。
function fakeHub(readonly = false) {
  const live = new Set<symbol>()
  const hub: FileProbeHub = {
    view: () => ({ state: 'ok', loc: { machineId: 'PC', root: '/ws', relPath: 'a.md', name: 'a.md', dirLabel: 'ws' } }),
    observe: () => {
      const k = Symbol('watch')
      live.add(k)
      return () => live.delete(k)
    },
    open: vi.fn(),
    download: vi.fn(),
    downloadPhase: () => '',
    markMissing: vi.fn(),
    machineName: () => '',
    readonly: () => readonly,
    locate: () => null,
  }
  return { hub, live }
}

function render(text: string, embeds: ConvEmbed[], opts: { readonly?: boolean; fill?: (t: string) => void } = {}) {
  const { hub, live } = fakeHub(opts.readonly)
  const fill = opts.fill ?? vi.fn()
  const w = mount(MarkdownRenderer, {
    props: { text, embeds },
    attachTo: document.body,
    global: { plugins: [createPinia()], provide: { [fileProbeKey as symbol]: hub, [chatComposerKey as symbol]: { fill } } },
  })
  return { w, live, hub, fill }
}

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
})

describe('占位 → 文件卡', () => {
  it('行内签与紧挨着的标点包成一个不断行的整体，文字不增不减', async () => {
    const { w } = render(`口径见 ${P(0)}。另见（${P(1)}）和 ${P(2)} 两份`, [file('inline', '/ws/a.md'), file('inline', '/ws/b.md'), file('inline', '/ws/c.md')])
    await nextTick()
    const glued = w.findAll('.md-embed-glue')
    expect(glued).toHaveLength(2)
    expect(glued[0].find('.md-embed[data-embed="0"]').exists()).toBe(true)
    expect(glued[0].element.lastChild?.textContent).toBe('。')
    expect(glued[1].element.firstChild?.textContent).toBe('（')
    expect(glued[1].element.lastChild?.textContent).toBe('）')
    // 后面跟的不是标点：不包
    expect(w.get('.md-embed[data-embed="2"]').element.parentElement?.classList.contains('md-embed-glue')).toBe(false)
    expect(w.text().replace(/\s+/g, '')).toMatch(/^口径见a\.md.*。另见（b\.md.*）和c\.md.*两份$/)
    w.unmount()
  })

  it('行内占位挂成行内签，句子前后文字原样', async () => {
    const { w } = render(`参照了 ${P(0)} 写的`, [file('inline', '/ws/a.md')])
    await nextTick()
    const host = w.get('.md-embed[data-embed="0"]')
    expect(host.attributes('data-layout')).toBe('inline')
    expect(host.find('[data-testid="file-card"]').classes()).toContain('filecard-inline')
    expect(w.text()).toContain('参照了')
    expect(w.text()).toContain('写的')
    w.unmount()
  })

  it('只有块级占位的一段换成一行文件卡（.md-embed-row），两张同排', async () => {
    const { w } = render(`整理好了：\n\n${P(0)} ${P(1)}\n\n就这些`, [file('block', '/ws/a.docx', 'word'), file('block', '/ws/b.xlsx', 'sheet')])
    await nextTick()
    const row = w.get('.md-embed-row')
    expect(row.element.tagName).toBe('DIV')
    expect(row.findAll('.md-embed[data-layout="block"]')).toHaveLength(2)
    expect(row.findAll('.filecard-block')).toHaveLength(2)
    // 不再包在 <p> 里
    expect(row.element.closest('p')).toBeNull()
    w.unmount()
  })

  it('越界序号、半截占位：删掉，不显示乱码', async () => {
    const { w } = render(`甲${P(5)}乙丙${P('')}丁戊`, [file('inline', '/ws/a.md')])
    await nextTick()
    const text = w.text()
    expect(text).not.toMatch(/[]/)
    expect(text).toContain('甲')
    expect(text).toContain('戊')
    expect(w.findAll('.md-embed')).toHaveLength(0)
    w.unmount()
  })

  it('代码里的占位只删字符、不挂卡', async () => {
    const { w } = render(`\`x${P(0)}y\``, [file('inline', '/ws/a.md')])
    await nextTick()
    expect(w.find('code').text()).toBe('xy')
    expect(w.findAll('.md-embed')).toHaveLength(0)
    w.unmount()
  })

  it('重渲染：旧宿主上的组件卸掉、新的挂上；卸载组件时全部卸掉（不留泄漏）', async () => {
    const { w, live } = render(`看 ${P(0)} 和 ${P(1)}`, [file('inline', '/ws/a.md'), file('inline', '/ws/b.md')])
    await nextTick()
    await nextTick()
    expect(live.size).toBe(2)
    await w.setProps({ text: `只看 ${P(0)}`, embeds: [file('inline', '/ws/c.md')] })
    await nextTick()
    await nextTick()
    expect(w.findAll('[data-testid="file-card"]')).toHaveLength(1)
    expect(live.size).toBe(1)
    w.unmount()
    expect(live.size).toBe(0)
  })

  it('没有 embeds：占位字符删掉，其余照常', async () => {
    const { w } = render(`甲${P(0)}乙`, [])
    await nextTick()
    expect(w.text()).toBe('甲乙')
    w.unmount()
  })
})

describe('建议下一步', () => {
  const follow: ConvEmbed = { kind: 'followup', layout: 'inline', label: '再出一版英文的', prompt: '把周报再出一版英文的', directive: 'codex-followup' }

  it('点了把建议填进输入框，不发送', async () => {
    const fill = vi.fn()
    const { w } = render(`接下来可以：${P(0)}`, [follow], { fill })
    await nextTick()
    const chip = w.get('[data-testid="chat-embed-followup"]')
    expect(chip.element.tagName).toBe('BUTTON')
    expect(chip.text()).toContain('再出一版英文的')
    await chip.trigger('click')
    expect(fill).toHaveBeenCalledExactlyOnceWith('把周报再出一版英文的')
    w.unmount()
  })

  it('已结束的对话（记录视图）只显示、不可点', async () => {
    const fill = vi.fn()
    const { w } = render(`接下来可以：${P(0)}`, [follow], { fill, readonly: true })
    await nextTick()
    const chip = w.get('[data-testid="chat-embed-followup"]')
    expect(chip.element.tagName).toBe('SPAN')
    await chip.trigger('click')
    expect(fill).not.toHaveBeenCalled()
    w.unmount()
  })
})

describe('兜底签', () => {
  it('显示标签、不露语法；点开列出属性值', async () => {
    const other: ConvEmbed = { kind: 'other', layout: 'inline', label: '推送分支', values: ['feat/x', 'origin'], directive: 'git-push' }
    const { w } = render(`${P(0)}`, [other])
    await nextTick()
    const chip = w.get('[data-testid="chat-embed-other"]')
    expect(chip.text()).toContain('推送分支')
    expect(w.text()).not.toContain('git-push')
    expect(w.find('[data-testid="chat-embed-values"]').exists()).toBe(false)
    await chip.trigger('click')
    expect(w.get('[data-testid="chat-embed-values"]').text()).toContain('feat/x')
    w.unmount()
  })
})
