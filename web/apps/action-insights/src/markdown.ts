// 只读复盘正文的极简 Markdown 渲染：所有输入先转义为文本，只生成固定的安全标签，
// 不产生原始 HTML、img/video/audio/iframe 等资源标签，也不保留任何外部链接属性。
function escapeHtml(text: string): string {
  return text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;')
}

function inline(text: string): string {
  const code: string[] = []
  let value = text.replace(/`([^`]+)`/g, (_, body: string) => {
    const index = code.push(`<code>${escapeHtml(body)}</code>`) - 1
    return `\u0000K${index}\u0000`
  })
  value = value
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]*)\]\([^)]*\)/g, '$1')
  // 全量转义后再插入固定标签；code span 用占位符隔离，避免 * 与 < > 破坏代码或泛型文本。
  let escaped = escapeHtml(value)
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
    .replace(/\*([^*]+)\*/g, '<em>$1</em>')
  escaped = escaped.replace(/\u0000K(\d+)\u0000/g, (_, index: string) => code[Number(index)] ?? '')
  return escaped
}

// 按 | 切单元格；行内代码里的 | 与转义的 \| 不算分隔。
function tableCells(line: string): string[] {
  const body = line.trim().replace(/^\|/, '').replace(/(?<!\\)\|$/, '')
  const cells = ['']
  for (const token of body.match(/`[^`]*`|\\\||\||[^`|\\]+|./g) ?? []) {
    if (token === '|') cells.push('')
    else cells[cells.length - 1] += token.replace(/\\\|/g, '|')
  }
  return cells.map((cell) => cell.trim())
}

const tableDivider = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/

export function renderMarkdown(source: string): string {
  const lines = (source ?? '').replace(/\r\n?/g, '\n').split('\n')
  const out: string[] = []
  let paragraph: string[] = []
  let list: 'ul' | 'ol' | null = null
  let code: string[] | null = null
  const flushParagraph = () => {
    if (!paragraph.length) return
    out.push(`<p>${paragraph.map((line) => inline(line)).join('<br>')}</p>`)
    paragraph = []
  }
  const closeList = () => {
    if (!list) return
    out.push(`</${list}>`)
    list = null
  }
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    if (code) {
      if (/^\s*```/.test(line)) {
        out.push(`<pre><code>${escapeHtml(code.join('\n'))}</code></pre>`)
        code = null
      } else {
        code.push(line)
      }
      continue
    }
    if (/^\s*```/.test(line)) {
      flushParagraph()
      closeList()
      code = []
      continue
    }
    const divider = lines[i + 1] ?? ''
    if (line.includes('|') && divider.includes('|') && tableDivider.test(divider)) {
      flushParagraph()
      closeList()
      const head = tableCells(line)
      const body: string[] = []
      for (i += 2; i < lines.length && lines[i].includes('|'); i++) {
        const cells = tableCells(lines[i])
        body.push(`<tr>${head.map((_, col) => `<td>${inline(cells[col] ?? '')}</td>`).join('')}</tr>`)
      }
      i--
      out.push(`<table><thead><tr>${head.map((cell) => `<th>${inline(cell)}</th>`).join('')}</tr></thead><tbody>${body.join('')}</tbody></table>`)
      continue
    }
    const heading = line.match(/^\s*(#{1,6})\s+(.*)$/)
    if (heading) {
      flushParagraph()
      closeList()
      const level = heading[1].length
      out.push(`<h${level}>${inline(heading[2])}</h${level}>`)
      continue
    }
    if (/^\s*([-*_])\s*\1\s*\1[\s\-*_]*$/.test(line)) {
      flushParagraph()
      closeList()
      out.push('<hr>')
      continue
    }
    const quote = line.match(/^\s*>\s?(.*)$/)
    if (quote) {
      flushParagraph()
      closeList()
      out.push(`<blockquote>${inline(quote[1])}</blockquote>`)
      continue
    }
    const unordered = line.match(/^\s*[-*+]\s+(.*)$/)
    const ordered = line.match(/^\s*\d+[.)]\s+(.*)$/)
    if (unordered || ordered) {
      flushParagraph()
      const kind = unordered ? 'ul' : 'ol'
      if (list !== kind) {
        closeList()
        list = kind
        out.push(`<${kind}>`)
      }
      out.push(`<li>${inline((unordered ?? ordered)![1])}</li>`)
      continue
    }
    if (!line.trim()) {
      flushParagraph()
      closeList()
      continue
    }
    closeList()
    paragraph.push(line)
  }
  flushParagraph()
  closeList()
  if (code) out.push(`<pre><code>${escapeHtml(code.join('\n'))}</code></pre>`)
  return out.join('')
}
