// 正文占位 → 文件卡宿主：投影把智能体正文里的指令换成 U+E200 N U+E201（N 是 embeds 下标）。
// 这里在清洗之后的 HTML 里把占位换成空的 <span class="md-embed" data-embed="N" data-layout="…">，由 MarkdownRenderer
// 往上挂组件；单独占一段的块级占位把那一段换成 <div class="md-embed-row">。认不出的占位（不该发生）连同占位字符一起删掉，
// 不显示乱码。只插入固定的标签、class 与 data 属性，不引入外来内容；网页不解析指令原文。
const OPEN = '\uE200'
const CLOSE = '\uE201'
const MARK = /\uE200(\d*)\uE201?|\uE201/g

/** layouts：每个 embed 的版式（与 embeds 同序）；长度就是认得的占位个数。 */
export function markEmbeds(root: HTMLElement | DocumentFragment, layouts: readonly string[]): void {
  const doc = root.ownerDocument
  const walker = doc.createTreeWalker(root, NodeFilter.SHOW_TEXT)
  const texts: Text[] = []
  while (walker.nextNode()) {
    const n = walker.currentNode as Text
    if (n.data.includes(OPEN) || n.data.includes(CLOSE)) texts.push(n)
  }
  const blocks: HTMLElement[] = []
  const inlines: HTMLElement[] = []
  for (const node of texts) {
    // 代码与链接里不该有占位（投影不解析代码）；万一有，只删掉占位字符。
    if (node.parentElement?.closest('pre, code, a')) {
      node.data = node.data.replace(MARK, '')
      continue
    }
    const t = node.data
    const frag = doc.createDocumentFragment()
    let at = 0
    for (const m of t.matchAll(MARK)) {
      frag.append(t.slice(at, m.index))
      at = m.index! + m[0].length
      const whole = m[0].startsWith(OPEN) && m[0].endsWith(CLOSE) && m[1] !== ''
      const n = whole ? Number(m[1]) : -1
      if (n < 0 || n >= layouts.length) continue
      const span = doc.createElement('span')
      span.className = 'md-embed'
      span.dataset.embed = String(n)
      span.dataset.layout = layouts[n] === 'block' ? 'block' : 'inline'
      if (span.dataset.layout === 'block') blocks.push(span)
      else inlines.push(span)
      frag.append(span)
    }
    frag.append(t.slice(at))
    node.replaceWith(frag)
  }
  rowify(blocks)
  glue(inlines)
}

// 行内签在排版里是一个整体，浏览器会在它前后随意断行，于是「，」「。」被挤到下一行开头、「（」留在上一行末尾。
// 把签和紧挨着它的收尾标点 / 开头标点包成一个不断行的整体，标点跟着签走。
const CLOSING = /^[，。、；：！？）」』】〕》〉”’,.;:!?)\]]+/
const OPENING = /[（「『【〔《〈“‘(\[]+$/

function glue(spans: HTMLElement[]) {
  for (const span of spans) {
    const prev = span.previousSibling instanceof Text ? span.previousSibling : null
    const next = span.nextSibling instanceof Text ? span.nextSibling : null
    const lead = prev?.data.match(OPENING)?.[0] ?? ''
    const tail = next?.data.match(CLOSING)?.[0] ?? ''
    if (!lead && !tail) continue
    const doc = span.ownerDocument
    const box = doc.createElement('span')
    box.className = 'md-embed-glue'
    span.before(box)
    if (prev && lead) {
      prev.data = prev.data.slice(0, -lead.length)
      box.append(lead)
    }
    box.append(span)
    if (next && tail) {
      next.data = next.data.slice(tail.length)
      box.append(tail)
    }
  }
}

const isBlank = (n: Node) => n.nodeType === Node.TEXT_NODE && !(n.textContent ?? '').trim()
const isBlockHost = (n: Node) => n instanceof HTMLElement && n.classList.contains('md-embed') && n.dataset.layout === 'block'

function rowify(blocks: HTMLElement[]) {
  const doc = blocks[0]?.ownerDocument
  if (!doc) return
  const done = new Set<Element>()
  for (const span of blocks) {
    const p = span.parentElement
    if (!p || done.has(p)) continue
    const kids = Array.from(p.childNodes)
    // 这一段只有块级占位（与空白 / 换行）：整段换成一行文件卡。
    if (p.tagName === 'P' && kids.every((k) => isBlockHost(k) || isBlank(k) || (k as Element).tagName === 'BR')) {
      const row = doc.createElement('div')
      row.className = 'md-embed-row'
      for (const k of kids) if (isBlockHost(k)) row.append(k)
      p.replaceWith(row)
      done.add(p)
      continue
    }
    // 块级占位夹在段落里（投影已让它独占一行）：去掉它两侧的换行，免得多出空行。
    for (const side of ['previousSibling', 'nextSibling'] as const) {
      let s = span[side]
      while (s && isBlank(s)) s = s[side]
      if (s && (s as Element).tagName === 'BR') s.remove()
    }
  }
}
