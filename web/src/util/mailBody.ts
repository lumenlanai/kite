// 清洗邮件 HTML 并生成隔离展示所需的正文。外部内容只有经用户选择后才加载。
// 默认阻止外部图片，避免向发件人泄露打开邮件的时间和读者网络位置。
// 外部图片以占位块显示并计数。用户选择显示后仅允许 HTTPS 图片。
//
// 三道门：这里剥干净（第一道）→ 无脚本的 sandbox iframe（第二道）→ srcdoc 里的 CSP（第三道）。
// 铁律：产出的 HTML 里不留下任何第三方资源地址、可执行内容或会外联的标签。

export interface PreparedMailBody {
  /** 可以塞进 iframe srcdoc 的正文。 */
  html: string
  /** 正文里出现过的远程图片地址数（去重）。 */
  remoteImages: number
  /** 正文自己定了文字或底色（多数排过版的通知邮件）：这类信按白纸设计，暗色主题下也放在浅色信纸上，免得黑字落在深底上看不见。 */
  styled: boolean
  /** 信自带一整块底色：这层底就是信纸，外面不再套边距。 */
  backdrop: boolean
}

export interface PrepareOptions {
  /** 放行 https 外部图片（用户点了「显示图片」）。http 图片与 CSS 背景图仍然剥掉。 */
  allowRemoteImages?: boolean
}

/** 作者自定了颜色：内联 color / background、<font color>、bgcolor，或 <style> 里出现 color。 */
const AUTHOR_COLOR = /(^|[;\s{])(color|background(-color)?)\s*:/i
function hasAuthorColors(root: DocumentFragment): boolean {
  if (root.querySelector('font[color], [bgcolor], [text]')) return true
  for (const n of root.querySelectorAll('[style]')) if (AUTHOR_COLOR.test(n.getAttribute('style') || '')) return true
  for (const n of root.querySelectorAll('style')) if (AUTHOR_COLOR.test(n.textContent || '')) return true
  return false
}

/** 信自带一整块底色（外层包了一层带背景的 div / table，常见于通知信）：这层底就是信纸，外面不再加边距。
 *  顺着「只有一个元素子节点」的外层往里找，任一层定了背景即算。 */
const BACKDROP = /(^|[;\s])background(-color)?\s*:/i
function hasOwnBackdrop(root: DocumentFragment): boolean {
  const top = [...root.children].filter((n) => !/^(STYLE|META|LINK|TITLE)$/.test(n.tagName))
  if (top.length !== 1) return false
  let el: Element | null = top[0]
  for (let depth = 0; el && depth < 4; depth++) {
    if (el.hasAttribute('bgcolor') || BACKDROP.test(el.getAttribute('style') || '')) return true
    if (el.children.length !== 1 || (el.textContent || '').trim() !== (el.firstElementChild?.textContent || '').trim()) return false
    el = el.firstElementChild
  }
  return false
}

const TRANSPARENT_PIXEL = 'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7'
const NETWORK_URL = /^(?:[a-z][a-z\d+.-]*:)?\/\//i
const CSS_URL = /url\(\s*(['"]?)((?:[a-z][a-z\d+.-]*:)?\/\/[^'")]+)\1\s*\)/gi
/** 声明宽高都不超过这个像素数的图按追踪像素对待：保持隐形，不撑占位块。 */
const TRACKING_PIXEL_MAX = 8

const isRemote = (v: string | null | undefined): v is string => typeof v === 'string' && NETWORK_URL.test(v.trim())

function isTrackingPixel(img: Element): boolean {
  const w = Number(img.getAttribute('width'))
  const h = Number(img.getAttribute('height'))
  return Number.isFinite(w) && Number.isFinite(h) && w > 0 && h > 0 && w <= TRACKING_PIXEL_MAX && h <= TRACKING_PIXEL_MAX
}

export function prepareMailBody(rawHtml: string, blockedTitle = '', opts: PrepareOptions = {}): PreparedMailBody {
  if (!rawHtml.trim()) return { html: '', remoteImages: 0, styled: false, backdrop: false }
  const seen = new Set<string>()
  const collect = (url: string) => { const u = url.trim(); if (u) seen.add(u) }

  // 先放进惰性的 template 片段再剥除：绝不把未剥除的正文交给 DOMParser（解析期就可能发出子资源请求）。
  const shell = document.createElement('template')
  shell.innerHTML = rawHtml
  const root = shell.content

  // template / noscript 先整棵删：前者的子树躲过 querySelectorAll，后者在 sandbox 里会重新解析成真元素。
  root.querySelectorAll('template, noscript').forEach((n) => n.remove())
  root.querySelectorAll('script, iframe, object, embed').forEach((n) => n.remove())
  // 所有 link / base / meta：dns-prefetch、preconnect 不受 CSP 约束；meta refresh / referrer 会外联或泄漏。
  root.querySelectorAll('link, base, meta').forEach((n) => n.remove())
  // CSP 的 form-action 不回落到 default-src：摘掉提交地址，表单只剩排版。
  root.querySelectorAll('form[action], [formaction]').forEach((n) => { n.removeAttribute('action'); n.removeAttribute('formaction') })
  const REMOTE_REF_ATTRS: [string, string][] = [
    ['video[poster]', 'poster'], ['source[srcset]', 'srcset'], ['source[src]', 'src'], ['track[src]', 'src'],
    ['video[src]', 'src'], ['audio[src]', 'src'], ['use[href]', 'href'], ['use[xlink\\:href]', 'xlink:href'], ['image[href]', 'href'],
  ]
  for (const [sel, attr] of REMOTE_REF_ATTRS) {
    root.querySelectorAll(sel).forEach((n) => { if (isRemote(n.getAttribute(attr))) n.removeAttribute(attr) })
  }
  root.querySelectorAll('*').forEach((n) => {
    for (const name of [...n.getAttributeNames()]) if (name.toLowerCase().startsWith('on')) n.removeAttribute(name)
  })
  // 可执行伪协议链接摘掉 href（比较前按浏览器规则去控制字符）；其余链接一律新标签打开、切断 opener 与 referrer。
  root.querySelectorAll('a[href], area[href]').forEach((n) => {
    // eslint-disable-next-line no-control-regex
    const href = (n.getAttribute('href') || '').replace(/[\u0000- \u007f]/g, '').toLowerCase()
    if (href.startsWith('javascript:') || href.startsWith('vbscript:') || href.startsWith('data:text/html')) {
      n.removeAttribute('href')
      return
    }
    if (n.getAttribute('href')) {
      n.setAttribute('target', '_blank')
      n.setAttribute('rel', 'noopener noreferrer')
    }
  })
  const stripCss = (css: string) => css.replace(CSS_URL, (_m, _q, url: string) => { collect(url); return 'none' })
  root.querySelectorAll('style').forEach((n) => { n.textContent = stripCss(n.textContent || '') })
  root.querySelectorAll('[style]').forEach((n) => {
    const style = n.getAttribute('style') || ''
    CSS_URL.lastIndex = 0
    if (CSS_URL.test(style)) n.setAttribute('style', stripCss(style))
    CSS_URL.lastIndex = 0
  })
  root.querySelectorAll('img').forEach((img) => {
    img.removeAttribute('srcset')
    img.removeAttribute('loading')
    const src = img.getAttribute('src')
    if (!isRemote(src)) return // data: 内联图（邮件应用已把 cid: 改写成 data:）照常显示
    collect(src)
    if (opts.allowRemoteImages && /^https:\/\//i.test(src.trim())) {
      img.setAttribute('referrerpolicy', 'no-referrer')
      return
    }
    img.setAttribute('src', TRANSPARENT_PIXEL)
    img.setAttribute('data-bee-image', isTrackingPixel(img) ? 'blocked-tiny' : 'blocked')
    if (blockedTitle) img.setAttribute('title', blockedTitle)
  })
  return { html: shell.innerHTML, remoteImages: seen.size, styled: hasAuthorColors(root), backdrop: hasOwnBackdrop(root) }
}

export type MailPaper = 'light' | 'dark'

/** 信纸配色取云鸢阅读区的底色与文字色，让纯文字信看起来就是页面的一部分；暗色只换底色与 color-scheme，不反色邮件内容。 */
const MAIL_PAPER = {
  light: { surface: '#ffffff', ink: '#18222e', muted: '#5b6a7b', link: '#2f7cc2' },
  dark: { surface: '#19232f', ink: '#e3eaf2', muted: '#a7b7c7', link: '#6ba9df' },
} as const

export interface FrameOptions extends PrepareOptions {
  /** 不画信纸边距：纯文字信直接与阅读区左右对齐。 */
  flush?: boolean
}

export function buildMailFrameDocument(bodyHtml: string, paper: MailPaper = 'light', opts: FrameOptions = {}): string {
  const c = MAIL_PAPER[paper]
  const img = opts.allowRemoteImages ? 'data: https:' : 'data:'
  const policy = `default-src 'none'; img-src ${img}; style-src 'unsafe-inline'; font-src data:; media-src data:; form-action 'none'; base-uri 'none'; frame-src 'none'`
  const css =
    `:root{color-scheme:${paper};background:${c.surface};color:${c.ink}}` +
    `html,body{margin:0;background:${c.surface};color:${c.ink}}` +
    // break-word 而不是 anywhere：后者会把表格列压成一个字符宽（邮件应用踩过的坑）。
    // flow-root：子元素的外边距不穿出 body，量出来的高度才不会少一截。
    `body{display:flow-root;box-sizing:border-box;padding:${opts.flush ? '0 0 4px' : '18px'};overflow-wrap:break-word;line-height:1.65;` +
    "font-family:-apple-system,'PingFang SC','HarmonyOS Sans SC','Microsoft YaHei',sans-serif;font-size:14px}" +
    `a{color:${c.link}}` +
    `blockquote{border-color:${c.muted};color:${c.muted}}` +
    'img{max-width:100%;height:auto}' +
    (opts.flush ? 'body>:first-child{margin-top:0}' : '') +
    'img[data-bee-image="blocked"]{min-width:96px;min-height:64px;box-sizing:border-box;padding:6px;border:1px dashed currentColor;border-radius:6px;opacity:.45}' +
    'img[data-bee-image="blocked-tiny"]{display:none}'
  return '<!doctype html><html><head>' +
    `<meta http-equiv="Content-Security-Policy" content="${policy}">` +
    '<meta name="referrer" content="no-referrer">' +
    `<style>${css}</style></head><body>${bodyHtml}</body></html>`
}

/** 字节数给人看：与邮件应用 formatBytes 同口径（<10 留一位小数、去尾零）。 */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 1024) return `${Math.max(0, Math.round(n || 0))} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let v = n / 1024
  let i = 0
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++ }
  const s = v < 10 ? v.toFixed(1).replace(/\.0$/, '') : String(Math.round(v))
  return `${s} ${units[i]}`
}
