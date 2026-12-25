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
  allowCjkEmphasis(created)
  md = created
  engines.set(kind, md)
  return md
}

// 中日韩文字之间不空格，标准规则会把「。**我」「是**“」这类紧贴标点的强调符号判成不能收尾 / 不能开头，符号原样露出。
// 符号一侧是中日韩标点（含与西文共用的弯引号、省略号、破折号、间隔号）、另一侧紧接中日韩文字时，开头收尾都放行。
const CJK_PUNCT = '[“”‘’…—·]|(?=[\\p{P}\\p{S}])[\\u3001-\\u303F\\u30A0\\u30FB\\uFE10-\\uFE1F\\uFE30-\\uFE4F\\uFF01-\\uFFEF]'
const CJK_TEXT = '(?=[\\p{L}\\p{N}])[\\p{scx=Han}\\p{scx=Hira}\\p{scx=Kana}\\p{scx=Hang}\\p{scx=Bopo}]'
const PUNCT_BEFORE = new RegExp(`(?:${CJK_PUNCT})$`, 'u')
const PUNCT_AFTER = new RegExp(`^(?:${CJK_PUNCT})`, 'u')
const TEXT_BEFORE = new RegExp(`(?:${CJK_TEXT})$`, 'u')
const TEXT_AFTER = new RegExp(`^(?:${CJK_TEXT})`, 'u')

/** 只换这个实例的行内解析状态，不改 markdown-it 的全局原型。 */
function allowCjkEmphasis(md: MarkdownIt): void {
  const Base = md.inline.State
  md.inline.State = class extends Base {
    override scanDelims(start: number, canSplitWord: boolean) {
      const r = super.scanDelims(start, canSplitWord)
      // 下划线（canSplitWord 为 false）保持词中规则；两侧恰为标点与文字时，原判断必是只能开头或只能收尾。
      if (!canSplitWord || r.can_open === r.can_close) return r
      const end = start + r.length
      if (start === 0 || end >= this.posMax) return r
      // 取两个码元，够放一个扩展区汉字。
      const before = this.src.slice(Math.max(0, start - 2), start)
      const after = this.src.slice(end, end + 2)
      const cjk = (PUNCT_BEFORE.test(before) && TEXT_AFTER.test(after)) || (TEXT_BEFORE.test(before) && PUNCT_AFTER.test(after))
      return cjk ? { ...r, can_open: true, can_close: true } : r
    }
  }
}

// 代码块经 highlight.js 高亮。同一段代码（语言 + 原文）只高亮一次：流式输出时前面已写完的代码块不再每次重算。
// 模块级 LRU：最多 300 条、原文总字符不超过 2,000,000，超了按最久未用淘汰。
const HIGHLIGHT_MAX_ENTRIES = 300
const HIGHLIGHT_MAX_CHARS = 2_000_000
const highlighted = new Map<string, { html: string; chars: number }>()
let highlightedChars = 0

function highlight(md: MarkdownIt, code: string, lang: string): string {
  const key = `${lang}\0${code}`
  const hit = highlighted.get(key)
  if (hit) {
    highlighted.delete(key)
    highlighted.set(key, hit)
    return hit.html
  }
  const html = highlightFresh(md, code, lang)
  highlighted.set(key, { html, chars: code.length })
  highlightedChars += code.length
  for (const [oldest, v] of highlighted) {
    if (highlighted.size <= HIGHLIGHT_MAX_ENTRIES && highlightedChars <= HIGHLIGHT_MAX_CHARS) break
    highlighted.delete(oldest)
    highlightedChars -= v.chars
  }
  return html
}

function highlightFresh(md: MarkdownIt, code: string, lang: string): string {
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
