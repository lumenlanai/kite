// 富预览 html 沙箱化：把用户文件原始 html 包成可安全丢进 <iframe :srcdoc> 的文档——
// 不经 DOMPurify 剥标签（那是给可信站点内 v-html 用的白名单，见 sanitizeHtml.ts）：这里要的是**保真渲染**
// 任意静态 html+css，安全边界改由两道独立机制兜底：
//   ① <iframe sandbox=""> 不含 allow-scripts（乃至不含 allow-same-origin / allow-forms / allow-popups /
//      allow-top-navigation 等任何 token）——不论文档内容含什么 <script>，沙箱环境下浏览器一律不执行、
//      不给同源特权，评估后判定静态 html+css 保真渲染不需要脚本能力，故给最严格的空 sandbox。
//   ② 注入一条严格 CSP（script-src/connect-src/frame-src/form-action 'none' + 图片/字体只许内联
//      data:/blob:，不许远程资源）：防「即使不跑脚本」的静态 <img src="https://.../track.gif"> 外联探测 /
//      <link rel=stylesheet href=远程> 等资源加载副作用。
//
// CSP 以 <meta http-equiv> 形式放在原始内容最前面——浏览器的容错解析器会把出现在 <html>/<head> 之前的
// <meta charset>/<meta http-equiv> 标签识别并提到 <head>（标准容错行为），故不需要真解析/重写原始文档
// 结构（那样反而可能破坏保真度）。
const PREVIEW_CSP =
  "default-src 'none'; img-src data: blob:; style-src 'unsafe-inline'; font-src data:; " +
  "media-src 'none'; script-src 'none'; frame-src 'none'; connect-src 'none'; " +
  "form-action 'none'; base-uri 'none';"

/** 把原始 html 文本包成带严格 CSP 的沙箱文档（供 `<iframe sandbox="" :srcdoc>` 用）。 */
export function buildSandboxedHtmlDoc(rawHtml: string): string {
  return `<meta http-equiv="Content-Security-Policy" content="${PREVIEW_CSP}">` + (rawHtml ?? '')
}
