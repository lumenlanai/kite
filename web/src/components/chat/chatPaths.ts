// 正文和动作行先原样显示路径并附一个标记；
// 滚进视野时才成批去问那台电脑「这些在不在、能不能看」（只认会话允许访问的目录），在的才升级成文件小卡，
// 点开就是文件预览（可下载）。不在、没权限、问不到：保持原文，不报错，也不做成点不开的假链接。
import type { InjectionKey } from 'vue'
import { iconFor } from '../../util/attachmentKind'
import { parseWebUrl } from '../../lib/externalLinks'
import { PATH_ANCHOR } from '../../util/sanitizeHtml'

export interface ResolvedPath {
  /** 交给文件预览的位置：那台电脑、允许访问的根目录、根下的相对路径。 */
  machineId: string
  root: string
  relPath: string
  name: string
  /** 所在目录的缩写，例如「…/notes/docs」。 */
  dirLabel: string
}
/** 问一次电脑得到的结论：ok 在且能打开；missing 那台电脑上已经没有了；outside 不在会话文件夹里 / 没权限 / 不是普通文件；unknown 这次没问到。 */
export type FileProbe = { state: 'ok'; loc: ResolvedPath; size?: number } | { state: 'missing' | 'outside' | 'unknown' }
export interface ChatPathSource {
  /** 成批判断；拿不到的给 null。一次调用只问一次电脑。 */
  resolve(paths: string[]): Promise<Record<string, ResolvedPath | null>>
  /** 成批判断，给出每个路径的结论（文件卡用）；resolve 就是它只取 ok 的那一半。整批问不到时抛出。 */
  probe?(paths: string[]): Promise<Record<string, FileProbe>>
  open(p: ResolvedPath, from: MouseEvent): void
  /** 不问电脑、只按会话目录判断：这个绝对路径在会话工作目录之下就给出位置，否则 null（智能体刚读 / 改过的文件、气泡里的附件用它）。 */
  locate?(path: string): ResolvedPath | null
}
export const chatPathsKey: InjectionKey<ChatPathSource> = Symbol('chatPaths')

/** 根目录下相对路径的「所在目录」缩写：根目录本身写根的名字；超过两级只留最后两级。 */
export function dirLabelOf(root: string, relPath: string): string {
  const dirs = relPath.split('/').filter(Boolean).slice(0, -1)
  if (!dirs.length) return root.split('/').filter(Boolean).pop() ?? root
  return dirs.length > 2 ? `…/${dirs.slice(-2).join('/')}` : dirs.join('/')
}

// 路径的样子：/ 或 ~/ 开头的绝对路径；或带至少一级目录、以扩展名结尾的相对路径（./src/x.ts）。
// 网址（含 ://）、版本号、日期这类不认。
const SEG = "[\\w.@+-][\\w.@+-]*"
const ABS = `(?:~|)/(?:${SEG}/)*${SEG}`
const REL = `(?:\\./)?(?:${SEG}/)+${SEG}\\.[A-Za-z0-9]{1,8}`
const PATH_RE = new RegExp(`(^|[\\s(（「『"'\`])((?:${ABS})|(?:${REL}))(?=$|[\\s)）」』"'\`,，。.;；:：!！?？])`, 'g')

function findPaths(text: string): { start: number; end: number; path: string }[] {
  const out: { start: number; end: number; path: string }[] = []
  for (const m of text.matchAll(PATH_RE)) {
    const p = m[2]!
    if (p.length < 3 || /^\/+$/.test(p) || /:\/\//.test(text.slice(Math.max(0, m.index! - 8), m.index! + m[0].length))) continue
    // 「/」开头却只有一段的（/tmp、/v1）多半不是要点开的文件，至少两段才认。
    if (!p.startsWith('~') && p.startsWith('/') && p.split('/').filter(Boolean).length < 2) continue
    const start = m.index! + m[1]!.length
    out.push({ start, end: start + p.length, path: p.replace(/[.。]$/, '') })
  }
  return out
}

/**
 * 正文链接的 href 是不是本机路径。认得的返回路径（已解码、已去掉行号）与行号；不认得的返回 null，链接保持原样。
 * 规则按顺序：先排除网页 / 带协议 / `//` / 纯锚点 / 纯查询；再拆 `#L行号`（其它 `#标题` 丢掉）、解码、拆末尾 `:行号`；最后看形状。
 */
export function localHrefPath(href: string): { path: string; line?: number } | null {
  let rest: string
  if (href.startsWith(PATH_ANCHOR)) {
    rest = href.slice(PATH_ANCHOR.length)
  } else {
    if (parseWebUrl(href) || /^[a-z][a-z0-9+.-]*:/i.test(href) || href.startsWith('//') || href.startsWith('#') || href.startsWith('?')) return null
    rest = href
  }
  let line: number | undefined
  const hash = rest.indexOf('#')
  if (hash >= 0) {
    const m = /^L(\d+)(?:C\d+)?(?:-L?\d+)?$/.exec(rest.slice(hash + 1))
    if (m) line = Number(m[1])
    rest = rest.slice(0, hash)
  }
  if (rest.includes('?')) return null
  try {
    rest = decodeURIComponent(rest)
  } catch {
    return null
  }
  const tail = /:(\d+)(?::\d+)?$/.exec(rest)
  if (tail) {
    line ??= Number(tail[1])
    rest = rest.slice(0, tail.index)
  }
  if (!rest) return null
  const segs = rest.split('/').filter(Boolean)
  const shaped =
    rest.startsWith('/') ? segs.length >= 2
    : rest.startsWith('~/') || rest.startsWith('./') || rest.startsWith('../') ? true
    : /\.[A-Za-z0-9]{1,8}$/.test(segs[segs.length - 1] ?? '')
  if (!shaped) return null
  return line === undefined ? { path: rest } : { path: rest, line }
}

/** 在渲染好的正文里给路径打记号（不进链接、不进代码块；整段行内代码就是一个路径时整段打）。 */
export function markPaths(root: HTMLElement | DocumentFragment): void {
  const doc = root.ownerDocument
  // 指向本机文件的链接：整个 <a> 换成带记号的 span（原来的子节点原样搬过去），从此 DOM 里没有能让浏览器跳走的链接；
  // 问到「在」才升级成可点的预览，其余情况就是普通文字。
  for (const a of Array.from(root.querySelectorAll('a[href]'))) {
    const hit = localHrefPath(a.getAttribute('href') ?? '')
    if (!hit) continue
    const span = doc.createElement('span')
    span.className = 'md-path md-path-link'
    span.dataset.path = hit.path
    if (hit.line !== undefined) span.dataset.line = String(hit.line)
    span.dataset.keep = '1'
    span.append(...Array.from(a.childNodes))
    a.replaceWith(span)
  }
  for (const code of Array.from(root.querySelectorAll('code'))) {
    if (code.closest('pre, a, .md-path')) continue
    const t = code.textContent ?? ''
    const hit = findPaths(t)
    if (hit.length === 1 && hit[0]!.start === 0 && hit[0]!.end >= t.replace(/[.。]$/, '').length) {
      const span = doc.createElement('span')
      span.className = 'md-path'
      span.dataset.path = hit[0]!.path
      code.replaceWith(span)
      span.appendChild(code)
    }
  }
  const walker = doc.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
    acceptNode: (n) => ((n.parentElement?.closest('pre, code, a, .md-path, .md-embed') ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT)),
  })
  const texts: Text[] = []
  while (walker.nextNode()) texts.push(walker.currentNode as Text)
  for (const node of texts) {
    const t = node.data
    const hits = findPaths(t)
    if (!hits.length) continue
    const frag = doc.createDocumentFragment()
    let at = 0
    for (const h of hits) {
      frag.append(t.slice(at, h.start))
      const span = doc.createElement('span')
      span.className = 'md-path'
      span.dataset.path = h.path
      span.textContent = t.slice(h.start, h.start + h.path.length)
      frag.append(span)
      at = h.start + h.path.length
    }
    frag.append(t.slice(at))
    node.replaceWith(frag)
  }
}

// ── 懒判断：看得见的记号攒一小批再问；问过的记住（同一页里同一个路径只问一次）。
// 正文里的路径记号与文件卡共用这一份缓存、这一个成批计时器（「同一批同一缓存」）：同一来源 120 ms 内排进来的路径
// 不论来自哪边都合成一条请求。缓存的是结论（FileProbe），「没问到」不记，下次看见再问。
const cache = new WeakMap<ChatPathSource, Map<string, Promise<FileProbe>>>()
const UNKNOWN: FileProbe = { state: 'unknown' }

async function probeBatch(src: ChatPathSource, paths: string[]): Promise<Record<string, FileProbe>> {
  if (src.probe) return src.probe(paths)
  const r = await src.resolve(paths)
  const out: Record<string, FileProbe> = {}
  for (const p of paths) {
    const loc = r[p]
    out[p] = loc ? { state: 'ok', loc } : UNKNOWN
  }
  return out
}

/** 成批问这些路径（同一来源、同一路径只问一次）；返回与 paths 同序的结论。 */
function probePaths(src: ChatPathSource, paths: string[]): Promise<FileProbe>[] {
  let m = cache.get(src)
  if (!m) cache.set(src, (m = new Map()))
  const fresh = paths.filter((p) => !m!.has(p))
  if (fresh.length) {
    // 问不到（电脑没回、没权限）不等于「不在」：这次照原文，不记，下次再看见它时重新问。
    const batch = probeBatch(src, fresh).catch((err: unknown) => {
      console.warn('[chat-paths] probe', err)
      return {} as Record<string, FileProbe>
    })
    for (const p of fresh) {
      const pending: Promise<FileProbe> = batch.then((r) => {
        const v = r[p] ?? UNKNOWN
        if (v.state === 'unknown' && m!.get(p) === pending) m!.delete(p)
        return v
      })
      m.set(p, pending)
    }
  }
  return paths.map((p) => m!.get(p) ?? Promise.resolve(UNKNOWN))
}

const PROBE_BATCH_MS = 120
// 每个来源一个等待中的批次：路径 → 等它结论的回调。批次到点时整批交给 probePaths（已问过的直接用缓存）。
const queues = new Map<ChatPathSource, Map<string, Array<(v: FileProbe) => void>>>()

function flushQueue(src: ChatPathSource) {
  const q = queues.get(src)
  queues.delete(src)
  if (!q?.size) return
  const paths = [...q.keys()]
  probePaths(src, paths).forEach((pr, i) => void pr.then((v) => q.get(paths[i]!)!.forEach((done) => done(v))))
}

/** 排进这个来源的下一批（文件卡与正文路径记号共用）：问过的立刻给缓存里的结论，否则等 120 ms 后与同批的一起问。 */
export function queueProbe(src: ChatPathSource, path: string): Promise<FileProbe> {
  const hit = cache.get(src)?.get(path)
  if (hit) return hit
  let q = queues.get(src)
  if (!q) {
    queues.set(src, (q = new Map()))
    setTimeout(() => flushQueue(src), PROBE_BATCH_MS)
  }
  const waiting = q.get(path) ?? []
  q.set(path, waiting)
  return new Promise((done) => waiting.push(done))
}

/** 忘掉这个来源问过的所有结论（电脑重新上线时）。 */
export function forgetProbes(src: ChatPathSource): void {
  cache.delete(src)
}

/** 直接记下一个结论（预览 / 下载发现文件已经没了）。 */
export function rememberProbe(src: ChatPathSource, path: string, probe: FileProbe): void {
  let m = cache.get(src)
  if (!m) cache.set(src, (m = new Map()))
  m.set(path, Promise.resolve(probe))
}

function upgradeLink(el: HTMLElement, r: ResolvedPath, src: ChatPathSource) {
  const doc = el.ownerDocument
  const btn = doc.createElement('button')
  btn.type = 'button'
  btn.className = 'md-path ok md-path-link'
  btn.dataset.path = el.dataset.path ?? ''
  btn.dataset.testid = 'chat-path-link'
  btn.title = el.dataset.line ? `${el.dataset.path}:${el.dataset.line}` : (el.dataset.path ?? '')
  const ic = doc.createElement('i')
  ic.className = 'md-path-ic'
  ic.setAttribute('aria-hidden', 'true')
  ic.style.setProperty('--src', `url(${iconFor(r.name)})`)
  btn.append(ic, ...Array.from(el.childNodes))
  btn.addEventListener('click', (e) => {
    e.preventDefault()
    e.stopPropagation()
    src.open(r, e)
  })
  el.replaceWith(btn)
}

function upgrade(el: HTMLElement, r: ResolvedPath, src: ChatPathSource) {
  if (el.dataset.keep) return upgradeLink(el, r, src)
  const doc = el.ownerDocument
  const btn = doc.createElement('button')
  btn.type = 'button'
  btn.className = 'md-path ok'
  btn.dataset.path = el.dataset.path ?? ''
  btn.dataset.testid = 'chat-path-chip'
  btn.title = el.textContent ?? ''
  const ic = doc.createElement('i')
  ic.className = 'md-path-ic'
  ic.setAttribute('aria-hidden', 'true')
  ic.style.setProperty('--src', `url(${iconFor(r.name)})`)
  const name = doc.createElement('span')
  name.className = 'md-path-name'
  name.textContent = r.name
  const dir = doc.createElement('span')
  dir.className = 'md-path-dir'
  dir.textContent = r.dirLabel
  btn.append(ic, name)
  if (r.dirLabel) btn.append(dir)
  btn.addEventListener('click', (e) => {
    e.preventDefault()
    e.stopPropagation()
    src.open(r, e)
  })
  el.replaceWith(btn)
}

/** 盯住 root 里的路径记号：进入视野（含上下各一屏的余量）才去问；返回停止函数。 */
export function watchPaths(root: HTMLElement, src: ChatPathSource): () => void {
  // 没有视野观察器（极老的浏览器 / 测试环境）：不判断，路径照原文。
  if (typeof IntersectionObserver === 'undefined') return () => {}
  let stopped = false
  const io = new IntersectionObserver(
    (entries) => {
      for (const en of entries) {
        if (!en.isIntersecting) continue
        io.unobserve(en.target)
        const el = en.target as HTMLElement
        const path = el.dataset.path
        if (!path) continue
        void queueProbe(src, path).then((r) => {
          if (!stopped && r.state === 'ok' && el.isConnected) upgrade(el, r.loc, src)
        })
      }
    },
    { rootMargin: '100% 0px' },
  )
  const scan = () => root.querySelectorAll<HTMLElement>('span.md-path[data-path]').forEach((e) => io.observe(e))
  scan()
  const mo = new MutationObserver(scan)
  mo.observe(root, { childList: true, subtree: true })
  return () => {
    stopped = true
    io.disconnect()
    mo.disconnect()
  }
}
