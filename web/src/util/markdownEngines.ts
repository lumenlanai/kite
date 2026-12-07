// MarkdownRenderer 用的 markdown-it 实例，整页共用（XKW6 性能优化 3）。
// 原来写在组件的 <script setup> 里，每挂一个渲染器就新建三个实例；链接识别（linkify）的规则在实例第一次用时编译，
// 对话页滚动时每挂一行正文就重编一遍。现在每种写法只建一个，第一次用到时再建；配置与原来逐项相同，输出不变。
import MarkdownIt from 'markdown-it'
import hljs from 'highlight.js/lib/common'

export type MarkdownEngine = 'chat' | 'doc' | 'plain'

const OPTIONS: Record<MarkdownEngine, { html: boolean; breaks: boolean }> = {
  // 智能体输出：html:true（原始 HTML 进 DOM 后由 DOMPurify 兜底），单换行就是换行。
  chat: { html: true, breaks: true },
  // 成篇文档：按标准 Markdown，段内软换行不断行。
  doc: { html: true, breaks: false },
  // 云鸢替用户送入的话：原始 HTML 当文字显示。
  plain: { html: false, breaks: true },
}

const engines = new Map<MarkdownEngine, MarkdownIt>()

/** 某种写法的 markdown-it 实例（整页一个）。 */
export function markdownEngine(kind: MarkdownEngine): MarkdownIt {
  let md = engines.get(kind)
  if (md) return md
  const o = OPTIONS[kind]
  const created: MarkdownIt = new MarkdownIt({
    html: o.html,
    linkify: true,
    breaks: o.breaks,
    highlight: (code: string, lang: string) => highlight(created, code, lang),
  })
  // 对话正文里指向本机文件的链接（file:///…）：markdown-it 默认整条拒掉、露出方括号原文；只对 chat 写法放行 file:，
  // 其余协议仍交给原判断（javascript: 等照旧拒绝）。放行后的 href 由 sanitizeHtml 改写成 #kite-path:。
  if (kind === 'chat') {
    const base = created.validateLink.bind(created)
    created.validateLink = (url: string) => /^file:/i.test(url.trim()) || base(url)
  }
  md = created
  engines.set(kind, md)
  return md
}

// 代码块经 highlight.js 高亮。
function highlight(md: MarkdownIt, code: string, lang: string): string {
  if (lang && hljs.getLanguage(lang)) {
    try {
      return hljs.highlight(code, { language: lang, ignoreIllegals: true }).value
    } catch {
      // 高亮失败回落转义纯文本（下方默认分支）。
    }
  }
  // 无语言 / 高亮失败：用 md 自带转义，绝不直出原文（防 HTML 注入）。
  return md.utils.escapeHtml(code)
}
