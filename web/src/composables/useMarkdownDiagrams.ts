// Markdown 里的流程图（mermaid）：识别出来的代码块默认画成图，可切到源码；「复制」始终复制源码（源码一直在 pre 里，只是切图时隐藏）。
// 画图的库只在页面上真出现流程图时才动态加载。文字还在往外出时，同一块 400 ms 不再变化才画（之前显示源码）；进入视野才画；
// 语法错误 / 源码过长 / 超过 3 秒画不出：显示源码，上方一行说明，切换隐藏。浅深色切换后重画。
import { h, onBeforeUnmount, onMounted, render, type AppContext, type Ref } from 'vue'
import ImageViewer from '../components/ImageViewer.vue'
import { sanitizeSvg } from '../util/sanitizeHtml'
import { t } from '../i18n'

const STARTS = /^(flowchart|graph|sequenceDiagram|classDiagram|stateDiagram(-v2)?|erDiagram|gantt|pie|journey|mindmap|timeline|gitGraph)\b/
export const DIAGRAM_MAX_CHARS = 20000
const SETTLE_MS = 400
const DRAW_TIMEOUT_MS = 3000

/** 这个代码块是不是流程图：标了 mermaid；或没标语言、首个非空行是图类型关键字。 */
export function isDiagramCode(code: Element | null, text: string): boolean {
  const lang = /(?:^|\s)language-([\w+-]+)/.exec(code?.getAttribute('class') ?? '')?.[1]
  if (lang) return lang.toLowerCase() === 'mermaid'
  const first = text.split('\n').find((l) => l.trim())
  return !!first && STARTS.test(first.trim())
}

type Drawn = { svg: string } | { failed: true }
const cache = new Map<string, Drawn>()
const isDark = () => document.documentElement.getAttribute('data-theme') === 'dark'
let seq = 0
let queue: Promise<unknown> = Promise.resolve()

async function drawOne(src: string, dark: boolean): Promise<string> {
  const mermaid = (await import('mermaid')).default
  mermaid.initialize({ startOnLoad: false, securityLevel: 'strict', theme: dark ? 'dark' : 'default' })
  const id = `md-diagram-${++seq}`
  try {
    const { svg } = await mermaid.render(id, src)
    return svg
  } finally {
    document.getElementById(`d${id}`)?.remove() // 语法错误时库会在页面上留一个错误提示节点
  }
}
function draw(src: string, dark: boolean): Promise<Drawn> {
  const key = `${dark ? 'd' : 'l'}\0${src}`
  const hit = cache.get(key)
  if (hit) return Promise.resolve(hit)
  const run = queue.then(async (): Promise<Drawn> => {
    let timer: ReturnType<typeof setTimeout> | undefined
    try {
      const svg = await Promise.race([
        drawOne(src, dark),
        new Promise<never>((_, no) => { timer = setTimeout(() => no(new Error('timeout')), DRAW_TIMEOUT_MS) }),
      ])
      const clean = sanitizeSvg(svg)
      if (!clean.includes('<svg')) throw new Error('empty')
      return { svg: clean }
    } catch {
      return { failed: true }
    } finally {
      clearTimeout(timer)
    }
  })
  queue = run
  return run.then((r) => (cache.set(key, r), r))
}

export function useMarkdownDiagrams(body: Ref<HTMLElement | null>, context: () => AppContext | null) {
  const chosen = new Map<number, 'diagram' | 'source'>() // 每块各自记，只在本页本次，不持久化
  let gen = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  let io: IntersectionObserver | null = null
  let themeWatch: MutationObserver | null = null
  let viewer: { host: HTMLElement; url: string } | null = null

  const blocks = () => Array.from(body.value?.querySelectorAll<HTMLElement>('.md-diagram') ?? [])
  const part = <T extends Element>(b: HTMLElement, sel: string) => b.querySelector<T>(sel)

  function show(b: HTMLElement, view: 'diagram' | 'source') {
    b.dataset.view = view
    for (const tab of Array.from(b.querySelectorAll<HTMLElement>('.md-dg-tab'))) tab.setAttribute('aria-pressed', String(tab.dataset.view === view))
  }
  function apply(b: HTMLElement, i: number, r: Drawn) {
    const tabs = part<HTMLElement>(b, '.md-dg-tabs')
    const note = part<HTMLElement>(b, '.md-dg-note')
    if ('failed' in r) {
      if (note) { note.textContent = t('md.diagram.failed'); note.hidden = false }
      if (tabs) tabs.hidden = true
      show(b, 'source')
      return
    }
    const box = part<HTMLElement>(b, '.md-dg-view')
    if (!box) return
    box.innerHTML = r.svg
    const svg = box.querySelector('svg')
    const vb = svg?.getAttribute('viewBox')?.split(/[\s,]+/).map(Number)
    if (svg && vb && vb.length === 4 && vb[2]! > 0) {
      // 按图本来的宽度画；比容器宽就在图区里横向滚动
      svg.style.maxWidth = 'none'
      svg.setAttribute('width', String(Math.ceil(vb[2]!)))
      svg.setAttribute('height', String(Math.ceil(vb[3]!)))
    }
    if (note) note.hidden = true
    if (tabs) tabs.hidden = false
    show(b, chosen.get(i) ?? 'diagram')
  }
  async function paint(b: HTMLElement, i: number, g: number) {
    const src = part(b, 'pre')?.textContent ?? ''
    const r: Drawn = src.length > DIAGRAM_MAX_CHARS ? { failed: true } : await draw(src, isDark())
    if (g === gen) apply(b, i, r)
  }

  function settle() {
    gen++
    const g = gen
    clearTimeout(timer)
    io?.disconnect()
    io = null
    const todo: Array<[HTMLElement, number]> = []
    blocks().forEach((b, i) => {
      const src = part(b, 'pre')?.textContent ?? ''
      const hit = cache.get(`${isDark() ? 'd' : 'l'}\0${src}`)
      if (hit) apply(b, i, hit)
      else if (src.length > DIAGRAM_MAX_CHARS) apply(b, i, { failed: true })
      else todo.push([b, i])
    })
    if (!todo.length) return
    timer = setTimeout(() => {
      if (g !== gen) return
      if (typeof IntersectionObserver === 'undefined') {
        for (const [b, i] of todo) void paint(b, i, g)
        return
      }
      const at = new Map(todo)
      io = new IntersectionObserver((entries) => {
        for (const e of entries) {
          const i = at.get(e.target as HTMLElement)
          if (!e.isIntersecting || i === undefined) continue
          io?.unobserve(e.target)
          void paint(e.target as HTMLElement, i, g)
        }
      })
      for (const [b] of todo) io.observe(b)
    }, SETTLE_MS)
  }

  function closeViewer() {
    if (!viewer) return
    render(null, viewer.host)
    URL.revokeObjectURL(viewer.url)
    viewer = null
  }
  function zoom(svg: SVGElement) {
    closeViewer()
    const url = URL.createObjectURL(new Blob([new XMLSerializer().serializeToString(svg)], { type: 'image/svg+xml' }))
    const host = document.createElement('div')
    const vnode = h(ImageViewer, { open: true, images: [{ url, name: '' }], index: 0, onClose: closeViewer })
    const ctx = context()
    if (ctx) vnode.appContext = ctx
    render(vnode, host)
    viewer = { host, url }
  }

  /** 点击：切图 / 源码，或点图看大图。处理了返回 true。 */
  function onClick(e: MouseEvent): boolean {
    const target = e.target as HTMLElement | null
    const tab = target?.closest?.<HTMLElement>('.md-dg-tab')
    const block = target?.closest?.<HTMLElement>('.md-diagram')
    if (tab && block) {
      const view = tab.dataset.view === 'source' ? 'source' : 'diagram'
      chosen.set(blocks().indexOf(block), view)
      show(block, view)
      return true
    }
    const svg = target?.closest?.('.md-dg-view svg')
    if (svg && block?.dataset.view === 'diagram') {
      zoom(svg as SVGElement)
      return true
    }
    return false
  }

  onMounted(() => {
    settle()
    themeWatch = new MutationObserver(() => settle())
    themeWatch.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] })
  })
  onBeforeUnmount(() => {
    gen++
    clearTimeout(timer)
    io?.disconnect()
    themeWatch?.disconnect()
    closeViewer()
  })
  return { settle, onClick }
}
