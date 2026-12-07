// docx → 纸面版式 DOM（docx-preview 0.4.1 薄封装；换库只改这一个文件）。
// 样式表放进调用方给的容器（组件内部），不进 <head>，关掉预览就跟着消失。
export async function renderDocx(bytes: Uint8Array, body: HTMLElement, styles: HTMLElement): Promise<void> {
  const { renderAsync } = await import('docx-preview')
  await renderAsync(bytes, body, styles, {
    className: 'kfp-docx',
    inWrapper: true,
    breakPages: true,
    ignoreLastRenderedPageBreak: true,
    useBase64URL: true,
    renderHeaders: true,
    renderFooters: true,
    renderFootnotes: true,
    renderEndnotes: true,
    renderComments: false,
    renderChanges: false,
    renderAltChunks: false,
    experimental: false,
  })
}

/** 浏览器画不了的矢量图（wmf / emf）。渲染后由视图换成占位框。 */
export const UNSUPPORTED_IMAGE = /^data:image\/(x-)?(wmf|emf|pict)/i
