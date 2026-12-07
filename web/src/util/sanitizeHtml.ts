// DOMPurify 收口单例：全站 v-html 站点共用同一份白名单配置，避免各处各配、
// 漏配出 XSS 缺口。配置与 MarkdownRenderer 历史白名单逐字一致（仅放行 markdown-it 会产出的标签 +
// 归档折叠块 details/summary；script/iframe/on* 事件 / 越白名单标签全部剥除）。
import DOMPurify, { type Config } from 'dompurify'

const SANITIZE_OPTS = {
  ALLOWED_TAGS: [
    'p', 'br', 'hr', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
    'ul', 'ol', 'li', 'blockquote', 'pre', 'code', 'span',
    'em', 'strong', 'del', 'a', 'img',
    'table', 'thead', 'tbody', 'tr', 'th', 'td',
    'details', 'summary',
  ],
  // class 给 highlight.js token 配色；href/src 协议由 DOMPurify 自身按默认安全策略过滤（剥 javascript:）。
  ALLOWED_ATTR: ['href', 'title', 'src', 'alt', 'class'],
}

// 外链与图片（汇流 DK 评审）：渲染的多是不可信文本（智能体输出、别的产品里的文档），
// - 指向别处的链接一律新标签打开，并断开 opener、不带来源地址——点了不会把云鸢页面换掉，对方也拿不到页面句柄；
// - 图片不带来源地址加载（不把用户正在看的云鸢地址泄露给图床），并延迟加载。
// 站内相对链接（#锚点、/路径）保持原样。钩子只注册一次，且只在本模块的清洗里生效。
// 行动档案链接使用单独的 scheme。默认协议白名单会移除它，因此清洗前先处理格式合法的
// 改写成页内锚点 #kite-file:<原引用>，由 MarkdownRenderer 拦下点击、交给行动页打开；形态不对的照常剥掉。
export const FILE_ANCHOR = '#kite-file:'
// 对话里指向本机的 file:///…（只认本机，file://别的主机/… 照旧剥掉）：改写成页内锚点，保持百分号编码，由对话页的路径判断接手。
export const PATH_ANCHOR = '#kite-path:'
const LOCAL_FILE_HREF = /^file:\/\/(?:localhost)?(\/.*)$/i
const FILE_LINK_SHAPE = /^kite-action:\/\/[A-Za-z0-9_-]{1,64}\/files\/[^?#\s"'<>]+\?version=[1-9]\d{0,8}$/
let hooked = false
function ensureHooks() {
  if (hooked) return
  hooked = true
  DOMPurify.addHook('uponSanitizeAttribute', (node, data) => {
    if (node.tagName === 'A' && data.attrName === 'href' && FILE_LINK_SHAPE.test(data.attrValue.trim())) {
      data.attrValue = FILE_ANCHOR + encodeURIComponent(data.attrValue.trim())
      return
    }
    const local = node.tagName === 'A' && data.attrName === 'href' ? LOCAL_FILE_HREF.exec(data.attrValue.trim()) : null
    if (local) data.attrValue = PATH_ANCHOR + local[1]
  })
  DOMPurify.addHook('afterSanitizeAttributes', (node) => {
    if (node.tagName === 'A') {
      const href = node.getAttribute('href') ?? ''
      if (/^(https?:)?\/\//i.test(href) || /^mailto:/i.test(href)) {
        node.setAttribute('target', '_blank')
        node.setAttribute('rel', 'noopener noreferrer')
      }
    } else if (node.tagName === 'IMG') {
      node.setAttribute('referrerpolicy', 'no-referrer')
      node.setAttribute('loading', 'lazy')
    }
  })
}

// sanitizeHtml 清洗一段 HTML，返回只含白名单标签 / 属性的安全 HTML（可安全用于 v-html）。
export function sanitizeHtml(dirty: string): string {
  ensureHooks()
  return DOMPurify.sanitize(dirty ?? '', SANITIZE_OPTS)
}

// 流程图（mermaid）输出的 SVG：同一份 DOMPurify 与同一组钩子，只换成 svg + html 的配置——
// 节点文字在 foreignObject 里是 HTML（含换行 <br/>），所以放行 foreignObject 并把它当作 HTML 的嵌入点。
const SVG_OPTS = {
  USE_PROFILES: { svg: true, svgFilters: true, html: true },
  ADD_TAGS: ['foreignObject'],
  HTML_INTEGRATION_POINTS: { foreignobject: true },
} as Config

export function sanitizeSvg(dirty: string): string {
  ensureHooks()
  return DOMPurify.sanitize(dirty ?? '', SVG_OPTS) as string
}
