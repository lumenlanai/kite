// @vitest-environment jsdom
// MarkdownRenderer 的输出逐字节不变（XKW6 性能优化 3：markdown-it 实例改为整页共用）。
// 金样本 testdata/markdown-golden.json 由改动前的渲染器生成（KITE_MD_GOLDEN_WRITE=1 时写出），这里逐条比对。
// 覆盖三种写法（智能体输出 / 成篇文档 / 原始 HTML 当文字）与链接识别、代码高亮、表格、任务列表、折叠块、注入清洗。
import { writeFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'
import { installAuthProvider } from '@lumenlanai/kite-web/auth'

import { flushPromises, mount } from '@vue/test-utils'
import MarkdownRenderer from './MarkdownRenderer.vue'
import golden from './testdata/markdown-golden.json'
import { localImageRel } from '../util/localImage'

// 流程图库换成桩：含 BAD 的源码抛错，其余画出一张最小的 SVG。
vi.mock('mermaid', () => ({
  default: {
    initialize: vi.fn(),
    render: vi.fn(async (_id: string, src: string) => {
      if (src.includes('BAD')) throw new Error('Parse error')
      return { svg: '<svg viewBox="0 0 100 50"><g><text>图</text></g></svg>' }
    }),
  },
}))

const CORPUS: Record<string, string> = {
  plain: '第一行\n第二行\n\n新的一段',
  heading: '# 标题一\n## 标题二\n### 标题三\n正文 **加粗** *斜体* `行内代码` ~~删除~~',
  linkify: '看这里 https://example.com/a/b?x=1 和 www.example.org，还有 docs.example.com/kite 以及 mailto:a@example.com',
  links: '[说明](https://example.com/guide) 与 <https://example.net/raw> 与 [站内](/kite/actions)',
  codeTs: '```ts\nconst a: number = 1\nfunction f(x: string) { return `${x}!` }\n```',
  codeUnknown: '```nolang\n<b>不要渲染</b> & "引号"\n```',
  codePlain: '```\nplain <i>code</i>\n```\n\n    缩进代码块 <x>',
  table: '| 列 A | 列 B |\n|---|:---:|\n| 1 | **二** |\n| `c` | [d](https://example.com/d) |',
  tasks: '- [ ] 未做\n- [x] 已做\n- 普通项\n  1. 子项一\n  2. 子项二',
  quote: '> 引用第一行\n> 第二行\n>\n> > 嵌套',
  details: '<details><summary>展开看</summary>\n\n里面的 **内容**\n\n</details>',
  inject: '<script>alert(1)</script><img src=x onerror="alert(2)"><a href="javascript:alert(3)">点</a><iframe src="https://example.com"></iframe>',
  htmlInline: '一段 <b>粗</b> <span style="color:red">红</span> <kbd>Ctrl</kbd>',
  paths: '改了 src/components/chat/ChatView.vue 和 apps/kite-web/package.json，见 ./docs/a.md',
  fileRef: '[报告](kite-action://tk_123/files/%E6%8A%A5%E5%91%8A%2FX.md?version=2)',
  long: Array.from({ length: 30 }, (_, i) => `第 ${i + 1} 行，带一个链接 https://example.com/${i}`).join('\n'),
  hr: '上\n\n---\n\n下',
  emptyish: '   \n\n',
  // 以下三条的预期是手写的：中文标点紧贴强调符号也要生效；其余写法不受影响。
  cjkEmphasis: [
    '**“先核对再安装”，这几步都写进说明了。**我接着做下一步。',
    '重点是**“先核对再安装”**',
    '**“引号”**后文',
    '*先备份。*再升级',
    '~~旧办法。~~新办法',
    '先看**《安装说明》**再动手，遇到**「报错」**就停下',
    '- **先停服务。**再升级\n- 普通项',
  ].join('\n\n'),
  cjkEmphasisTable: '| 步骤 | 说明 |\n|---|---|\n| 一 | **先停服务。**再升级 |',
  emphasisUntouched: [
    'a*b*c',
    '2 * 3 * 4',
    'foo_bar_baz',
    '_说明。_后文',
    '`**说明。**后文`',
    '\\*\\*说明。\\*\\*后文',
    '"quoted."**bold**',
    '**"quoted."**bold',
    '**写到一半。',
  ].join('\n\n'),
}
const MODES = [
  { name: 'chat', props: {} },
  { name: 'doc', props: { variant: 'doc' as const } },
  { name: 'noHtml', props: { noHtml: true } },
]

function renderAll(): Record<string, string> {
  const out: Record<string, string> = {}
  for (const m of MODES) {
    for (const [k, text] of Object.entries(CORPUS)) {
      const w = mount(MarkdownRenderer, { props: { text, ...m.props } })
      out[`${m.name}/${k}`] = w.find('.markdown-body').element.innerHTML
      w.unmount()
    }
  }
  return out
}

beforeEach(() => installTestAuth('tok', 'account.example.test'))

afterEach(() => {
  document.body.innerHTML = ''
})

describe('MarkdownRenderer 输出', () => {
  it('与金样本逐字节相同（三种写法 × 全部样例）', async () => {
    const got = renderAll()
    if (process.env.KITE_MD_GOLDEN_WRITE === '1') {
      // jsdom 环境里 import.meta.url 不是文件地址：按 vitest 的工作目录（apps/kite-web）定位。
      writeFileSync(resolve(process.cwd(), 'src/components/testdata/markdown-golden.json'), JSON.stringify(got, null, 1) + '\n')
      return
    }
    expect(Object.keys(got).sort()).toEqual(Object.keys(golden).sort())
    for (const [k, v] of Object.entries(golden as Record<string, string>)) expect(got[k], k).toBe(v)
    // 每个代码块右上角一个「复制」：点了剪贴板收到的是代码原文（含换行，不含高亮标签与按钮文字），按钮随即显示「已复制」。
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    const w = mount(MarkdownRenderer, { props: { text: CORPUS.codeTs } })
    const btn = w.get('.md-code .md-copy')
    await btn.trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith('const a: number = 1\nfunction f(x: string) { return `${x}!` }\n')
    expect(btn.text()).toBe('已复制')
    w.unmount()
    // 个人版没有账号服务（身份提供方不带 issuer）：正文里的网址照常渲染、按外部站点标记，不抛错。
    installAuthProvider({ bootstrap: async () => null, login: async () => {}, logout: async () => {}, accessToken: async () => 'tok' })
    const solo = mount(MarkdownRenderer, { props: { text: '见 https://solo.example.com/x' } })
    expect(solo.findAll('a.md-link.ext').map((a) => a.text())).toEqual(['solo.example.com/…'])
    solo.unmount()
  })
  it('指向本机文件的图片不交给浏览器：没有 src，读不了出占位卡，读得到换成 blob:', async () => {
    const text = '![业务全景](./img/a.png) ![绝对](/ws/docs/b.png) ![](../../../out/c.png) ![远程](https://example.com/d.png)'
    for (const variant of ['chat', 'doc'] as const) {
      const w = mount(MarkdownRenderer, { props: { text, variant } })
      const local = w.findAll('img[data-local-src]')
      expect(local.map((i) => i.attributes('src'))).toEqual([undefined, undefined, undefined])
      expect(w.get('img[alt="远程"]').attributes('src')).toBe('https://example.com/d.png')
      expect(w.findAll('.md-localimg').map((c) => c.text())).toEqual(['图片「业务全景」存在电脑上，这里看不到', '图片「绝对」存在电脑上，这里看不到', '图片「c.png」存在电脑上，这里看不到'])
      w.unmount()
    }
    // 与文件预览同样的换算：相对路径按所在文件目录，绝对路径要在 root 之下，跳出的读不了。
    const resolveLocalImage = vi.fn(async (src: string) => {
      const rel = localImageRel(src, '/ws', 'docs/a.md')
      return rel ? `blob:test/${rel}` : null
    })
    const w = mount(MarkdownRenderer, { props: { text, resolveLocalImage } })
    await flushPromises()
    expect(w.findAll('img[data-local-src]').map((i) => (i.element as HTMLImageElement).getAttribute('src'))).toEqual(['blob:test/docs/img/a.png', 'blob:test/docs/b.png', null])
    expect(w.findAll('.md-localimg').map((c) => c.text())).toEqual(['图片「c.png」没能打开'])
    w.unmount()
  })
  it('流程图默认画成图，可切到源码，复制始终是源码，画不出时说明并留着源码', async () => {
    const src = 'flowchart TD\n  A[开始<br/>第二行] --> B'
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    const text = `\`\`\`\n${src}\n\`\`\`\n\n\`\`\`mermaid\nflowchart TD\n  BAD\n\`\`\`\n\n\`\`\`ts\nconst a = 1\n\`\`\``
    const w = mount(MarkdownRenderer, { props: { text } })
    expect(w.findAll('.md-diagram')).toHaveLength(2) // 没标语言、首行是 flowchart 也认；普通代码块不动
    await new Promise((r) => setTimeout(r, 500)) // 文字 400 ms 不再变化才画
    await flushPromises()
    const [ok, bad] = w.findAll('.md-diagram')
    expect(ok!.attributes('data-view')).toBe('diagram')
    expect(ok!.find('.md-dg-view svg').exists()).toBe(true)
    await ok!.get('.md-dg-tab[data-view="source"]').trigger('click')
    expect(ok!.attributes('data-view')).toBe('source')
    expect(ok!.get('pre').text()).toBe(src)
    await ok!.get('.md-copy').trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith(`${src}\n`)
    expect(bad!.get('.md-dg-note').text()).toBe('这张图没能画出来，下面是原文')
    expect((bad!.get('.md-dg-tabs').element as HTMLElement).hidden).toBe(true)
    expect(bad!.attributes('data-view')).toBe('source')
    w.unmount()
  })
})
